package webhook

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func newMutatorWith(t *testing.T, cfg *WebhookConfig) *PodMutator {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	m := NewPodMutator(fake.NewClientBuilder().WithScheme(scheme).Build(), zap.NewNop(), cfg)
	require.NoError(t, m.InjectDecoder(admission.NewDecoder(scheme)))
	return m
}

func injectPod(ns string, ann map[string]string) *corev1.Pod {
	a := map[string]string{"keeper.security/inject": "true", "keeper.security/secret": "demo"}
	for k, v := range ann {
		a[k] = v
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: ns, Annotations: a},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
	}
}

func patchText(resp admission.Response) string {
	s := ""
	for _, p := range resp.Patches {
		b, _ := p.MarshalJSON()
		s += string(b)
	}
	return s
}

// The chart's defaults.authSecretName lets pods omit keeper.security/ksm-config.
func TestHandle_UsesDefaultKSMConfig(t *testing.T) {
	cfg := DefaultWebhookConfig()
	cfg.DefaultAuthSecretName = "cluster-ksm"
	m := newMutatorWith(t, cfg)

	resp := m.Handle(context.Background(), buildAdmissionRequest(t, "team-a", injectPod("team-a", nil)))

	require.True(t, resp.Allowed, "%v", resp.Result)
	assert.Contains(t, patchText(resp), `"cluster-ksm"`)
}

// The chart's sidecar settings reach the injected containers.
func TestHandle_AppliesSidecarSettings(t *testing.T) {
	cfg := DefaultWebhookConfig()
	cfg.SidecarImagePullPolicy = corev1.PullAlways
	cfg.CPULimit, cfg.MemoryLimit = "123m", "77Mi"
	m := newMutatorWith(t, cfg)

	resp := m.Handle(context.Background(), buildAdmissionRequest(t, "team-a",
		injectPod("team-a", map[string]string{"keeper.security/ksm-config": "ksm"})))

	require.True(t, resp.Allowed, "%v", resp.Result)
	p := patchText(resp)
	assert.Contains(t, p, `"imagePullPolicy":"Always"`)
	assert.Contains(t, p, `"123m"`)
	assert.Contains(t, p, `"77Mi"`)
}

// The chart's excludedNamespaces are honored, including ones beyond the built-in list.
func TestHandle_ExcludedNamespacesFromConfig(t *testing.T) {
	cfg := DefaultWebhookConfig()
	cfg.ExcludedNamespaces = []string{"cert-manager"}
	m := newMutatorWith(t, cfg)

	resp := m.Handle(context.Background(), buildAdmissionRequest(t, "cert-manager",
		injectPod("cert-manager", map[string]string{"keeper.security/ksm-config": "ksm"})))

	assert.True(t, resp.Allowed)
	assert.Empty(t, resp.Patches)
	assert.Contains(t, resp.Result.Message, "excluded")
}
