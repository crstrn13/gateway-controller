package llmd

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/praxis-proxy/e2e-framework/klient/decoder"
	"github.com/praxis-proxy/e2e-framework/klient/k8s"
	"github.com/praxis-proxy/e2e-framework/klient/k8s/resources"
	"github.com/praxis-proxy/e2e-framework/klient/wait"
	"github.com/praxis-proxy/e2e-framework/klient/wait/conditions"
	"github.com/praxis-proxy/e2e-framework/pkg/envconf"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	kserveRelease    = "v0.20.0"
	modelService     = "llmd"
	workerCount      = 2
	workerDeployment = modelService + "-kserve"
	pickerDeployment = modelService + "-kserve-router-scheduler"
	pickerService    = "llmd-epp"
	workerSelector   = "app.kubernetes.io/name=llmd,kserve.io/component=workload"
	pickerSelector   = "app.kubernetes.io/name=llmd,app.kubernetes.io/component=llminferenceservice-router-scheduler"
)

//go:embed fixtures/worker-pod.yaml
var workerPod string

//go:embed fixtures/kserve-presets.yaml
var kservePresets string

func installKServe(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	ctxInstall, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	r := cfg.Client().Resources()
	apply := decoder.ApplyHandler(r, func(opts *metav1.PatchOptions) {
		opts.FieldManager = "llmd-e2e"
	})
	for _, manifest := range []string{
		"https://github.com/cert-manager/cert-manager/releases/download/v1.17.0/cert-manager.yaml",
		"https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.5.1/standard-install.yaml",
		"https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/v1.5.0/v1-manifests.yaml",
	} {
		if err := decoder.DecodeURL(ctxInstall, manifest, apply); err != nil {
			return ctx, fmt.Errorf("install KServe prerequisite %s: %w", manifest, err)
		}
	}
	ready := conditions.New(r)
	for _, name := range []string{"cert-manager", "cert-manager-cainjector", "cert-manager-webhook"} {
		if err := wait.For(ready.DeploymentAvailable(name, "cert-manager"),
			wait.WithContext(ctxInstall), wait.WithTimeout(3*time.Minute), wait.WithInterval(time.Second)); err != nil {
			return ctx, fmt.Errorf("wait for %s: %w", name, err)
		}
	}
	if err := r.Create(ctxInstall, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kserve"}}); err != nil {
		return ctx, err
	}
	for _, chart := range []string{"kserve-llmisvc-crd", "kserve-llmisvc-resources"} {
		asset := fmt.Sprintf("https://github.com/kserve/kserve/releases/download/%s/helm-chart-%s-%s.tgz", kserveRelease, chart, kserveRelease)
		cmd := exec.CommandContext(ctxInstall, "helm", "template", chart, asset, "--namespace", "kserve")
		if chart == "kserve-llmisvc-resources" {
			cmd.Args = append(cmd.Args, "--set", "kserve.llmisvc.createGIECRDs=false")
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		rendered, err := cmd.Output()
		if err != nil {
			return ctx, fmt.Errorf("render %s: %w: %s", chart, err, stderr.String())
		}
		if err := decoder.DecodeEach(ctxInstall, bytes.NewReader(rendered), apply); err != nil {
			return ctx, fmt.Errorf("apply %s: %w", chart, err)
		}
	}
	if err := wait.For(ready.DeploymentAvailable("llmisvc-controller-manager", "kserve"),
		wait.WithContext(ctxInstall), wait.WithTimeout(4*time.Minute), wait.WithInterval(time.Second)); err != nil {
		return ctx, fmt.Errorf("wait for KServe LLMInferenceService controller: %w", err)
	}
	if err := applyKServeResource(ctxInstall, kservePresets, apply); err != nil {
		return ctx, fmt.Errorf("install KServe fixture presets: %w", err)
	}
	return ctx, nil
}

// Deployment availability can precede webhook Service reachability and CA
// injection. Retry transient admission errors, but surface invalid specs at once.
func applyKServeResource(ctx context.Context, manifest string, apply decoder.HandlerFunc) error {
	var lastErr error
	err := wait.For(func(ctx context.Context) (bool, error) {
		lastErr = decoder.DecodeEach(ctx, strings.NewReader(manifest), apply)
		if apierrors.IsInternalError(lastErr) || apierrors.IsServiceUnavailable(lastErr) {
			return false, nil
		}
		return lastErr == nil, lastErr
	}, wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())
	if err != nil && lastErr != nil {
		return lastErr
	}
	return err
}

func llmService() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("serving.kserve.io/v1alpha2")
	obj.SetKind("LLMInferenceService")
	obj.SetName(modelService)
	obj.SetNamespace(fixtureNamespace)
	return obj
}

func installModel(ctx context.Context, r *resources.Resources, apply decoder.HandlerFunc) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "worker-ingress", Namespace: fixtureNamespace}, Data: map[string]string{"request_log.py": workerLogger}}
	if err := r.Create(ctx, cm); err != nil {
		return err
	}
	indent := func(source, padding string) string {
		return padding + strings.ReplaceAll(strings.TrimSuffix(source, "\n"), "\n", "\n"+padding)
	}
	manifest, err := renderFixture("llminferenceservice.yaml.tmpl", map[string]string{
		"WorkerPod":    indent(workerPod, "    "),
		"PickerConfig": indent(prefixPicker, "          "),
	})
	if err != nil {
		return err
	}
	if err := applyKServeResource(ctx, string(manifest), apply); err != nil {
		return fmt.Errorf("apply LLMInferenceService: %w", err)
	}

	svc := llmService()
	if err := r.Get(ctx, modelService, fixtureNamespace, svc); err != nil {
		return err
	}
	pool := &unstructured.Unstructured{}
	pool.SetAPIVersion("inference.networking.k8s.io/v1")
	pool.SetKind("InferencePool")
	for _, child := range []struct {
		name string
		obj  k8s.Object
	}{
		{workerDeployment, &appsv1.Deployment{}},
		{pickerDeployment, &appsv1.Deployment{}},
		{pickerService, &corev1.Service{}},
		{modelService + "-inference-pool", pool},
	} {
		err := wait.For(func(ctx context.Context) (bool, error) {
			if err := r.Get(ctx, child.name, fixtureNamespace, child.obj); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
			if !metav1.IsControlledBy(child.obj, svc) {
				return false, fmt.Errorf("expected controller owner UID %s", svc.GetUID())
			}
			return true, nil
		}, wait.WithContext(ctx), wait.WithTimeout(2*time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())
		if err != nil {
			return fmt.Errorf("wait for KServe-owned %s: %w", child.name, err)
		}
	}
	return nil
}
