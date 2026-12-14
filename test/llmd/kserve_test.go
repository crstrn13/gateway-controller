package llmd

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/praxis-proxy/e2e-framework/klient/k8s"
	"github.com/praxis-proxy/e2e-framework/klient/k8s/resources"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"
)

func stopPicker(t *testing.T, ctx context.Context, r *resources.Resources) func(context.Context) {
	t.Helper()
	g := NewWithT(t)
	var deployment appsv1.Deployment
	g.Expect(r.Get(ctx, pickerDeployment, fixtureNamespace, &deployment)).To(Succeed())
	original := *deployment.Spec.Replicas
	scale := func(ctx context.Context, replicas int32) {
		payload, err := json.Marshal(map[string]any{"spec": map[string]int32{"replicas": replicas}})
		g.Expect(err).NotTo(HaveOccurred())
		// The response is a Scale, not a Deployment. Keep the patch target
		// separate from the object used to read the original replica count.
		target := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: pickerDeployment, Namespace: fixtureNamespace}}
		g.Expect(r.PatchSubresource(ctx, target, "scale", k8s.Patch{
			PatchType: types.MergePatchType,
			Data:      payload,
		})).To(Succeed(), "scale KServe-managed picker to %d replicas", replicas)
	}
	restored := false
	restore := func(ctx context.Context) {
		if !restored {
			scale(ctx, original)
			restored = true
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		restore(ctx)
	})
	// With scheduler.replicas omitted, KServe preserves /scale changes.
	// Its admission webhook rejects an explicit scheduler.replicas of zero.
	scale(ctx, 0)
	return restore
}

func scaleModel(t *testing.T, ctx context.Context, r *resources.Resources, path ...string) func(context.Context) {
	t.Helper()
	return setModelField(t, ctx, r, int64(0), path...)
}

func setModelField(t *testing.T, ctx context.Context, r *resources.Resources, value any, path ...string) func(context.Context) {
	t.Helper()
	g := NewWithT(t)
	fields := append([]string{"spec"}, path...)
	svc := llmService()
	g.Expect(r.Get(ctx, modelService, fixtureNamespace, svc)).To(Succeed())
	original, found, err := unstructured.NestedFieldCopy(svc.Object, fields...)
	g.Expect(err).NotTo(HaveOccurred())

	update := func(ctx context.Context, value any, present bool) {
		t.Helper()
		g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := llmService()
			if err := r.Get(ctx, modelService, fixtureNamespace, current); err != nil {
				return err
			}
			if present {
				if err := unstructured.SetNestedField(current.Object, value, fields...); err != nil {
					return err
				}
			} else {
				unstructured.RemoveNestedField(current.Object, fields...)
			}
			return r.Update(ctx, current)
		})).To(Succeed(), "update LLMInferenceService field %v", fields)
	}

	restored := false
	restore := func(ctx context.Context) {
		if !restored {
			update(ctx, original, found)
			restored = true
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		restore(ctx)
	})
	update(ctx, value, true)
	return restore
}

func configurePicker(t *testing.T, ctx context.Context, r *resources.Resources, config string) {
	t.Helper()
	g := NewWithT(t)
	var desired map[string]any
	g.Expect(yaml.Unmarshal([]byte(config), &desired)).To(Succeed())
	// Decode through Unstructured to use Kubernetes's JSON number types.
	data, err := json.Marshal(desired)
	g.Expect(err).NotTo(HaveOccurred())
	var inline unstructured.Unstructured
	g.Expect(inline.UnmarshalJSON(data)).To(Succeed())

	// setModelField registers restoration after this, so it runs first.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		waitForPickerConfig(t, ctx, r, prefixPicker)
	})
	setModelField(t, ctx, r, inline.Object, "router", "scheduler", "config", "inline")
	waitForPickerConfig(t, ctx, r, config)
}

func waitForPickerConfig(t *testing.T, ctx context.Context, r *resources.Resources, config string) {
	t.Helper()
	g := NewWithT(t)
	expected, err := yaml.YAMLToJSON([]byte(config))
	g.Expect(err).NotTo(HaveOccurred())
	// Wait for the new configuration to serve, not merely for the
	// Deployment to report Available while its old pod is terminating.
	g.Eventually(func(g Gomega) {
		var pods corev1.PodList
		g.Expect(r.List(ctx, &pods, resources.WithLabelSelector(pickerSelector))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(1))
		pod := pods.Items[0]
		g.Expect(pod.DeletionTimestamp).To(BeNil())
		g.Expect(pod.Status.Conditions).To(ContainElement(And(
			HaveField("Type", corev1.PodReady), HaveField("Status", corev1.ConditionTrue),
		)))
		args := pod.Spec.Containers[0].Args
		index := slices.Index(args, "--config-text")
		g.Expect(index).To(BeNumerically(">=", 0))
		g.Expect(len(args)).To(BeNumerically(">", index+1))
		actual, err := yaml.YAMLToJSON([]byte(args[index+1]))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(bytes.TrimSpace(actual)).To(MatchJSON(expected))
	}).WithContext(ctx).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())
}
