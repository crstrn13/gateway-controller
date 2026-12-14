package llmd

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/praxis-proxy/e2e-framework/klient/decoder"
	"github.com/praxis-proxy/e2e-framework/klient/k8s"
	"github.com/praxis-proxy/e2e-framework/klient/k8s/resources"
	"github.com/praxis-proxy/e2e-framework/klient/wait"
	"github.com/praxis-proxy/e2e-framework/klient/wait/conditions"
	"github.com/praxis-proxy/e2e-framework/pkg/envconf"
	"github.com/praxis-proxy/e2e-framework/support/vind"
	"github.com/praxis-proxy/e2e-framework/third_party/kustomize"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var (
	clusterName = envconf.RandomName("llmd-e2e", 28)
	vindCluster = vind.NewCluster(clusterName)
	workerNames = []string{"worker-a", "worker-b"}
)

const (
	fixtureNamespace = "llmd-e2e"
	managerNamespace = "gateway-controller-system"
	managerName      = "gateway-controller-controller-manager"
	managerImage     = "gateway-controller:dev"
	managerTimeout   = 2 * time.Minute
	inferencePoolCRD = "https://raw.githubusercontent.com/kubernetes-sigs/" +
		"gateway-api-inference-extension/v1.0.1/config/crd/bases/inference.networking.k8s.io_inferencepools.yaml"
)

type gatewayURLKey struct{}

//go:embed fixtures/*.yaml.tmpl
var fixtureTemplates embed.FS

var manifests = template.Must(template.New("fixtures").Option("missingkey=error").
	ParseFS(fixtureTemplates, "fixtures/*.yaml.tmpl"))

//go:embed fixtures/prefix-picker.yaml
var prefixPicker string

//go:embed fixtures/request_log.py
var workerLogger string

//go:embed fixtures/epp.yaml
var pickerManifest string

func renderFixture(name string, values map[string]string) ([]byte, error) {
	var rendered bytes.Buffer
	if err := manifests.ExecuteTemplate(&rendered, name, values); err != nil {
		return nil, fmt.Errorf("render %s: %w", name, err)
	}
	return rendered.Bytes(), nil
}

func installManager(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	manifest, err := kustomize.Build("../../config/default")
	if err != nil {
		return ctx, err
	}
	r := cfg.Client().Resources()
	apply := decoder.ApplyHandler(r, func(options *metav1.PatchOptions) {
		options.FieldManager = "llmd-e2e"
	})
	setManagerImage := decoder.MutateOption(func(obj k8s.Object) error {
		if deployment, ok := obj.(*appsv1.Deployment); ok && deployment.Name == managerName {
			for i := range deployment.Spec.Template.Spec.Containers {
				container := &deployment.Spec.Template.Spec.Containers[i]
				if container.Name == "manager" {
					container.Image = managerImage
					container.ImagePullPolicy = corev1.PullIfNotPresent
					return nil
				}
			}
			return fmt.Errorf("manager container not found in rendered deployment %s", managerName)
		}
		return nil
	})
	if err := decoder.DecodeEach(ctx, bytes.NewReader(manifest), apply, setManagerImage); err != nil {
		return ctx, fmt.Errorf("apply gateway controller manifests: %w", err)
	}
	return ctx, wait.For(conditions.New(r).DeploymentAvailable(managerName, managerNamespace),
		wait.WithContext(ctx), wait.WithTimeout(managerTimeout), wait.WithInterval(time.Second), wait.WithImmediate())
}

func installRoutingFixture(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	image := os.Getenv("LLMD_PRAXIS_IMAGE")
	if image == "" {
		image = "praxis-ai:llmd-e2e"
	}
	r := cfg.Client().Resources(fixtureNamespace)
	apply := decoder.ApplyHandler(r, func(options *metav1.PatchOptions) {
		options.FieldManager = "llmd-e2e"
	})
	if err := decoder.DecodeURL(ctx, inferencePoolCRD, apply); err != nil {
		return ctx, fmt.Errorf("apply InferencePool CRD: %w", err)
	}
	ready := conditions.New(r)
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "inferencepools.inference.networking.k8s.io"},
	}
	if err := wait.For(ready.ResourceMatch(crd, func(k8s.Object) bool {
		for _, condition := range crd.Status.Conditions {
			if condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue {
				return true
			}
		}
		return false
	}), wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate()); err != nil {
		return ctx, fmt.Errorf("wait for InferencePool CRD to be established: %w", err)
	}

	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "worker-ingress", Namespace: fixtureNamespace}, Data: map[string]string{"request_log.py": workerLogger}}
	if err := r.Create(ctx, cm); err != nil {
		return ctx, err
	}
	for _, worker := range workerNames {
		manifest, err := renderFixture("vllm.yaml.tmpl", map[string]string{"Worker": worker})
		if err != nil {
			return ctx, err
		}
		if err := decoder.DecodeEach(ctx, bytes.NewReader(manifest), apply); err != nil {
			return ctx, fmt.Errorf("apply %s worker manifests: %w", worker, err)
		}
	}
	if err := decoder.DecodeEach(ctx, strings.NewReader(pickerManifest), apply, decoder.MutateOption(func(obj k8s.Object) error {
		if dep, ok := obj.(*appsv1.Deployment); ok && dep.Name == "llmd-epp" {
			picker := &dep.Spec.Template.Spec.Containers[0]
			picker.Args = append(picker.Args, "--config-text="+prefixPicker)
		}
		return nil
	})); err != nil {
		return ctx, fmt.Errorf("apply EPP manifests: %w", err)
	}
	proxyYAML, err := renderFixture("proxy.yaml.tmpl", map[string]string{"Image": image})
	if err != nil {
		return ctx, err
	}
	if err := decoder.DecodeEach(ctx, bytes.NewReader(proxyYAML), apply); err != nil {
		return ctx, fmt.Errorf("apply Proxy manifest: %w", err)
	}

	for _, name := range append([]string{"llmd-epp", "llmd-proxy"}, workerNames...) {
		if err := wait.For(ready.DeploymentAvailable(name, fixtureNamespace),
			wait.WithContext(ctx), wait.WithTimeout(12*time.Minute), wait.WithInterval(time.Second), wait.WithImmediate()); err != nil {
			return ctx, fmt.Errorf("wait for %s Deployment to be available: %w", name, err)
		}
	}

	proxy := &unstructured.Unstructured{}
	proxy.SetAPIVersion("praxis.io/v1alpha1")
	proxy.SetKind("Proxy")
	proxy.SetName("llmd-proxy")
	proxy.SetNamespace(fixtureNamespace)
	if err := wait.For(ready.ResourceMatch(proxy, func(k8s.Object) bool {
		return hasTrueCondition(proxy, "Ready", "DeploymentReady")
	}), wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate()); err != nil {
		return ctx, fmt.Errorf("wait for Proxy Ready with reason DeploymentReady: %w", err)
	}
	return ctx, wait.For(ready.ResourceListMatchN(&discoveryv1.EndpointSliceList{}, 1, func(obj k8s.Object) bool {
		for _, endpoint := range obj.(*discoveryv1.EndpointSlice).Endpoints {
			if endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready && len(endpoint.Addresses) != 0 {
				return true
			}
		}
		return false
	}, resources.WithLabelSelector(discoveryv1.LabelServiceName+"=llmd-proxy")),
		wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())
}

func waitForGatewayLoadBalancer(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	r := cfg.Client().Resources()
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "llmd-proxy", Namespace: fixtureNamespace}}
	var address string
	err := wait.For(conditions.New(r).ResourceMatch(service, func(k8s.Object) bool {
		if service.Spec.Type != corev1.ServiceTypeLoadBalancer {
			return false
		}
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			ip, err := netip.ParseAddr(ingress.IP)
			if err != nil {
				continue
			}
			for _, port := range service.Spec.Ports {
				if port.Name == "inference" {
					address = net.JoinHostPort(ip.String(), strconv.Itoa(int(port.Port)))
					return true
				}
			}
		}
		return false
	}), wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())
	if err != nil {
		return ctx, fmt.Errorf("wait for Praxis LoadBalancer address: %w", err)
	}
	// Vind's HAProxy can accept TCP before its NodePort backend becomes healthy.
	url := "http://" + address
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	var lastRequestErr error
	err = wait.For(func(ctx context.Context) (bool, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false, err
		}
		response, err := client.Do(request)
		lastRequestErr = err
		if err != nil {
			return false, nil
		}
		// Any HTTP response shows that the connection reached Praxis. The
		// routing test makes the actual inference and verifies its response.
		return true, response.Body.Close()
	}, wait.WithContext(ctx), wait.WithTimeout(30*time.Second), wait.WithInterval(time.Second), wait.WithImmediate())
	if err != nil {
		return ctx, fmt.Errorf("reach Praxis LoadBalancer %s from the test host: %w (last request: %v)", address, err, lastRequestErr)
	}
	return context.WithValue(ctx, gatewayURLKey{}, url), nil
}

func hasTrueCondition(obj *unstructured.Unstructured, conditionType, reason string) bool {
	status, _, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil {
		return false
	}
	for _, entry := range status {
		condition, ok := entry.(map[string]any)
		if ok && condition["type"] == conditionType && condition["status"] == "True" &&
			(reason == "" || condition["reason"] == reason) {
			return true
		}
	}
	return false
}
