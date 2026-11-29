//go:build e2e

// End-to-end tests: real pods injected by the deployed webhook, fetching from a real Keeper vault.
//
// Prerequisites (make e2e sets them up on Kind; see TESTING.md):
//   - the injector deployed with test/e2e/deploy.sh
//   - E2E_KSM_CONFIG: base64 KSM config of the e2e test application, which has read-only access to
//     the fixture records below
//   - optional E2E_MITM_IP and E2E_MITM_CA_FILE from test/e2e/mitm.sh for the custom-CA tests
//   - optional E2E_KUBE_CONTEXT (default: the current context)
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// Fixture records of the e2e test application (shared folder keeper-k8s-injector-e2e).
// The values are dummy test data.
const (
	fixtureFolder       = "keeper-k8s-injector-e2e"
	fixtureSubfolder    = "keeper-k8s-injector-e2e/sub"
	fixtureLoginUID     = "1-hDhbfWdmFNLSxlkoj6SA" // e2e-login
	fixtureSubfolderUID = "r7iJ_U-kIebcLbUSFdHaLQ"
)

var fixtureLogin = map[string]string{
	"login": "e2e-user", "password": "e2e-password-1", "url": "https://e2e.example.test", "cusf": "e2e-custom-1",
}

var fixtureDB = map[string]string{
	"login": "e2e-db-user", "password": "e2e-db-password", "host": "db.e2e.example.test",
}

const fixtureFileContent = "keeper-k8s-injector e2e attachment\n"

var (
	clientset   *kubernetes.Clientset
	kubeContext string
	namespace   string
	mitmIP      string
)

func TestMain(m *testing.M) {
	ksmConfig := os.Getenv("E2E_KSM_CONFIG")
	if ksmConfig == "" {
		fmt.Println("E2E_KSM_CONFIG not set; skipping e2e tests")
		os.Exit(0)
	}
	kubeContext = os.Getenv("E2E_KUBE_CONTEXT")
	mitmIP = os.Getenv("E2E_MITM_IP")

	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext},
	).ClientConfig()
	if err != nil {
		fmt.Println("kube config:", err)
		os.Exit(1)
	}
	clientset = kubernetes.NewForConfigOrDie(cfg)

	namespace = fmt.Sprintf("keeper-e2e-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Intn(100000))
	if err := setupNamespace(ksmConfig); err != nil {
		fmt.Println("setup:", err)
		os.Exit(1)
	}
	code := m.Run()
	if os.Getenv("E2E_KEEP_NAMESPACE") == "" {
		_ = clientset.CoreV1().Namespaces().Delete(context.Background(), namespace, metav1.DeleteOptions{})
	} else {
		fmt.Println("kept namespace", namespace)
	}
	os.Exit(code)
}

func setupNamespace(ksmConfig string) error {
	ctx := context.Background()
	if _, err := clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
		return err
	}
	if _, err := clientset.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keeper-credentials"},
		StringData: map[string]string{"config": ksmConfig},
	}, metav1.CreateOptions{}); err != nil {
		return err
	}
	// The sidecar updates K8s Secrets as the pod's ServiceAccount.
	if _, err := clientset.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "rotator"}}, metav1.CreateOptions{}); err != nil {
		return err
	}
	if _, err := clientset.RbacV1().Roles(namespace).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "rotator"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "update", "patch"}}},
	}, metav1.CreateOptions{}); err != nil {
		return err
	}
	if _, err := clientset.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "rotator"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "rotator"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "rotator", Namespace: namespace}},
	}, metav1.CreateOptions{}); err != nil {
		return err
	}
	if caFile := os.Getenv("E2E_MITM_CA_FILE"); mitmIP != "" && caFile != "" {
		ca, err := os.ReadFile(caFile)
		if err != nil {
			return err
		}
		if _, err := clientset.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "mitm-ca"}, Data: map[string]string{"ca.crt": string(ca)},
		}, metav1.CreateOptions{}); err != nil {
			return err
		}
		if _, err := clientset.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "mitm-ca"}, StringData: map[string]string{"corp.pem": string(ca)},
		}, metav1.CreateOptions{}); err != nil {
			return err
		}
		if _, err := clientset.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-ca"}, Data: map[string]string{"ca.crt": "not a certificate"},
		}, metav1.CreateOptions{}); err != nil {
			return err
		}
	}
	return nil
}

// ---------- helpers

type podOpts struct {
	serviceAccount string
	ports          []corev1.ContainerPort
	intercepted    bool // resolve keepersecurity.com to the mitm proxy
}

// injectAnnotations are added to every injected test pod.
var injectAnnotations = map[string]string{
	"keeper.security/inject":     "true",
	"keeper.security/ksm-config": "keeper-credentials",
}

func newPod(name string, ann map[string]string, o podOpts) *corev1.Pod {
	a := map[string]string{}
	for k, v := range injectAnnotations {
		a[k] = v
	}
	for k, v := range ann {
		if v == "" {
			delete(a, k)
		} else {
			a[k] = v
		}
	}
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: a},
		Spec: corev1.PodSpec{
			RestartPolicy:      corev1.RestartPolicyNever,
			ServiceAccountName: o.serviceAccount,
			Containers: []corev1.Container{{
				Name: "app", Image: "busybox:1.37", ImagePullPolicy: corev1.PullIfNotPresent,
				Command: []string{"sh", "-c", "sleep 3600"}, Ports: o.ports,
			}},
		},
	}
	if o.intercepted {
		p.Spec.HostAliases = []corev1.HostAlias{{IP: mitmIP, Hostnames: []string{"keepersecurity.com"}}}
	}
	return p
}

// createPod creates the pod and returns the admission error, if any.
func createPod(t *testing.T, p *corev1.Pod) error {
	t.Helper()
	_, err := clientset.CoreV1().Pods(namespace).Create(context.Background(), p, metav1.CreateOptions{})
	return err
}

type outcome string

const (
	ready      outcome = "Ready"
	initFailed outcome = "InitFailed"
)

// waitPod waits until the app container is ready or an init container exits non-zero.
func waitPod(t *testing.T, name string) outcome {
	t.Helper()
	deadline := time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) {
		p, err := clientset.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		for _, s := range p.Status.InitContainerStatuses {
			if s.State.Terminated != nil && s.State.Terminated.ExitCode != 0 {
				return initFailed
			}
		}
		for _, s := range p.Status.ContainerStatuses {
			if s.Name == "app" && s.Ready {
				return ready
			}
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("pod %s: neither ready nor failed in time", name)
	return ""
}

// run creates the pod, requires the expected outcome, and returns the pod.
func run(t *testing.T, name string, ann map[string]string, o podOpts, want outcome) *corev1.Pod {
	t.Helper()
	p := newPod(name, ann, o)
	require.NoError(t, createPod(t, p))
	got := waitPod(t, name)
	if got != want {
		t.Fatalf("pod %s: %s, want %s\ninit logs:\n%s", name, got, want, logs(t, name, "keeper-secrets-init"))
	}
	live, err := clientset.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return live
}

func kubectl(args ...string) ([]byte, error) {
	if kubeContext != "" {
		args = append([]string{"--context", kubeContext}, args...)
	}
	var stderr bytes.Buffer
	cmd := exec.Command("kubectl", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return out, nil
}

func readFile(t *testing.T, pod, path string) string {
	t.Helper()
	out, err := kubectl("-n", namespace, "exec", pod, "-c", "app", "--", "cat", path)
	require.NoError(t, err)
	return string(out)
}

func readJSON(t *testing.T, pod, path string) map[string]string {
	t.Helper()
	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(readFile(t, pod, path)), &raw), "file %s", path)
	m := map[string]string{}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			m[k] = s
		} else {
			b, _ := json.Marshal(v)
			m[k] = string(b)
		}
	}
	return m
}

func logs(t *testing.T, pod, container string) string {
	t.Helper()
	b, err := clientset.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{Container: container}).DoRaw(context.Background())
	if err != nil {
		return "(no logs: " + err.Error() + ")"
	}
	return string(b)
}

func container(p *corev1.Pod, name string) *corev1.Container {
	for i := range p.Spec.Containers {
		if p.Spec.Containers[i].Name == name {
			return &p.Spec.Containers[i]
		}
	}
	for i := range p.Spec.InitContainers {
		if p.Spec.InitContainers[i].Name == name {
			return &p.Spec.InitContainers[i]
		}
	}
	return nil
}

func assertSubset(t *testing.T, want, got map[string]string) {
	t.Helper()
	for k, v := range want {
		assert.Equal(t, v, got[k], "field %s", k)
	}
}

// ---------- injection modes

func TestInjection(t *testing.T) {
	initOnly := map[string]string{"keeper.security/init-only": "true"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range initOnly {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	t.Run("title", func(t *testing.T) {
		t.Parallel()
		run(t, "title", with(map[string]string{"keeper.security/secret": "e2e-login"}), podOpts{}, ready)
		assertSubset(t, fixtureLogin, readJSON(t, "title", "/keeper/secrets/e2e-login.json"))
	})
	t.Run("multiple-titles", func(t *testing.T) {
		t.Parallel()
		run(t, "multi", with(map[string]string{"keeper.security/secrets": "e2e-login, e2e-db"}), podOpts{}, ready)
		assertSubset(t, fixtureLogin, readJSON(t, "multi", "/keeper/secrets/e2e-login.json"))
		assertSubset(t, fixtureDB, readJSON(t, "multi", "/keeper/secrets/e2e-db.json"))
	})
	t.Run("custom-path", func(t *testing.T) {
		t.Parallel()
		run(t, "custom-path", with(map[string]string{"keeper.security/secret-db": "e2e-db:/keeper/secrets/sub/db.json"}), podOpts{}, ready)
		assertSubset(t, fixtureDB, readJSON(t, "custom-path", "/keeper/secrets/sub/db.json"))
	})
	t.Run("single-field", func(t *testing.T) {
		t.Parallel()
		run(t, "field", with(map[string]string{"keeper.security/secret-pw": "e2e-login[password]:/keeper/secrets/pw"}), podOpts{}, ready)
		assert.Equal(t, fixtureLogin["password"], readFile(t, "field", "/keeper/secrets/pw"))
	})
	t.Run("notation", func(t *testing.T) {
		t.Parallel()
		run(t, "notation", with(map[string]string{
			"keeper.security/secret-np": "keeper://" + fixtureLoginUID + "/field/password:/keeper/secrets/np",
			"keeper.security/secret-cf": "keeper://" + fixtureLoginUID + "/custom_field/cusf:/keeper/secrets/cf",
		}), podOpts{}, ready)
		assert.Equal(t, fixtureLogin["password"], readFile(t, "notation", "/keeper/secrets/np"))
		assert.Equal(t, fixtureLogin["cusf"], readFile(t, "notation", "/keeper/secrets/cf"))
	})
	t.Run("env-format-and-template", func(t *testing.T) {
		t.Parallel()
		run(t, "formats", with(map[string]string{"keeper.security/config": `secrets:
  - record: e2e-login
    path: /keeper/secrets/login.env
    fields: [password, login]
    format: env
  - record: e2e-db
    path: /keeper/secrets/db.url
    template: "postgres://{{ .login }}:{{ .password }}@{{ .host }}:5432/app"
`}), podOpts{}, ready)
		assert.Equal(t, "LOGIN=e2e-user\nPASSWORD=e2e-password-1\n", readFile(t, "formats", "/keeper/secrets/login.env"), "env keys are sorted")
		assert.Equal(t, "postgres://e2e-db-user:e2e-db-password@db.e2e.example.test:5432/app", readFile(t, "formats", "/keeper/secrets/db.url"))
	})
	t.Run("file-attachment", func(t *testing.T) {
		t.Parallel()
		run(t, "file", with(map[string]string{"keeper.security/file-att": "e2e-file:e2e.txt:/keeper/secrets/e2e.txt"}), podOpts{}, ready)
		assert.Equal(t, fixtureFileContent, readFile(t, "file", "/keeper/secrets/e2e.txt"))
	})
	t.Run("folder-by-uid", func(t *testing.T) {
		t.Parallel()
		run(t, "folder-uid", with(map[string]string{
			"keeper.security/folder-uid":  fixtureSubfolderUID,
			"keeper.security/folder-path": "/keeper/secrets/nested",
		}), podOpts{}, ready)
		assertSubset(t, map[string]string{"login": "nested-user", "password": "nested-password"}, readJSON(t, "folder-uid", "/keeper/secrets/nested/e2e-nested.json"))
	})
	t.Run("folder-by-path", func(t *testing.T) {
		t.Parallel()
		run(t, "folder-path", with(map[string]string{
			"keeper.security/folder":      fixtureSubfolder,
			"keeper.security/folder-path": "/keeper/secrets/nested",
		}), podOpts{}, ready)
		assertSubset(t, map[string]string{"login": "nested-user"}, readJSON(t, "folder-path", "/keeper/secrets/nested/e2e-nested.json"))
	})
	t.Run("env-vars", func(t *testing.T) {
		t.Parallel()
		p := run(t, "envvars", with(map[string]string{
			"keeper.security/secret":          "e2e-login",
			"keeper.security/inject-env-vars": "true",
			"keeper.security/env-prefix":      "E2E_",
		}), podOpts{}, ready)
		env := map[string]string{}
		for _, e := range container(p, "app").Env {
			env[e.Name] = e.Value
		}
		assertSubset(t, map[string]string{"E2E_LOGIN": "e2e-user", "E2E_PASSWORD": "e2e-password-1", "E2E_CUSF": "e2e-custom-1"}, env)
	})
	t.Run("k8s-secret", func(t *testing.T) {
		t.Parallel()
		run(t, "k8s-secret", with(map[string]string{
			"keeper.security/secret":               "e2e-db",
			"keeper.security/inject-as-k8s-secret": "true",
			"keeper.security/k8s-secret-name":      "e2e-db-secret",
		}), podOpts{}, ready)
		s, err := clientset.CoreV1().Secrets(namespace).Get(context.Background(), "e2e-db-secret", metav1.GetOptions{})
		require.NoError(t, err)
		for k, v := range fixtureDB {
			assert.Equal(t, v, string(s.Data[k]), "Secret key %s", k)
		}
	})
	t.Run("legacy-auth-secret-annotation", func(t *testing.T) {
		t.Parallel()
		run(t, "legacy-auth", with(map[string]string{
			"keeper.security/ksm-config":  "",
			"keeper.security/auth-secret": "keeper-credentials",
			"keeper.security/secret":      "e2e-login",
		}), podOpts{}, ready)
		assertSubset(t, fixtureLogin, readJSON(t, "legacy-auth", "/keeper/secrets/e2e-login.json"))
	})
	t.Run("no-annotation-not-mutated", func(t *testing.T) {
		t.Parallel()
		p := newPod("plain", nil, podOpts{})
		p.Annotations = nil
		require.NoError(t, createPod(t, p))
		assert.Equal(t, ready, waitPod(t, "plain"))
		live, err := clientset.CoreV1().Pods(namespace).Get(context.Background(), "plain", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Empty(t, live.Spec.InitContainers)
		assert.Len(t, live.Spec.Containers, 1)
	})
}

// ---------- sidecar mode

func TestSidecar(t *testing.T) {
	t.Run("refresh", func(t *testing.T) {
		t.Parallel()
		run(t, "refresh", map[string]string{
			"keeper.security/secret":           "e2e-login",
			"keeper.security/init-only":        "false",
			"keeper.security/refresh-interval": "10s",
		}, podOpts{}, ready)
		time.Sleep(25 * time.Second)
		l := logs(t, "refresh", "keeper-secrets-sidecar")
		assert.GreaterOrEqual(t, strings.Count(l, `"secret fetch cycle complete"`), 2, "sidecar log:\n%s", l)
		assert.NotContains(t, l, `"level":"error"`)
		assertSubset(t, fixtureLogin, readJSON(t, "refresh", "/keeper/secrets/e2e-login.json"))
	})
	t.Run("k8s-secret-rotation", func(t *testing.T) {
		t.Parallel()
		run(t, "rotation", map[string]string{
			"keeper.security/secret":               "e2e-login",
			"keeper.security/inject-as-k8s-secret": "true",
			"keeper.security/k8s-secret-name":      "e2e-rotated",
			"keeper.security/k8s-secret-rotation":  "true",
			"keeper.security/init-only":            "false",
			"keeper.security/refresh-interval":     "10s",
		}, podOpts{serviceAccount: "rotator"}, ready)
		time.Sleep(25 * time.Second)
		l := logs(t, "rotation", "keeper-secrets-sidecar")
		assert.Contains(t, l, "updated K8s Secret", "sidecar log:\n%s", l)
		assert.NotContains(t, l, "forbidden")
	})
	t.Run("app-on-port-8080", func(t *testing.T) {
		t.Parallel()
		p := run(t, "port8080", map[string]string{
			"keeper.security/secret":    "e2e-login",
			"keeper.security/init-only": "false",
		}, podOpts{ports: []corev1.ContainerPort{{ContainerPort: 8080}}}, ready)
		probe := container(p, "keeper-secrets-sidecar").ReadinessProbe
		require.NotNil(t, probe)
		assert.NotEqual(t, int32(8080), probe.HTTPGet.Port.IntVal, "the sidecar must not share the app's port")
	})
}

// ---------- errors

func TestErrors(t *testing.T) {
	failing := func(name, record string, extra map[string]string) string {
		ann := map[string]string{
			"keeper.security/secret":        record,
			"keeper.security/fail-on-error": "true",
			"keeper.security/init-only":     "true",
		}
		for k, v := range extra {
			ann[k] = v
		}
		run(t, name, ann, podOpts{}, initFailed)
		return logs(t, name, "keeper-secrets-init")
	}

	t.Run("missing-record", func(t *testing.T) {
		t.Parallel()
		l := failing("missing", "e2e-missing", nil)
		assert.Contains(t, l, "no record found with title: e2e-missing")
		assert.Contains(t, l, "secret not found")
		assert.NotContains(t, l, "failed after", "a missing record must not be retried")
	})
	t.Run("ambiguous-title-strict", func(t *testing.T) {
		t.Parallel()
		l := failing("ambiguous", "e2e-dup", map[string]string{"keeper.security/strict-lookup": "true"})
		assert.Contains(t, l, "multiple records (2) found with title: e2e-dup (strict mode enabled)")
		assert.Contains(t, l, "several records match (strict lookup)")
		assert.NotContains(t, l, "failed after")
	})
	t.Run("ambiguous-title-default-uses-one", func(t *testing.T) {
		t.Parallel()
		run(t, "dup-default", map[string]string{"keeper.security/secret": "e2e-dup", "keeper.security/init-only": "true"}, podOpts{}, ready)
		assert.Contains(t, []string{"dup-one", "dup-two"}, readJSON(t, "dup-default", "/keeper/secrets/e2e-dup.json")["login"])
	})
	t.Run("missing-record-tolerated", func(t *testing.T) {
		t.Parallel()
		run(t, "tolerated", map[string]string{
			"keeper.security/secret":        "e2e-missing",
			"keeper.security/fail-on-error": "false",
			"keeper.security/init-only":     "true",
		}, podOpts{}, ready)
	})
	t.Run("output-path-outside-shared-volume", func(t *testing.T) {
		t.Parallel()
		err := createPod(t, newPod("bad-path", map[string]string{"keeper.security/secret-x": "e2e-login:/app/x.json"}, podOpts{}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be under /keeper/secrets")
	})
}

// ---------- custom CA behind a TLS-intercepting proxy

func TestCustomCA(t *testing.T) {
	if mitmIP == "" {
		t.Skip("E2E_MITM_IP not set (run test/e2e/mitm.sh)")
	}
	viaProxy := podOpts{intercepted: true}
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{"keeper.security/secret": "e2e-login", "keeper.security/fail-on-error": "true", "keeper.security/init-only": "true"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	t.Run("configmap", func(t *testing.T) {
		t.Parallel()
		run(t, "ca-configmap", base(map[string]string{"keeper.security/ca-cert-configmap": "mitm-ca"}), viaProxy, ready)
		assertSubset(t, fixtureLogin, readJSON(t, "ca-configmap", "/keeper/secrets/e2e-login.json"))
	})
	t.Run("secret-custom-key", func(t *testing.T) {
		t.Parallel()
		run(t, "ca-secret", base(map[string]string{"keeper.security/ca-cert-secret": "mitm-ca", "keeper.security/ca-cert-key": "corp.pem"}), viaProxy, ready)
		assertSubset(t, fixtureLogin, readJSON(t, "ca-secret", "/keeper/secrets/e2e-login.json"))
	})
	t.Run("sidecar-refresh", func(t *testing.T) {
		t.Parallel()
		run(t, "ca-sidecar", map[string]string{
			"keeper.security/secret":            "e2e-login",
			"keeper.security/init-only":         "false",
			"keeper.security/refresh-interval":  "10s",
			"keeper.security/ca-cert-configmap": "mitm-ca",
		}, viaProxy, ready)
		time.Sleep(25 * time.Second)
		l := logs(t, "ca-sidecar", "keeper-secrets-sidecar")
		assert.GreaterOrEqual(t, strings.Count(l, `"written":1`), 2, "sidecar log:\n%s", l)
		assert.NotContains(t, l, "x509")
	})
	t.Run("without-ca-fails", func(t *testing.T) {
		t.Parallel()
		run(t, "ca-none", base(nil), viaProxy, initFailed)
		assert.Contains(t, logs(t, "ca-none", "keeper-secrets-init"), "x509", "proves the proxy really intercepts")
	})
	t.Run("invalid-ca-reported", func(t *testing.T) {
		t.Parallel()
		run(t, "ca-invalid", base(map[string]string{"keeper.security/ca-cert-configmap": "bad-ca"}), viaProxy, initFailed)
		assert.Contains(t, logs(t, "ca-invalid", "keeper-secrets-init"), "no PEM certificates")
	})
}
