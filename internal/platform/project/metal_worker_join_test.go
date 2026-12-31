package project

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

const joinToken = "abc123"

// joinCluster is a tenant API server with only what a join touches.
type joinCluster struct {
	t        *testing.T
	objects  map[string]map[string]any // by path
	requests []map[string]any
	auto     bool // the cluster approves requests of bootstrap tokens by itself
	noList   bool // the certificate requests cannot be read
	approved []string
}

func (c *joinCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	var body map[string]any
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodDelete {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			c.t.Error(err)
		}
	}
	const csrs = "/apis/certificates.k8s.io/v1/certificatesigningrequests"
	switch {
	case r.URL.Path == csrs && c.noList:
		w.WriteHeader(http.StatusInternalServerError)
	case r.URL.Path == csrs:
		answer(map[string]any{"items": c.requests})
	case strings.HasPrefix(r.URL.Path, csrs+"/") && r.Method == http.MethodPut:
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, csrs+"/"), "/approval")
		for _, csr := range c.requests {
			if nodeStr(csr, "metadata", "name") == name {
				if nodeStr(body, "metadata", "uid") != nodeStr(csr, "metadata", "uid") || nodeStr(body, "metadata", "resourceVersion") == "" {
					c.t.Error("approved without the identity that was checked")
				}
				csr["status"] = body["status"]
				c.approved = append(c.approved, nodeStr(csr, "metadata", "uid"))
			}
		}
		answer(body)
	case r.URL.Path == "/apis/authorization.k8s.io/v1/subjectaccessreviews":
		if nodeStr(body, "spec", "user") != "system:bootstrap:"+joinToken || nodeStr(body, "spec", "resourceAttributes", "subresource") != "nodeclient" {
			c.t.Error("asked for somebody else", body)
		}
		answer(map[string]any{"status": map[string]any{"allowed": c.auto}})
	case r.Method == http.MethodPatch:
		c.objects[r.URL.Path] = body
		answer(body)
	case r.Method == http.MethodPost:
		data := map[string]any{}
		texts, _ := body["stringData"].(map[string]any)
		for k, v := range texts {
			data[k] = base64.StdEncoding.EncodeToString([]byte(v.(string)))
		}
		body["data"] = data
		c.objects[r.URL.Path+"/"+nodeStr(body, "metadata", "name")] = body
		answer(body)
	case strings.HasPrefix(r.URL.Path, csrs+"/") && r.Method == http.MethodDelete:
		c.requests = slices.DeleteFunc(c.requests, func(csr map[string]any) bool {
			return nodeStr(csr, "metadata", "name") == strings.TrimPrefix(r.URL.Path, csrs+"/")
		})
		answer(map[string]any{})
	case c.objects[r.URL.Path] == nil:
		w.WriteHeader(http.StatusNotFound)
		answer(map[string]any{"kind": "Status", "message": "not found"})
	case r.Method == http.MethodDelete:
		delete(c.objects, r.URL.Path)
		answer(map[string]any{})
	default:
		answer(c.objects[r.URL.Path])
	}
}

func (c *joinCluster) client() (*kamajik8s.Client, *httptest.Server) {
	srv := httptest.NewTLSServer(c)
	c.t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	kc, err := kamajik8s.BuildKubeconfig("c", srv.URL, ca, "t")
	if err != nil {
		c.t.Fatal(err)
	}
	tenant, err := kamajik8s.New(kc)
	if err != nil {
		c.t.Fatal(err)
	}
	return tenant, srv
}

// joinLedger keeps the hold as metal.Store does; the store has its own test against PostgreSQL.
type joinLedger struct{ hold metal.WorkerIntent }

func (l *joinLedger) ClaimWorkerRequest(_ context.Context, _ metal.WorkerIntent, uid string) error {
	if l.hold.RequestUID != "" && l.hold.RequestUID != uid {
		return metal.ErrConflict
	}
	l.hold.RequestUID = uid
	return nil
}
func (l *joinLedger) SetWorkerAccess(_ context.Context, _ metal.WorkerIntent, until time.Time) error {
	l.hold.AccessUntil = &until
	return nil
}
func (l *joinLedger) ActivateWorker(_ context.Context, _ metal.WorkerIntent, uid string) error {
	l.hold.State, l.hold.NodeUID = metal.WorkerActive, uid
	return nil
}
func (l *joinLedger) WorkerTokenRevoked(context.Context, metal.WorkerIntent) error {
	now := time.Now()
	l.hold.TokenRevokedAt = &now
	return nil
}
func (l *joinLedger) ExpireWorkerJoin(_ context.Context, _ metal.WorkerIntent, access bool, reason string) error {
	if access || l.hold.RequestUID != "" {
		l.hold.State = metal.WorkerLeaving
	} else {
		l.hold.TokenID = ""
	}
	l.hold.JoinReason = reason
	return nil
}

func (l *joinLedger) WithdrawWorkerJoin(context.Context, metal.WorkerIntent, string) error {
	if l.hold.RequestUID != "" || l.hold.TokenRevokedAt == nil {
		return metal.ErrConflict
	}
	l.hold.TokenID = ""
	return nil
}

func joinKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// joinRequest is the certificate request that a kubelet makes; edit changes the template, the spec or both.
func joinRequest(t *testing.T, uid, node string, edit func(*x509.CertificateRequest, map[string]any)) map[string]any {
	t.Helper()
	req := &x509.CertificateRequest{Subject: pkix.Name{CommonName: "system:node:" + node, Organization: []string{"system:nodes"}}}
	spec := map[string]any{
		"username": "system:bootstrap:" + joinToken, "groups": []any{"system:bootstrappers", metalJoinGroup, "system:authenticated"},
		"signerName": csrSigner, "usages": []any{"digital signature", "client auth"},
	}
	if edit != nil {
		edit(req, spec)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, req, joinKey(t))
	if err != nil {
		t.Fatal(err)
	}
	spec["request"] = base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
	return map[string]any{"metadata": map[string]any{"name": "node-csr-" + uid, "uid": uid, "resourceVersion": "7"}, "spec": spec}
}

func joinNode(name, uid, ip, ready string) map[string]any {
	return map[string]any{"metadata": map[string]any{"name": name, "uid": uid}, "status": map[string]any{
		"addresses":  []any{map[string]any{"type": "InternalIP", "address": ip}},
		"conditions": []any{map[string]any{"type": "Ready", "status": ready}},
	}}
}

type joinCase struct {
	*joinCluster
	*joinLedger
	tenant *kamajik8s.Client
	bound  error
	start  time.Time
}

func newJoin(t *testing.T) *joinCase {
	t.Helper()
	c := &joinCase{joinCluster: &joinCluster{t: t, objects: map[string]map[string]any{}}, start: time.Now()}
	until := c.start.Add(metalJoinTTL)
	c.joinLedger = &joinLedger{metal.WorkerIntent{
		LeaseID: "l", State: metal.WorkerJoining, NodeName: metal.WorkerNodeName("l"), Endpoint: "192.0.2.5",
		Binding: metal.NetworkBinding{NetworkRequest: metal.NetworkRequest{IP: "10.1.2.9"}}, TokenID: joinToken, TokenUntil: &until,
	}}
	c.tenant, _ = c.client()
	if err := grantMetalJoin(t.Context(), c.tenant, c.hold.NodeName, joinToken); err != nil {
		t.Fatal(err)
	}
	if err := c.tenant.CreateCore(t.Context(), "secrets", metalJoinToken(joinToken, "0123456789abcdef", until)); err != nil {
		t.Fatal(err)
	}
	if len(c.objects) != 6 {
		t.Fatal("token and rights:", len(c.objects))
	}
	return c
}

func (c *joinCase) step(after time.Duration) (string, error) {
	return stepMetalJoin(c.t.Context(), c.tenant, c.joinLedger, c.hold, func(context.Context) error { return c.bound }, c.start.Add(after))
}

func (c *joinCase) must(after time.Duration) string {
	c.t.Helper()
	reason, err := c.step(after)
	if err != nil {
		c.t.Fatal(err)
	}
	return reason
}

func (c *joinCase) node(uid, ip, ready string) {
	c.objects["/api/v1/nodes/"+c.hold.NodeName] = joinNode(c.hold.NodeName, uid, ip, ready)
}

func (c *joinCase) tokenGone() {
	c.t.Helper()
	for path := range c.objects {
		if !strings.HasPrefix(path, "/api/v1/nodes/") {
			c.t.Error("left in the cluster:", path)
		}
	}
	if c.hold.TokenRevokedAt == nil {
		c.t.Error("the ledger does not know that the token is gone")
	}
}

func TestMetalJoinBecomesActive(t *testing.T) {
	c := newJoin(t)
	if c.must(0) == "" || len(c.approved) != 0 {
		t.Fatal("no request yet")
	}
	c.requests = []map[string]any{joinRequest(t, "r1", c.hold.NodeName, nil)}
	c.bound = metal.ErrConflict
	if _, err := c.step(time.Minute); !errors.Is(err, metal.ErrConflict) || c.hold.RequestUID != "" || len(c.approved) != 0 {
		t.Fatal("approved for a machine whose binding does not hold", err)
	}
	c.bound = nil
	c.must(time.Minute)
	if !slices.Equal(c.approved, []string{"r1"}) || c.hold.RequestUID != "r1" {
		t.Fatal(c.approved, c.hold.RequestUID)
	}

	// A second request of the same token is never approved, however right it looks.
	c.requests = append(c.requests, joinRequest(t, "r2", c.hold.NodeName, nil))
	end := time.Now().Add(365 * 24 * time.Hour).UTC().Truncate(time.Second)
	key := joinKey(t)
	cert, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: end}, &x509.Certificate{SerialNumber: big.NewInt(1)}, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c.requests[0]["status"].(map[string]any)["certificate"] = base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}))

	for name, node := range map[string][3]string{"another address": {"n1", "10.1.2.10", "True"}, "not ready": {"n1", "10.1.2.9", "False"}} {
		c.node(node[0], node[1], node[2])
		if reason := c.must(2 * time.Minute); c.hold.State != metal.WorkerJoining || reason == "" {
			t.Fatal(name, c.hold.State, reason)
		}
	}
	if c.hold.AccessUntil == nil || !c.hold.AccessUntil.Equal(end) {
		t.Fatal("end of the certificate:", c.hold.AccessUntil)
	}
	c.node("n1", "10.1.2.9", "True")
	c.must(3 * time.Minute)
	if c.hold.State != metal.WorkerActive || c.hold.NodeUID != "n1" || !slices.Equal(c.approved, []string{"r1"}) {
		t.Fatalf("%+v %v", c.hold, c.approved)
	}
	c.tokenGone()
}

func TestMetalJoinRefusesOtherRequests(t *testing.T) {
	const node = "metal-0"
	hold := metal.WorkerIntent{NodeName: node, TokenID: joinToken}
	if err := checkMetalCSR(joinRequest(t, "r", node, nil), hold); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*x509.CertificateRequest, map[string]any){
		"another node": func(r *x509.CertificateRequest, _ map[string]any) { r.Subject.CommonName = "system:node:vm-1" },
		"another organization": func(r *x509.CertificateRequest, _ map[string]any) {
			r.Subject.Organization = []string{"system:masters"}
		},
		"one more organization": func(r *x509.CertificateRequest, _ map[string]any) {
			r.Subject.Organization = []string{"system:nodes", "system:masters"}
		},
		"one more name": func(r *x509.CertificateRequest, _ map[string]any) { r.Subject.Country = []string{"XX"} },
		"a DNS name":    func(r *x509.CertificateRequest, _ map[string]any) { r.DNSNames = []string{"api"} },
		"another token": func(_ *x509.CertificateRequest, s map[string]any) { s["username"] = "system:bootstrap:zzz999" },
		"another group": func(_ *x509.CertificateRequest, s map[string]any) { s["groups"] = []any{"system:bootstrappers"} },
		"another signer": func(_ *x509.CertificateRequest, s map[string]any) {
			s["signerName"] = "kubernetes.io/kube-apiserver-client"
		},
		"a server's usage": func(_ *x509.CertificateRequest, s map[string]any) { s["usages"] = []any{"client auth", "server auth"} },
		"no client usage":  func(_ *x509.CertificateRequest, s map[string]any) { s["usages"] = []any{"digital signature"} },
	} {
		t.Run(name, func(t *testing.T) {
			c := newJoin(t)
			csr := joinRequest(t, "r", c.hold.NodeName, edit)
			c.requests = []map[string]any{csr}
			c.must(time.Minute)
			if len(c.approved) != 0 || c.hold.RequestUID != "" {
				t.Fatal("approved")
			}
			c.hold.TokenID = joinToken
			if err := checkMetalCSR(csr, c.hold); err == nil {
				t.Fatal("the request passes the check")
			}
		})
	}
	t.Run("two at once", func(t *testing.T) {
		c := newJoin(t)
		c.requests = []map[string]any{joinRequest(t, "r1", c.hold.NodeName, nil), joinRequest(t, "r2", c.hold.NodeName, nil)}
		if reason := c.must(time.Minute); len(c.approved) != 0 || !strings.Contains(reason, "More than one") {
			t.Fatal(reason, c.approved)
		}
	})
}

// After 30 minutes the token goes in every case. Only a join that provably gave no access may start again.
func TestMetalJoinEnds(t *testing.T) {
	const late = metalJoinTTL + time.Second
	approve := func(csr map[string]any) {
		csr["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Approved", "status": "True"}}}
	}
	for name, tc := range map[string]struct {
		after time.Duration
		edit  func(*joinCase)
		want  metal.WorkerState
	}{
		"the script never ran": {late, func(*joinCase) {}, metal.WorkerJoining},
		"a refused request":    {late, func(c *joinCase) { c.requests = []map[string]any{joinRequest(c.t, "r", "vm-1", nil)} }, metal.WorkerJoining},
		"a late request":       {late, func(c *joinCase) { c.requests = []map[string]any{joinRequest(c.t, "r", c.hold.NodeName, nil)} }, metal.WorkerJoining},
		"approved by somebody else": {late, func(c *joinCase) {
			c.requests = []map[string]any{joinRequest(c.t, "r", c.hold.NodeName, nil)}
			approve(c.requests[0])
		}, metal.WorkerLeaving},
		"a node without our approval": {late, func(c *joinCase) { c.node("n", "10.1.2.9", "True") }, metal.WorkerLeaving},
		"too late to know":            {metalJoinTTL + metalJoinProof + time.Second, func(*joinCase) {}, metal.WorkerLeaving},
		"approved, the node has time": {late, func(c *joinCase) { c.hold.RequestUID = "r" }, metal.WorkerJoining},
		"approved, the node is late":  {metalJoinTTL + metalJoinReady + time.Second, func(c *joinCase) { c.hold.RequestUID = "r"; c.node("n", "10.1.2.10", "True") }, metal.WorkerLeaving},
	} {
		t.Run(name, func(t *testing.T) {
			c := newJoin(t)
			tc.edit(c)
			c.must(tc.after)
			if c.hold.State != tc.want || len(c.approved) != 0 {
				t.Fatal(c.hold.State, c.hold.JoinReason, c.approved)
			}
			c.tokenGone()
		})
	}

	for name, want := range map[string]metal.WorkerState{"no access": metal.WorkerJoining, "access": metal.WorkerLeaving} {
		t.Run("the first look after the end fails, "+name, func(t *testing.T) {
			c := newJoin(t)
			c.requests = []map[string]any{joinRequest(t, "r", c.hold.NodeName, nil)}
			if want == metal.WorkerLeaving {
				approve(c.requests[0])
			}
			c.noList = true
			if _, err := c.step(late); err == nil {
				t.Fatal("no error")
			}
			c.tokenGone()
			if c.hold.State != metal.WorkerJoining || c.hold.TokenID == "" || c.hold.JoinOpen() == nil {
				t.Fatalf("the join was given up without a result: %+v", c.hold)
			}
			c.noList = false
			c.must(late + metalJoinEvery)
			if c.hold.State != want || (c.hold.JoinOpen() == nil) != (want == metal.WorkerJoining) {
				t.Fatal(c.hold.State, c.hold.JoinOpen())
			}
		})
	}
	t.Run("detached meanwhile", func(t *testing.T) {
		c := newJoin(t)
		c.hold.State = metal.WorkerLeaving
		c.requests = []map[string]any{joinRequest(t, "r", c.hold.NodeName, nil)}
		c.must(time.Minute)
		if len(c.approved) != 0 {
			t.Fatal("approved")
		}
		c.tokenGone()
	})
	t.Run("the portal stopped before the approval", func(t *testing.T) {
		c := newJoin(t)
		c.requests = []map[string]any{joinRequest(t, "r1", c.hold.NodeName, nil), joinRequest(t, "r2", c.hold.NodeName, nil)}
		c.hold.RequestUID = "r2"
		c.must(time.Minute)
		if !slices.Equal(c.approved, []string{"r2"}) {
			t.Fatal(c.approved)
		}
	})
	t.Run("a Secret of somebody else", func(t *testing.T) {
		c := newJoin(t)
		c.objects["/api/v1/namespaces/kube-system/secrets/bootstrap-token-"+joinToken]["data"] = map[string]any{}
		c.must(late)
		if c.objects["/api/v1/namespaces/kube-system/secrets/bootstrap-token-"+joinToken] == nil {
			t.Fatal("deleted")
		}
	})
}

func TestMetalJoinRights(t *testing.T) {
	c := newJoin(t)
	secret := c.objects["/api/v1/namespaces/kube-system/secrets/bootstrap-token-"+joinToken]
	if nodeStr(secret, "type") != "bootstrap.kubernetes.io/token" || nodeStr(secret, "stringData", "auth-extra-groups") != metalJoinGroup ||
		nodeStr(secret, "stringData", "expiration") != c.hold.TokenUntil.Format(time.RFC3339) {
		t.Fatal(secret)
	}
	raw, _ := json.Marshal(c.objects)
	if strings.Contains(string(raw), "autoapprove") || strings.Contains(string(raw), "selfnodeclient") {
		t.Fatal("bound to the automatic approval")
	}
	c.auto = true
	if err := grantMetalJoin(t.Context(), c.tenant, c.hold.NodeName, joinToken); !errors.Is(err, metal.ErrConflict) {
		t.Fatal("a cluster that approves by itself gets a token:", err)
	}
}

func TestMetalJoinScript(t *testing.T) {
	c := newJoin(t)
	tenant, srv := c.client()
	pins, err := tenant.CAKeyHashes()
	if want := fmt.Sprintf("sha256:%x", sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)); err != nil || !slices.Equal(pins, []string{want}) {
		t.Fatal(pins, err)
	}
	script, err := renderMetalJoin(c.hold, "02:AB:00:00:00:01", "1.35.10", joinToken, "0123456789abcdef", pins, *c.hold.TokenUntil)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("bash", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v %s", err, out)
	}
	for _, want := range []string{"DATA_MAC='02:ab:00:00:00:01'", "NODE_IP='10.1.2.9'", "API='192.0.2.5:6443'", "KUBERNETES='1.35.10'"} {
		if !strings.Contains(script, want+"\n") {
			t.Error("missing", want)
		}
	}
	if strings.Contains(script, "@") && strings.Contains(strings.ReplaceAll(script, `"$@"`, ""), "@") {
		t.Error("a placeholder is left")
	}
	_, config, _ := strings.Cut(script, "cat > \"$config\" <<'EOF'\n")
	config, _, _ = strings.Cut(config, "\nEOF\n")
	var join struct {
		Discovery struct {
			BootstrapToken struct {
				Token, APIServerEndpoint string
				CACertHashes             []string `json:"caCertHashes"`
			}
		}
		NodeRegistration struct {
			Name             string
			KubeletExtraArgs []struct{ Name, Value string }
			Taints           []struct{ Key, Value, Effect string }
		}
	}
	if err := json.Unmarshal([]byte(config), &join); err != nil {
		t.Fatal(err, config)
	}
	args := map[string]string{}
	for _, a := range join.NodeRegistration.KubeletExtraArgs {
		args[a.Name] = a.Value
	}
	if b := join.Discovery.BootstrapToken; b.Token != joinToken+".0123456789abcdef" || b.APIServerEndpoint != "192.0.2.5:6443" || !slices.Equal(b.CACertHashes, pins) {
		t.Error(b)
	}
	if n := join.NodeRegistration; n.Name != c.hold.NodeName || len(n.Taints) != 1 || n.Taints[0] != (struct{ Key, Value, Effect string }{"proxcloud.io/metal", "true", "NoSchedule"}) ||
		len(args) != 2 || args["node-ip"] != "10.1.2.9" || args["node-labels"] != "proxcloud.io/metal=true,"+metalLBExclude+"=true" {
		t.Error(n)
	}
	for name, mac := range map[string]string{"no card": "", "free text": "02:ab:00:00:00:01'; reboot"} {
		if _, err := renderMetalJoin(c.hold, mac, "1.35.10", joinToken, "0123456789abcdef", pins, *c.hold.TokenUntil); err == nil {
			t.Error(name, "rendered")
		}
	}
}
