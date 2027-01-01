package kamajik8s

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/observability"
)

func TestKubernetesUpstreamMetrics(t *testing.T) {
	m := observability.NewMetrics("test")
	defer observability.Use(observability.Current())
	observability.Use(m)
	c := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "response-canary", 503)
	})
	if _, err := c.GetNamespace(t.Context(), "namespace-canary"); err == nil {
		t.Fatal("upstream error lost")
	}
	token := strings.Repeat("t", 32)
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	m.Handler(token).ServeHTTP(w, r)
	if body := w.Body.String(); strings.Contains(body, "canary") || !strings.Contains(body, `proxcloud_upstream_request_duration_seconds_count{outcome="5xx",system="kubernetes"} 1`+"\n") {
		t.Fatal("want one 5xx and no request or response data")
	}
}

// testServer spins a TLS fake apiserver and returns a Client whose kubeconfig trusts it
// (token auth). handler sees every request after the auth assert.
func testServer(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("missing bearer token, got %q", got)
		}
		handler(w, r)
	}))
	t.Cleanup(ts.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	kubeconfig := fmt.Sprintf(`
apiVersion: v1
kind: Config
current-context: test
clusters:
- name: test
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: test
  context: {cluster: test, user: test}
users:
- name: test
  user: {token: test-token}
`, ts.URL, base64.StdEncoding.EncodeToString(caPEM))
	c, err := New(kubeconfig)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestKubeconfigErrors(t *testing.T) {
	for name, cfg := range map[string]string{
		"empty":           "",
		"no context":      "current-context: x\nclusters: []\ncontexts: []\nusers: []",
		"no cluster auth": "current-context: c\ncontexts:\n- name: c\n  context: {cluster: k, user: u}\nclusters:\n- name: k\n  cluster: {server: https://x}\nusers:\n- name: u\n  user: {}",
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestApplyAndNotFound(t *testing.T) {
	var gotPath, gotCT, gotQuery string
	var gotBody map[string]any
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch:
			gotPath, gotCT, gotQuery = r.URL.Path, r.Header.Get("Content-Type"), r.URL.RawQuery
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","message":"not here"}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","message":"already gone"}`))
		}
	})
	ctx := context.Background()

	if err := c.EnsureNamespace(ctx, "pc-p1", map[string]string{"a": "b"}, nil); err != nil {
		t.Fatalf("EnsureNamespace: %v", err)
	}
	if gotPath != "/api/v1/namespaces/pc-p1" {
		t.Errorf("path = %s", gotPath)
	}
	if gotCT != "application/apply-patch+yaml" {
		t.Errorf("content-type = %s", gotCT)
	}
	if !strings.Contains(gotQuery, "fieldManager=proxcloud") || !strings.Contains(gotQuery, "force=true") {
		t.Errorf("query = %s", gotQuery)
	}
	if gotBody["kind"] != "Namespace" {
		t.Errorf("body kind = %v", gotBody["kind"])
	}
	// No annotations: the body carries no annotations key, so this field manager owns none.
	if meta, _ := gotBody["metadata"].(map[string]any); meta == nil || meta["annotations"] != nil {
		t.Errorf("metadata without annotations = %v", gotBody["metadata"])
	}
	if err := c.EnsureNamespace(ctx, "pc-p1", nil, map[string]string{"k": "v"}); err != nil {
		t.Fatalf("EnsureNamespace: %v", err)
	}
	if meta, _ := gotBody["metadata"].(map[string]any); fmt.Sprint(meta["annotations"]) != "map[k:v]" {
		t.Errorf("annotations = %v", gotBody["metadata"])
	}

	// GET on an absent object → (nil, nil); DELETE absent → nil (idempotent).
	app, err := c.GetApplication(ctx, "argocd", "nope")
	if err != nil || app != nil {
		t.Errorf("GetApplication absent = %v, %v; want nil, nil", app, err)
	}
	if err := c.DeleteApplication(ctx, "argocd", "nope"); err != nil {
		t.Errorf("DeleteApplication absent: %v", err)
	}
}

func TestApplyApplicationRequiresIdentity(t *testing.T) {
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {})
	if err := c.ApplyApplication(context.Background(), map[string]any{"metadata": map[string]any{}}); err == nil {
		t.Fatal("want error for missing name/namespace")
	}
}

func TestGetSecretDataAndList(t *testing.T) {
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/secrets/"):
			_, _ = fmt.Fprintf(w, `{"data":{"admin.conf":"%s"}}`, base64.StdEncoding.EncodeToString([]byte("kubecfg")))
		case strings.HasSuffix(r.URL.Path, "/applications"):
			if r.URL.Query().Get("labelSelector") != "proxcloud.io/project=p1" {
				t.Errorf("labelSelector = %s", r.URL.Query().Get("labelSelector"))
			}
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"pc-c-1"}},{"metadata":{"name":"pc-c-2"}}]}`))
		}
	})
	ctx := context.Background()

	data, err := c.GetSecretData(ctx, "pc-p1", "x-admin-kubeconfig")
	if err != nil {
		t.Fatalf("GetSecretData: %v", err)
	}
	if string(data["admin.conf"]) != "kubecfg" {
		t.Errorf("secret data = %q", data["admin.conf"])
	}

	apps, err := c.ListApplications(ctx, "argocd", "proxcloud.io/project=p1")
	if err != nil {
		t.Fatalf("ListApplications: %v", err)
	}
	if len(apps) != 2 {
		t.Errorf("apps = %d", len(apps))
	}
}

// On the platform's cluster a collection larger than what is read of one answer is read page by page, and a page that is too
// large in smaller ones. Nothing of it is left out, and the filter goes with every page.
func TestListLargerThanOneAnswer(t *testing.T) {
	for name, size := range map[string]int{"many": 13 << 10, "large": 130 << 10, "of the largest size": 1536 << 10} {
		t.Run(name, func(t *testing.T) {
			n := 12 << 20 / size
			pad := strings.Repeat("x", size)
			c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				from, _ := strconv.Atoi(q.Get("continue"))
				limit, err := strconv.Atoi(q.Get("limit"))
				if err != nil || limit < 1 || q.Get("labelSelector") != "a=b" { // to the API server a limit of 0 is none
					t.Errorf("query %q", r.URL.RawQuery)
				}
				to, next := min(from+limit, n), ""
				if to < n {
					next = strconv.Itoa(to)
				}
				var items []string
				for i := from; i < to; i++ {
					items = append(items, fmt.Sprintf(`{"metadata":{"name":"p%d","annotations":{"pad":%q}}}`, i, pad))
				}
				_, _ = fmt.Fprintf(w, `{"metadata":{"continue":%q},"items":[%s]}`, next, strings.Join(items, ","))
			})
			c.maxList = maxPlatformList
			got, err := c.ListPodsAllNamespaces(t.Context(), "a=b")
			if err != nil || len(got) != n {
				t.Fatalf("%d of %d pods: %v", len(got), n, err)
			}
			for i, p := range got {
				if want := fmt.Sprintf("p%d", i); p["metadata"].(map[string]any)["name"] != want {
					t.Fatalf("pod %d is %v, want %s", i, p["metadata"].(map[string]any)["name"], want)
				}
			}
		})
	}
	// One object that is too large says so, and is no broken JSON.
	c := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"items":[{"pad":%q}]}`, strings.Repeat("x", maxAnswer))
	})
	if _, err := c.ListPodsAllNamespaces(t.Context(), ""); !errors.Is(err, errTooLarge) {
		t.Errorf("an answer that never fits: %v", err)
	}
}

// Whoever administers a cluster decides how long its lists are. The read of one without an end stops at what the client may
// hold, says so, and asks for no further page: at one answer for a customer's cluster, whatever is listed.
func TestListWithoutAnEnd(t *testing.T) {
	lists := map[string]func(*Client) ([]map[string]any, error){
		"storage classes": func(c *Client) ([]map[string]any, error) {
			return c.ListCRsAllNamespaces(t.Context(), "storage.k8s.io", "v1", "storageclasses", "")
		},
		"services":        func(c *Client) ([]map[string]any, error) { return c.ListServicesAllNamespaces(t.Context()) },
		"endpoint slices": func(c *Client) ([]map[string]any, error) { return c.ListEndpointSlices(t.Context()) },
		"nodes":           func(c *Client) ([]map[string]any, error) { return c.ListNodes(t.Context()) },
		"volumes":         func(c *Client) ([]map[string]any, error) { return c.ListPersistentVolumes(t.Context()) },
	}
	for _, c := range []struct {
		name       string
		most       int // the client's maxList
		size, asks int // of an object, requests
	}{
		{"large objects", 0, 1300 << 10, 1},
		{"pages that fit", 0, 6 << 10, 3},
		{"the platform's cluster", maxPlatformList, 1300 << 10, 3 + 26}, // 500, 100 and 20 are too many, then 4 at a time
	} {
		object := `{"mountOptions":["` + strings.Repeat("x", c.size) + `"]}`
		for list, read := range lists {
			t.Run(c.name+"/"+list, func(t *testing.T) {
				t.Parallel()
				asked := 0
				cl := testServer(t, func(w http.ResponseWriter, r *http.Request) {
					asked++
					limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
					_, err := fmt.Fprintf(w, `{"metadata":{"continue":"more"},"items":[%s`, object)
					for i := 1; i < limit && err == nil; i++ {
						_, err = io.WriteString(w, ","+object)
					}
					_, _ = io.WriteString(w, "]}")
				})
				cl.maxList = c.most
				if got, err := read(cl); !errors.Is(err, errTooLarge) || got != nil || asked != c.asks {
					t.Errorf("%d objects after %d requests: %v", len(got), asked, err)
				}
			})
		}
	}
}

func TestCustomResourceHelpers(t *testing.T) {
	type call struct{ method, path, ct string }
	var calls []call
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, call{r.Method, r.URL.Path, r.Header.Get("Content-Type")})
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","message":"nope"}`))
			return
		}
		_, _ = w.Write([]byte(`{"metadata":{"name":"sbx-1"}}`))
	})
	ctx := context.Background()
	const g, v, pl = "agents.x-k8s.io", "v1beta1", "sandboxes"
	base := "/apis/agents.x-k8s.io/v1beta1/namespaces/sb-p1/sandboxes"

	if err := c.ApplyCR(ctx, g, v, pl, map[string]any{"metadata": map[string]any{"name": "sbx-1"}}); err == nil {
		t.Error("ApplyCR without namespace: want error")
	}
	if err := c.ApplyCR(ctx, g, v, pl, map[string]any{"metadata": map[string]any{"name": "sbx-1", "namespace": "sb-p1"}}); err != nil {
		t.Fatalf("ApplyCR: %v", err)
	}
	if got, err := c.GetCR(ctx, g, v, pl, "sb-p1", "sbx-1"); err != nil || got != nil {
		t.Errorf("GetCR absent = %v, %v; want nil, nil", got, err)
	}
	if _, err := c.MergePatchCR(ctx, g, v, pl, "sb-p1", "sbx-1", map[string]any{"spec": map[string]any{"shutdownTime": "x"}}); err != nil {
		t.Fatalf("MergePatchCR: %v", err)
	}
	if err := c.DeleteCR(ctx, g, v, pl, "sb-p1", "sbx-1"); err != nil {
		t.Fatalf("DeleteCR: %v", err)
	}
	if err := c.ApplyResourceQuota(ctx, map[string]any{"metadata": map[string]any{"name": "q", "namespace": "sb-p1"}}); err != nil {
		t.Fatalf("ApplyResourceQuota: %v", err)
	}
	want := []call{
		{http.MethodPatch, base + "/sbx-1", "application/apply-patch+yaml"},
		{http.MethodGet, base + "/sbx-1", ""},
		{http.MethodPatch, base + "/sbx-1", "application/merge-patch+json"},
		{http.MethodDelete, base + "/sbx-1", ""},
		{http.MethodPatch, "/api/v1/namespaces/sb-p1/resourcequotas/q", "application/apply-patch+yaml"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %+v", calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call %d = %+v, want %+v", i, calls[i], want[i])
		}
	}
}

func TestApplyClusterScoped(t *testing.T) {
	var paths []string
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.Header.Get("Content-Type") != "application/apply-patch+yaml" ||
			r.URL.Query().Get("fieldManager") != fieldManager || r.URL.Query().Get("force") != "true" {
			t.Errorf("request = %s %s ?%s", r.Method, r.Header.Get("Content-Type"), r.URL.RawQuery)
		}
		paths = append(paths, r.URL.Path)
		_, _ = w.Write([]byte(`{}`))
	})
	ctx := context.Background()
	crb := map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding",
		"metadata": map[string]any{"name": "argocd-manager"}}
	if err := c.ApplyClusterScoped(ctx, "rbac.authorization.k8s.io", "v1", "clusterrolebindings", crb); err != nil {
		t.Fatalf("ApplyClusterScoped: %v", err)
	}
	if err := c.ApplyClusterScoped(ctx, "", "v1", "persistentvolumes", map[string]any{"metadata": map[string]any{"name": "pv-1"}}); err != nil {
		t.Fatalf("ApplyClusterScoped core: %v", err)
	}
	for _, bad := range []map[string]any{
		{"metadata": map[string]any{}},
		{"metadata": map[string]any{"name": "x", "namespace": "kube-system"}},
	} {
		if err := c.ApplyClusterScoped(ctx, "rbac.authorization.k8s.io", "v1", "clusterroles", bad); err == nil {
			t.Errorf("ApplyClusterScoped(%v): want error", bad)
		}
	}
	want := []string{"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/argocd-manager", "/api/v1/persistentvolumes/pv-1"}
	if !slices.Equal(paths, want) {
		t.Errorf("paths = %v, want %v", paths, want)
	}
}

func TestCreateServiceAccountToken(t *testing.T) {
	var body map[string]any
	reply := `{"status":{"token":"sa-token","expirationTimestamp":"2027-11-15T10:00:00Z"}}`
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/namespaces/kube-system/serviceaccounts/argocd-manager/token" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(reply))
	})
	ctx := context.Background()
	tok, exp, err := c.CreateServiceAccountToken(ctx, "kube-system", "argocd-manager", 365*24*time.Hour)
	if err != nil {
		t.Fatalf("CreateServiceAccountToken: %v", err)
	}
	if tok != "sa-token" || !exp.Equal(time.Date(2027, 11, 15, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("token, expiry = %q, %v", tok, exp)
	}
	spec, _ := body["spec"].(map[string]any)
	if body["kind"] != "TokenRequest" || body["apiVersion"] != "authentication.k8s.io/v1" || spec["expirationSeconds"] != float64(31536000) {
		t.Errorf("body = %v", body)
	}
	for _, r := range []string{
		`{"status":{"expirationTimestamp":"2027-11-15T10:00:00Z"}}`, // no token
		`{"status":{"token":"t","expirationTimestamp":"soon"}}`,     // bad expiry
		`{"status":{"token":"t"}}`,                                  // no expiry
	} {
		reply = r
		if _, _, err := c.CreateServiceAccountToken(ctx, "kube-system", "argocd-manager", time.Hour); err == nil {
			t.Errorf("reply %s: want error", r)
		}
	}
}

func TestPinsCA(t *testing.T) {
	ts := httptest.NewTLSServer(nil)
	defer ts.Close()
	ca := "certificate-authority-data: " + base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))
	for cluster, want := range map[string]bool{
		"server: https://api:6443, " + ca:                                 true,
		"server: http://api:6443, " + ca:                                  false,
		"server: https://api:6443, insecure-skip-tls-verify: true, " + ca: false,
		"server: https://api:6443, insecure-skip-tls-verify: true":        false,
		"server: https://api:6443":                                        false, // the system's roots
	} {
		c, err := New("{current-context: t, clusters: [{name: t, cluster: {" + cluster + "}}], contexts: [{name: t, context: {cluster: t, user: t}}], users: [{name: t, user: {token: x}}]}")
		if err != nil || c.PinsCA() != want {
			t.Errorf("%.60s: want %v, %v", cluster, want, err)
		}
	}
}

func TestReviewToken(t *testing.T) {
	code, reply := http.StatusCreated, `{"spec":{"token":"the-jwt"},"status":{"authenticated":true,"audiences":["vault"],"user":{"username":"system:serviceaccount:shop:eso","uid":"u1"}}}`
	var body map[string]any
	calls := 0
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(reply))
	})
	got, err := c.ReviewToken(t.Context(), "the-jwt", "vault")
	if err != nil || !got.Authenticated || got.Username != "system:serviceaccount:shop:eso" || got.UID != "u1" || !slices.Equal(got.Audiences, []string{"vault"}) {
		t.Fatalf("review = %+v, %v", got, err)
	}
	spec, _ := body["spec"].(map[string]any)
	audiences, _ := spec["audiences"].([]any)
	if body["kind"] != "TokenReview" || body["apiVersion"] != "authentication.k8s.io/v1" || spec["token"] != "the-jwt" || len(audiences) != 1 || audiences[0] != "vault" {
		t.Errorf("body = %v", body)
	}
	for _, r := range []string{`{}`, `{"status":{"error":"the-jwt"}}`, `{"status":{"authenticated":"true"}}`,
		`{"status":{"error":"the-jwt","authenticated":true,"audiences":["vault"],"user":{"username":"system:serviceaccount:shop:eso","uid":"u1"}}}`,
		`{"status":{"error":{},"authenticated":true,"audiences":["vault"]}}`} {
		reply = r
		if got, err := c.ReviewToken(t.Context(), "the-jwt", "vault"); err != nil || got.Authenticated || len(got.Audiences) != 0 {
			t.Errorf("reply %s: %+v, %v", r, got, err)
		}
	}
	code, reply = http.StatusForbidden, `{"message":"bad token the-jwt"}`
	if got, err := c.ReviewToken(t.Context(), "the-jwt", "vault"); !Forbidden(err) || strings.Contains(err.Error(), "the-jwt") || got.Authenticated {
		t.Errorf("refused review: %+v, %v", got, err)
	}
	calls = 0
	for _, in := range [][2]string{{"", "vault"}, {"the-jwt", ""}} {
		if _, err := c.ReviewToken(t.Context(), in[0], in[1]); err == nil {
			t.Errorf("token or audience missing in %q: want an error", in)
		}
	}
	if calls != 0 {
		t.Errorf("%d requests without a token or an audience", calls)
	}
}

func TestCanI(t *testing.T) {
	reply := `{"status":{"allowed":true}}`
	var attrs map[string]any
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Kind string
			Spec struct {
				ResourceAttributes map[string]any `json:"resourceAttributes"`
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Kind != "SelfSubjectAccessReview" {
			t.Errorf("kind = %q", body.Kind)
		}
		attrs = body.Spec.ResourceAttributes
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(reply))
	})
	ctx := context.Background()
	ok, err := c.CanI(ctx, AccessCheck{Verb: "*", Group: "*", Resource: "*"})
	if err != nil || !ok {
		t.Fatalf("CanI cluster-admin = %v, %v", ok, err)
	}
	if fmt.Sprint(attrs) != "map[group:* resource:* verb:*]" {
		t.Errorf("attrs = %v", attrs)
	}
	reply = `{"status":{"allowed":false}}`
	ok, err = c.CanI(ctx, AccessCheck{Namespace: "proxcloud-system", Verb: "get", Resource: "secrets", Name: "t"})
	if err != nil || ok {
		t.Fatalf("CanI denied = %v, %v", ok, err)
	}
	if fmt.Sprint(attrs) != "map[name:t namespace:proxcloud-system resource:secrets verb:get]" {
		t.Errorf("attrs = %v", attrs)
	}
	// A 2xx answer without a verdict is a denial, not an error and never an allow.
	for _, r := range []string{`{}`, `{"status":{}}`, ``} {
		reply = r
		if ok, err := c.CanI(ctx, AccessCheck{Verb: "*", Group: "*", Resource: "*"}); err != nil || ok {
			t.Errorf("reply %q: CanI = %v, %v; want false, nil", r, ok, err)
		}
	}
}

func TestBuildKubeconfig(t *testing.T) {
	hits := 0
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if got := r.Header.Get("Authorization"); got != "Bearer sa-token" {
			t.Errorf("Authorization = %q", got)
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	t.Cleanup(ts.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})

	kc, err := BuildKubeconfig("pc-platform-seed", ts.URL, caPEM, "sa-token")
	if err != nil {
		t.Fatalf("BuildKubeconfig: %v", err)
	}
	if strings.Contains(kc, "client-") || !strings.Contains(kc, "current-context: pc-platform-seed") {
		t.Errorf("kubeconfig:\n%s", kc)
	}
	c, err := New(kc)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ListNodes(context.Background()); err != nil || hits != 1 {
		t.Fatalf("ListNodes = %v, hits %d", err, hits)
	}

	// Another CA: the handshake fails before any request, so the token never leaves.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"}, NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	other, _ := BuildKubeconfig("x", ts.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), "sa-token")
	oc, err := New(other)
	if err != nil {
		t.Fatalf("New other: %v", err)
	}
	if _, err := oc.ListNodes(context.Background()); !errors.Is(err, ErrUnreachable) || hits != 1 {
		t.Errorf("wrong CA: err = %v, hits %d", err, hits)
	}

	// Only the certificate blocks are written: text around them, even a broken key, stays out.
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	wrapped, err := BuildKubeconfig("x", ts.URL, []byte("subject=CN=seed\n"+string(caPEM)+string(keyPEM[:40])), "t")
	if err != nil {
		t.Fatalf("CA with text around it: %v", err)
	}
	if !strings.Contains(wrapped, base64.StdEncoding.EncodeToString(caPEM)+"\n") {
		t.Errorf("CA with text around it: want only the certificate, got\n%s", wrapped)
	}

	for name, args := range map[string][]string{
		"CA with a key block": {"x", ts.URL, string(caPEM) + string(keyPEM), "t"},
		"bad certificate":     {"x", ts.URL, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")})), "t"},
		"http server":         {"x", "http://10.0.0.1:6443", string(caPEM), "t"},
		"no host":             {"x", "https://", string(caPEM), "t"},
		"no CA":               {"x", ts.URL, "", "t"},
		"garbage CA":          {"x", ts.URL, "not pem", "t"},
		"no token":            {"x", ts.URL, string(caPEM), ""},
		"no name":             {"", ts.URL, string(caPEM), "t"},
	} {
		if _, err := BuildKubeconfig(args[0], args[1], []byte(args[2]), args[3]); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestNamespacePlacement(t *testing.T) {
	toleration := map[string]any{"key": "proxcloud.io/node-group", "operator": "Equal", "value": "dbaas", "effect": "NoSchedule"}
	for name, tc := range map[string]struct {
		p    NamespacePlacement
		want map[string]string
	}{
		"empty":                {NamespacePlacement{}, nil},
		"blank maps are empty": {NamespacePlacement{NodeSelector: map[string]string{}, Tolerations: []map[string]any{}}, nil},
		"selector sorted": {NamespacePlacement{NodeSelector: map[string]string{"z": "1", "a.io/g": "kamaji"}},
			map[string]string{"scheduler.alpha.kubernetes.io/node-selector": "a.io/g=kamaji,z=1"}},
		"both": {NamespacePlacement{
			NodeSelector: map[string]string{"node-restriction.kubernetes.io/proxcloud-node-group": "dbaas"},
			Tolerations:  []map[string]any{toleration},
		}, map[string]string{
			"scheduler.alpha.kubernetes.io/node-selector":      "node-restriction.kubernetes.io/proxcloud-node-group=dbaas",
			"scheduler.alpha.kubernetes.io/defaultTolerations": `[{"effect":"NoSchedule","key":"proxcloud.io/node-group","operator":"Equal","value":"dbaas"}]`,
		}},
	} {
		if got := tc.p.Annotations(); fmt.Sprint(got) != fmt.Sprint(tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("%s: Annotations() = %v, want %v", name, got, tc.want)
		}
	}
	for sel, ok := range map[string]bool{
		"node-restriction.kubernetes.io/proxcloud-node-group=dbaas": true,
		"role=":                        true,
		"a=b,c":                        false, // a value with a comma would add a second pair
		"a=b=c":                        false,
		"a b=c":                        false,
		"/x=y":                         false,
		"Up.io/x=y":                    false,
		"x=" + strings.Repeat("v", 64): false,
	} {
		k, v, _ := strings.Cut(sel, "=")
		err := NamespacePlacement{NodeSelector: map[string]string{k: v}}.Validate()
		if (err == nil) != ok {
			t.Errorf("Validate(%q) = %v, want ok=%v", sel, err, ok)
		}
	}
	// Nothing checks the annotation when the namespace is applied; a toleration the plugin cannot parse, or one pod
	// validation refuses, would refuse every pod created in the namespace. The config is decoded JSON: numbers are
	// float64.
	for name, tc := range map[string]struct {
		t  map[string]any
		ok bool
	}{
		"equal":                      {toleration, true},
		"no operator means equal":    {map[string]any{"key": "k", "value": "v"}, true},
		"exists, all keys":           {map[string]any{"operator": "Exists"}, true},
		"seconds with NoExecute":     {map[string]any{"key": "k", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": float64(30)}, true},
		"lowercase operator":         {map[string]any{"key": "k", "operator": "equal", "value": "v"}, false},
		"exists with a value":        {map[string]any{"key": "k", "operator": "Exists", "value": "v"}, false},
		"empty key without exists":   {map[string]any{"value": "v"}, false},
		"key not a label key":        {map[string]any{"key": "a b", "operator": "Exists"}, false},
		"value not a label value":    {map[string]any{"key": "k", "value": "a b"}, false},
		"value a number":             {map[string]any{"key": "k", "value": float64(1)}, false},
		"lowercase effect":           {map[string]any{"key": "k", "operator": "Exists", "effect": "noschedule"}, false},
		"seconds a string":           {map[string]any{"key": "k", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": "30"}, false},
		"seconds a fraction":         {map[string]any{"key": "k", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 1.5}, false},
		"seconds without NoExecute":  {map[string]any{"key": "k", "operator": "Exists", "effect": "NoSchedule", "tolerationSeconds": float64(30)}, false},
		"misspelt field (no effect)": {map[string]any{"key": "k", "operator": "Exists", "efect": "NoSchedule"}, false},
	} {
		err := NamespacePlacement{Tolerations: []map[string]any{tc.t}}.Validate()
		if (err == nil) != tc.ok {
			t.Errorf("Validate(%s) = %v, want ok=%v", name, err, tc.ok)
		}
	}
}

// No redirect is followed: net/http would resend the bearer token to the same host on another port or over plain http.
func TestClientFollowsNoRedirect(t *testing.T) {
	hits := 0
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/elsewhere" {
			t.Errorf("redirect followed with Authorization %q", r.Header.Get("Authorization"))
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(ts.Close)
	kc, err := BuildKubeconfig("x", ts.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), "sa-token")
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(kc)
	if err != nil {
		t.Fatal(err)
	}
	var ae *APIError
	if err := c.Readyz(context.Background()); !errors.As(err, &ae) || ae.Status != http.StatusFound || hits != 1 {
		t.Fatalf("Readyz = %v, hits %d", err, hits)
	}
	if _, err := c.ListNodes(context.Background()); !errors.As(err, &ae) || ae.Status != http.StatusFound || hits != 2 {
		t.Fatalf("ListNodes = %v, hits %d", err, hits)
	}
}

// The load balancer controller's two writes: a merge patch on the Service (its finalizer) and on its status subresource.
func TestPatchService(t *testing.T) {
	var got []string
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Content-Type")+" "+string(body))
		_, _ = w.Write([]byte(`{}`))
	})
	ctx := context.Background()
	if err := c.PatchService(ctx, "web", "a b", map[string]any{"metadata": map[string]any{"finalizers": []string{"x"}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.PatchServiceStatus(ctx, "web", "a", map[string]any{"status": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`PATCH /api/v1/namespaces/web/services/a b application/merge-patch+json {"metadata":{"finalizers":["x"]}}`,
		`PATCH /api/v1/namespaces/web/services/a/status application/merge-patch+json {"status":{}}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s", strings.Join(got, "\n"))
	}
}

// EndSync is `argocd app terminate-op`: one JSON patch that tests which sync it ends. A sync that is over by then (422)
// is no error; a refusal is.
func TestEndSync(t *testing.T) {
	var got string
	status := http.StatusOK
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + r.Header.Get("Content-Type") + " " + string(body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	})
	for code, fails := range map[int]bool{http.StatusOK: false, http.StatusUnprocessableEntity: false, http.StatusForbidden: true} {
		status = code
		if err := c.EndSync(context.Background(), "argocd", "db-1", "2026-12-22T10:00:00Z"); (err != nil) != fails {
			t.Errorf("%d: %v", code, err)
		}
	}
	want := `PATCH /apis/argoproj.io/v1alpha1/namespaces/argocd/applications/db-1 application/json-patch+json ` +
		`[{"op":"test","path":"/status/operationState/startedAt","value":"2026-12-22T10:00:00Z"},` +
		`{"op":"test","path":"/status/operationState/phase","value":"Running"},` +
		`{"op":"replace","path":"/status/operationState/phase","value":"Terminating"}]`
	if got != want {
		t.Fatalf("request:\n%s", got)
	}
}

// The two writes a function needs beyond apply: the scale subresource alone (never the Deployment), and a merge patch
// of a core object, which needs neither get nor delete on it. A missing object is NotFound for both. The dry run of that
// patch says so to the API server, which would store it otherwise.
func TestSetScaleAndMergePatchCore(t *testing.T) {
	var got []string
	missing := false
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Content-Type")+" "+string(body))
		if missing {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	ctx := context.Background()
	if err := c.SetScale(ctx, "apps", "v1", "deployments", "fn-p1", "fn-0123456789abcdef", 3); err != nil {
		t.Fatal(err)
	}
	if err := c.MergePatchCore(ctx, "secrets", "fn-p1", "fn-0123456789abcdef", map[string]any{"data": nil}); err != nil {
		t.Fatal(err)
	}
	if err := c.DryRunMergePatchCore(ctx, "persistentvolumeclaims", "pc-db-p1", "pc-d-1-1", map[string]any{"spec": nil}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`PATCH /apis/apps/v1/namespaces/fn-p1/deployments/fn-0123456789abcdef/scale application/merge-patch+json {"spec":{"replicas":3}}`,
		`PATCH /api/v1/namespaces/fn-p1/secrets/fn-0123456789abcdef application/merge-patch+json {"data":null}`,
		`PATCH /api/v1/namespaces/pc-db-p1/persistentvolumeclaims/pc-d-1-1?dryRun=All application/merge-patch+json {"spec":null}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s", strings.Join(got, "\n"))
	}
	missing = true
	if err := c.SetScale(ctx, "apps", "v1", "deployments", "fn-p1", "gone", 0); !NotFound(err) {
		t.Fatalf("scale of a missing Deployment: %v", err)
	}
	if err := c.MergePatchCore(ctx, "secrets", "fn-p1", "gone", map[string]any{"data": nil}); !NotFound(err) {
		t.Fatalf("patch of a missing Secret: %v", err)
	}
}

func TestDeleteApplicationUID(t *testing.T) {
	var got string
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(body)
		w.WriteHeader(http.StatusConflict)
	})
	if err := c.DeleteApplicationUID(t.Context(), "argo", "db", ""); err == nil || got != "" {
		t.Fatalf("missing UID: %v %s", err, got)
	}
	if err := c.DeleteApplicationUID(t.Context(), "argo", "db", "old"); !Conflict(err) ||
		!strings.HasPrefix(got, "DELETE /apis/argoproj.io/v1alpha1/namespaces/argo/applications/db ") || !strings.Contains(got, `"preconditions":{"uid":"old"}`) {
		t.Fatalf("replacement: %v %s", err, got)
	}
}

func TestDeleteHeldApplication(t *testing.T) {
	var got string
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		w.WriteHeader(http.StatusNotFound)
	})
	if err := c.DeleteHeldApplication(t.Context(), "argo", "db", "uid", "rev"); !NotFound(err) || !strings.Contains(got, `"gracePeriodSeconds":0`) || !strings.Contains(got, `"preconditions":{"resourceVersion":"rev","uid":"uid"}`) {
		t.Fatalf("delete: %s %v", got, err)
	}
}

// An object is deleted only at the revision it was read at: a changed one is a Conflict, one that is gone already is no error.
func TestDeleteCoreRevision(t *testing.T) {
	var got string
	answer := http.StatusOK
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(body)
		w.WriteHeader(answer)
		_, _ = w.Write([]byte("{}"))
	})
	for status, want := range map[int]string{http.StatusOK: "gone", http.StatusNotFound: "gone", http.StatusConflict: "changed", http.StatusForbidden: "failed"} {
		answer = status
		err := c.DeleteCoreRevision(t.Context(), "secrets", "ns", "a", "7")
		says := "failed"
		if err == nil {
			says = "gone"
		} else if Conflict(err) {
			says = "changed"
		}
		if says != want || !strings.HasPrefix(got, "DELETE /api/v1/namespaces/ns/secrets/a ") || !strings.Contains(got, `"preconditions":{"resourceVersion":"7"}`) {
			t.Errorf("%d: %s, want %s: %s", status, says, want, got)
		}
	}
	if err := c.DeleteCoreRevision(t.Context(), "secrets", "ns", "a", ""); err == nil {
		t.Error("deleted without a revision, so whatever is there now")
	}
}

// SetContainerImage is `kubectl set image`: one strategic merge patch of the Deployment that names the container and
// its image and nothing else, so the API server keeps every other container and field. A missing one is NotFound.
func TestSetContainerImage(t *testing.T) {
	var got []string
	status := http.StatusOK
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Content-Type")+" "+string(body))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	})
	if err := c.SetContainerImage(context.Background(), "capmox-system", "capmox-controller-manager", "manager", "example.org/capmox:v1@sha256:abc"); err != nil {
		t.Fatal(err)
	}
	want := `PATCH /apis/apps/v1/namespaces/capmox-system/deployments/capmox-controller-manager application/strategic-merge-patch+json ` +
		`{"spec":{"template":{"spec":{"containers":[{"image":"example.org/capmox:v1@sha256:abc","name":"manager"}]}}}}`
	if len(got) != 1 || got[0] != want {
		t.Fatalf("requests:\n%s", strings.Join(got, "\n"))
	}
	if err := c.SetMemoryLimit(context.Background(), "capmox-system", "capmox-controller-manager", "manager", "512Mi"); err != nil {
		t.Fatal(err)
	}
	if want := `{"spec":{"template":{"spec":{"containers":[{"name":"manager","resources":{"limits":{"memory":"512Mi"}}}]}}}}`; len(got) != 2 || !strings.HasSuffix(got[1], "strategic-merge-patch+json "+want) {
		t.Fatalf("requests:\n%s", strings.Join(got, "\n"))
	}
	status = http.StatusNotFound
	if err := c.SetContainerImage(context.Background(), "capmox-system", "gone", "manager", "example.org/capmox:v1"); !NotFound(err) {
		t.Fatalf("a missing Deployment: %v", err)
	}
}

// GetSecret is one GET of one name, and answers what the API server does for a Secret: its type, its data decoded,
// "not found" as no Secret and no error, and a forbidden read as an error with its status.
func TestGetSecret(t *testing.T) {
	var calls []string
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/namespaces/web/secrets/shop-tls":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"shop-tls","namespace":"web"},"type":"kubernetes.io/tls",`+
				`"data":{"tls.crt":"`+base64.StdEncoding.EncodeToString([]byte("CERT"))+`","tls.key":"`+base64.StdEncoding.EncodeToString([]byte("KEY"))+`"}}`)
		case "/api/v1/namespaces/web/secrets/denied":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"secrets \"denied\" is forbidden","reason":"Forbidden","code":403}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		}
	})
	ctx := context.Background()
	typ, data, found, err := c.GetSecret(ctx, "web", "shop-tls")
	if err != nil || !found || typ != "kubernetes.io/tls" || string(data["tls.crt"]) != "CERT" || string(data["tls.key"]) != "KEY" {
		t.Fatalf("a Secret: %q %v %v %v", typ, data, found, err)
	}
	if _, _, found, err := c.GetSecret(ctx, "web", "gone"); err != nil || found {
		t.Fatalf("a Secret that is gone: %v %v", found, err)
	}
	var ae *APIError
	if _, _, found, err := c.GetSecret(ctx, "web", "denied"); found || !errors.As(err, &ae) || ae.Status != http.StatusForbidden {
		t.Fatalf("a forbidden Secret: %v %v", found, err)
	}
	want := []string{"GET /api/v1/namespaces/web/secrets/shop-tls", "GET /api/v1/namespaces/web/secrets/gone", "GET /api/v1/namespaces/web/secrets/denied"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls %v, want %v", calls, want)
	}
}

// A get reads an object as absent on a 404 alone: a 2xx without an object (an empty body, a 204, null) is an error.
func TestGetAbsentOnA404Alone(t *testing.T) {
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/cilium.io/v2/ciliumclusterwidenetworkpolicies/there":
			_, _ = io.WriteString(w, `{"kind":"CiliumClusterwideNetworkPolicy","metadata":{"name":"there"}}`)
		case "/apis/cilium.io/v2/ciliumclusterwidenetworkpolicies/empty":
		case "/apis/cilium.io/v2/ciliumclusterwidenetworkpolicies/nocontent":
			w.WriteHeader(http.StatusNoContent)
		case "/apis/cilium.io/v2/ciliumclusterwidenetworkpolicies/null":
			_, _ = io.WriteString(w, `null`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"kind":"Status","code":404}`)
		}
	})
	ctx := context.Background()
	if obj, err := c.GetClusterScoped(ctx, "cilium.io", "v2", "ciliumclusterwidenetworkpolicies", "there"); err != nil || obj["kind"] != "CiliumClusterwideNetworkPolicy" {
		t.Fatalf("an object: %v %v", obj, err)
	}
	if obj, err := c.GetClusterScoped(ctx, "cilium.io", "v2", "ciliumclusterwidenetworkpolicies", "gone"); err != nil || obj != nil {
		t.Fatalf("a 404: %v %v", obj, err)
	}
	for _, name := range []string{"empty", "nocontent", "null"} {
		if obj, err := c.GetClusterScoped(ctx, "cilium.io", "v2", "ciliumclusterwidenetworkpolicies", name); err == nil || obj != nil {
			t.Errorf("%s: %v %v, want an error", name, obj, err)
		}
	}
}

func TestGetCoreNode(t *testing.T) {
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/nodes/db-1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"kind":"Node","metadata":{"name":"db-1"}}`)
	})
	if node, err := c.GetCore(t.Context(), "nodes", "", "db-1"); err != nil || node["kind"] != "Node" {
		t.Fatalf("GetCore node = %v, %v", node, err)
	}
}

// The pods of one node are asked for by the field the API server filters by: a site can have more pods than one answer
// of this client holds.
func TestListPodsOnNode(t *testing.T) {
	asked, answer := "", `{"items":[{"metadata":{"name":"a"}}]}`
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path + "?" + r.URL.Query().Get("fieldSelector")
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(ts.Close)
	kc, err := BuildKubeconfig("x", ts.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), "token")
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(kc)
	if err != nil {
		t.Fatal(err)
	}
	if pods, err := c.ListPodsOnNode(context.Background(), "n1"); err != nil || len(pods) != 1 || asked != "/api/v1/pods?spec.nodeName=n1" {
		t.Fatalf("%v, %v, asked %s", pods, err, asked)
	}
	// A 2xx that holds no list is not an empty node.
	for body, ok := range map[string]bool{`{"items":[]}`: true, `{"items":null}`: true, ``: false, `null`: false, `{}`: false, `{"items":{}}`: false} {
		answer = body
		if pods, err := c.ListPodsOnNode(context.Background(), "n1"); (err == nil) != ok || len(pods) != 0 {
			t.Errorf("%q: %v, %v", body, pods, err)
		}
	}
}

// The kubelet's summary has a volume of a pod that is no claim, and one it could not measure: neither is a reading.
func TestNodeClaims(t *testing.T) {
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/nodes/db-1/proxy/stats/summary" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"node":{"nodeName":"db-1"},"pods":[{"podRef":{"name":"pc-d-1-1"},"volume":[
			{"name":"pgdata","time":"2026-12-25T10:00:00Z","availableBytes":100,"capacityBytes":1000,"usedBytes":900,"inodes":5,"pvcRef":{"name":"pc-d-1-1","namespace":"pc-db-p1"}},
			{"name":"shm","availableBytes":7,"capacityBytes":7,"usedBytes":0},
			{"name":"pgdata","pvcRef":{"name":"pc-d-2-1","namespace":"pc-db-p1"}}]},{"podRef":{"name":"none"}}]}`))
	})
	got, err := c.NodeClaims(t.Context(), "db-1")
	if err != nil || len(got) != 1 || got[0] != (ClaimUse{Namespace: "pc-db-p1", Claim: "pc-d-1-1", Used: 900, Free: 100, At: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)}) {
		t.Errorf("%+v, %v", got, err)
	}
	if got, err := c.NodeClaims(t.Context(), "db-2"); err == nil || got != nil {
		t.Errorf("a refusal: %+v, %v", got, err)
	}
}
