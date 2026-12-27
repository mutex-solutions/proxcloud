//go:build integration

package project

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// TLS from a Service's Secret, from the controller's request to both appliances: the gateway's handler itself
// (lbgw.Handler, the requests as the controller sends them), the portal's side behind it, a real PostgreSQL and the
// pair's wire fake (which models the Proxmox API and what a guest answers, not HAProxy: TestLBApplianceTLS has the
// real one, with this mapping's golden among its configs). The controller's own side, which Secrets it reads and
// when it sends one, is cmd/lb-controller's TestTLSFromASecret.
//
// Shown: a hash the portal holds no certificate for is asked for and the Service waits without an address; the
// certificate that arrives is checked as an upload and stored sealed, bound to the cluster and its row, and one that
// was not asked for is not stored; the state holds hashes only; the appliances get the file named by the chain's
// fingerprint before the config, the standby first; a rotated Secret is a new file and one push, and the row of
// before goes once nothing names it; a Secret that is gone, or one the check refuses, leaves the Service exactly as
// it was served and says InvalidCertificate, and a refused one is not asked for again; a Service never served gets
// no address with such a Secret; no project route and no other cluster reaches a cluster's certificate; without the
// portal's key no certificate is taken; the release removes the rows; and no log line, audit event, stored state,
// balancer row or answer holds anything of a key, which is on the wire to Proxmox in the certificate file writes
// alone.
func testLBClusterTLSFromSecret(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("lb"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)

	var logs bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return logs.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	before := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(before)

	// Every request that reaches Proxmox, as it was sent.
	type call struct{ vm, file, body string }
	var wire []call
	var wireMu sync.Mutex
	ext := lbClusterExternalID("c1")
	id := ext[len("lb-"):]
	f := newPairWire(t, pve.LBTag(id))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		parts := strings.Split(r.URL.Path, "/")
		c := call{file: r.Form.Get("file"), body: r.URL.RawQuery + "\n" + r.Form.Encode() + "\n" + strings.Join(r.Form["command"], " ") + "\n" + r.Form.Get("content")}
		if i := slices.Index(parts, "qemu"); i >= 0 && i+1 < len(parts) {
			c.vm = parts[i+1]
		}
		wireMu.Lock()
		wire = append(wire, c)
		wireMu.Unlock()
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range []pgdoc.M{
		{"_id": "svc", "type": "CLOUD", "config": pgdoc.M{"provider": "proxmox", "network": pgdoc.M{"publicNetworks": []any{
			pgdoc.M{"id": "vmbr1", "cidr": "203.0.113.0/24", "gateway": "203.0.113.1", "ranges": []any{"203.0.113.10-203.0.113.20"}}}}}},
		{"_id": "k8s", "type": "CLOUD", "config": pgdoc.M{"provider": "kamaji", "cluster": pgdoc.M{"loadBalancer": pgdoc.M{"publicNetworkId": "vmbr1", "flavorId": "lb-small"}}}},
	} {
		if _, err := db.C("externalService").InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	flavors := pveflavor.New(db)
	if err := flavors.Save(ctx, &pveflavor.Flavor{Slug: "lb-small", Name: "lb-small", VCPUs: 1, RAMMb: 1024, DiskGb: 10, Active: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("project").InsertOne(ctx, pgdoc.M{"_id": "p1", "name": "p1", "status": StatusEnabled, "services": []any{}, "quota": pgdoc.M{"floatingIps": 4}}); err != nil {
		t.Fatal(err)
	}
	keys, err := textcrypt.NewBlobKeys("default-v1", map[string]string{"default-v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	store := lbgw.NewStore(db)
	h := &Handler{svc: NewService(NewRepo(db), nil, nil, nil, nil), cloud: cloud.NewRepo(db), sdnLock: lock.New(db), publicIPs: NewPublicIPRepo(db),
		esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")), pveFlavors: flavors, lbGW: store,
		audit:  audit.NewService(audit.NewRepo(db), logger),
		pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }}
	certStore := db.C("lb_certificates")
	h.SetLBCertificates(certStore, keys)
	_, secret, err := store.MintCredential(ctx, lbgw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", KubernetesServiceID: "k8s", NetworkID: "net-1", Vnet: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	vnet := externalservice.PVEPublicNetwork{ID: "v1", CIDR: "10.0.0.0/24", Gateway: "10.0.0.1", Ranges: []string{"10.0.0.2-10.0.0.254"}}
	reserved, err := h.publicIPs.Reserve(ctx, "svc", "p1", kamajiReservation("c1"), vnet, kamajiWorkerAddrs+kamajiLBAddrs)
	if err != nil {
		t.Fatal(err)
	}
	nodes := []lbgw.Node{{Name: "w1", Address: reserved[0]}, {Name: "w2", Address: reserved[1]}}
	row := &cloud.CloudResource{ExternalID: ext, ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeLoadBalancer}
	if err := setLBRow(row, &loadBalancer{ID: id, Name: "k8s-" + id, Status: lbStatusBuild, NetworkID: "v1", NetworkRef: "net-1",
		PublicNetworkID: "vmbr1", HA: true, FlavorID: "lb-small", ServerID: "301", PrivateIP: "10.0.0.31", PrivatePrefix: 24,
		Appliances: []lbAppliance{{ServerID: "301", PrivateIP: "10.0.0.31"}, {ServerID: "302", PrivateIP: "10.0.0.32"}},
		Cluster:    &lbCluster{ID: "c1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.cloud.Insert(ctx, row); err != nil {
		t.Fatal(err)
	}

	// The gateway, with what it audits; every answer it gave is kept.
	var gwAudit []audit.AuditEvent
	gateway := func() *lbgw.Handler {
		return &lbgw.Handler{Reg: store, Portal: h, Audit: func(ev audit.AuditEvent) { gwAudit = append(gwAudit, ev) }, Log: logger}
	}
	gw := gateway()
	var answers []string
	put := func(req lbgw.Request) *lbgw.Answer {
		t.Helper()
		req.Nodes = nodes
		raw, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPut, lbgw.StatePath, bytes.NewReader(raw))
		r.Header.Set("Authorization", "PVEAPIToken="+lbgw.TokenID("c1")+"="+secret)
		r.Header.Set(lbgw.ProtocolHeader, "2")
		w := httptest.NewRecorder()
		gw.ServeHTTP(w, r)
		answers = append(answers, w.Body.String())
		if w.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", w.Code, w.Body)
		}
		var ans lbgw.Answer
		if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
			t.Fatal(err)
		}
		return &ans
	}
	read := func() *loadBalancer {
		t.Helper()
		cr, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", ext)
		if err != nil || cr == nil {
			t.Fatalf("row: %v", err)
		}
		lb, err := lbOfRow(cr)
		if err != nil {
			t.Fatal(err)
		}
		return lb
	}
	converge := func(what string, done func(*loadBalancer) bool) *loadBalancer {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			if ran, err := lbClusterTry(ctx, h, "c1"); !ran || err != nil {
				continue // another pass is at work, or this one failed: the row may still be the one of before
			}
			if lb := read(); done(lb) {
				return lb
			}
		}
		lb := read()
		t.Fatalf("%s: %+v %+v %s\n%s", what, lb.Cluster, lb.Listeners, lb.StatusMessage, strings.Join(f.log, "\n"))
		return nil
	}
	certRows := func(owner string) []lbCertificate {
		t.Helper()
		var rows []lbCertificate
		if err := certStore.Find(ctx, pgdoc.M{"projectId": owner}, &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	stored := func() *lbgw.State {
		t.Helper()
		st, err := store.State(ctx, "c1")
		if err != nil || st == nil {
			t.Fatalf("state: %v", err)
		}
		return st
	}
	certWrites := func(from int) (out []string) {
		wireMu.Lock()
		defer wireMu.Unlock()
		for _, c := range wire[from:] {
			if strings.HasPrefix(c.file, "/etc/haproxy/certs/") {
				out = append(out, c.vm+" "+c.file)
			}
		}
		return out
	}
	mark := func() int {
		wireMu.Lock()
		defer wireMu.Unlock()
		return len(wire)
	}
	status := func(ans *lbgw.Answer, uid string) lbgw.ServiceStatus {
		t.Helper()
		i := slices.IndexFunc(ans.Services, func(s lbgw.ServiceStatus) bool { return s.UID == uid })
		if i < 0 {
			t.Fatalf("no answer for %s: %+v", uid, ans.Services)
		}
		return ans.Services[i]
	}
	event := func(st lbgw.ServiceStatus, reason string) string {
		for _, ev := range st.Events {
			if ev.Reason == reason {
				return ev.Message
			}
		}
		return ""
	}

	until := time.Now().Add(72 * time.Hour)
	first := lbcerttest.New(t, lbcerttest.RSA(t, 2048), until, "shop.example.org")
	second := lbcerttest.New(t, lbcerttest.RSA(t, 2048), until, "shop.example.org")
	unasked := lbcerttest.New(t, lbcerttest.RSA(t, 2048), until, "other.example.org")
	keyLines := []string{strings.Split(first.Key, "\n")[2], strings.Split(second.Key, "\n")[2], strings.Split(unasked.Key, "\n")[2]}
	holdsKey := func(s string) bool {
		return strings.Contains(s, "PRIVATE KEY") || slices.ContainsFunc(keyLines, func(k string) bool { return strings.Contains(s, k) })
	}
	data := func(c lbcerttest.Cert) lbgw.CertificateData {
		return lbgw.CertificateData{Certificate: c.Chain, PrivateKey: c.Key}
	}
	hash := func(d lbgw.CertificateData) string {
		return lbgw.SecretHash([]byte(d.Certificate), []byte(d.PrivateKey))
	}
	hashA, hashB := hash(data(first)), hash(data(second))
	shop := func(refs ...lbgw.CertRef) lbgw.Service {
		return lbgw.Service{UID: "shop", Namespace: "web", Name: "shop", ExternalTrafficPolicy: "Cluster", Certificates: refs,
			Ports:       []lbgw.Port{{Protocol: "TCP", Port: 443, NodePort: 30443}, {Protocol: "TCP", Port: 80, NodePort: 30080}},
			Annotations: map[string]string{"proxcloud.io/lb-tls-secret": "shop-tls", "proxcloud.io/lb-tls-ports": "443"}}
	}
	plain := lbgw.Service{UID: "plain", Namespace: "web", Name: "plain", ExternalTrafficPolicy: "Cluster", Ports: []lbgw.Port{{Protocol: "TCP", Port: 80, NodePort: 30081}}}
	named := func(h string) lbgw.CertRef { return lbgw.CertRef{Secret: "shop-tls", SHA256: h} }

	// 1. A hash the portal holds nothing for: asked for, the Service waits out of the state and without an address.
	ans := put(lbgw.Request{Services: []lbgw.Service{shop(named(hashA)), plain}})
	if !slices.Equal(ans.NeedCertificates, []string{hashA}) || status(ans, "shop").State != lbgw.StateBuilding || status(ans, "shop").Address != "" ||
		len(stored().Services) != 1 || stored().Services[0].UID != "plain" || len(certRows(lbClusterCertOwner("c1"))) != 0 {
		t.Fatalf("the first request: %+v, state %+v", ans, stored().Services)
	}
	// 2. The Secret arrives, with one nobody asked for beside it: the first is stored sealed, the other not at all.
	ans = put(lbgw.Request{Services: []lbgw.Service{shop(named(hashA)), plain}, CertificateData: []lbgw.CertificateData{data(first), data(unasked)}})
	rows := certRows(lbClusterCertOwner("c1"))
	if len(ans.NeedCertificates) != 0 || len(rows) != 1 || rows[0].ID != lbClusterCertID("c1", hashA) || rows[0].SecretHash != hashA || rows[0].Name != "web/shop-tls" ||
		rows[0].KeyID != "default-v1" || rows[0].Refused != "" || rows[0].Subject == "" || len(rows[0].File) != 64 {
		t.Fatalf("after the Secret arrived: need %v, rows %+v", ans.NeedCertificates, rows)
	}
	if n, _ := certStore.Count(ctx, pgdoc.M{}); n != 1 {
		t.Fatalf("%d certificate rows: one that was not asked for was stored", n)
	}
	if st := stored(); len(st.Services) != 2 || !slices.Equal(st.Services[0].Certificates, []lbgw.CertRef{named(hashA)}) || !slices.Equal(st.CertHashes, []string{hashA}) {
		t.Fatalf("the state: %+v", st)
	}
	if file, err := h.lbCertOpen(&rows[0]); err != nil || file.Name != rows[0].File || !strings.Contains(file.PEM, keyLines[0]) {
		t.Fatalf("the row does not open: %v", err)
	}
	// Sealed to this cluster and this row: a blob moved to another cluster's row, or to a project, does not open.
	for _, owner := range []string{lbClusterCertOwner("c2"), "p1"} {
		moved := rows[0]
		moved.ProjectID = owner
		if _, err := h.lbCertOpen(&moved); err == nil {
			t.Errorf("the blob opened as %s's", owner)
		}
	}
	// 3. Both appliances get the file, then the config that names it; the standby first.
	lb := converge("the TLS Service ready", func(lb *loadBalancer) bool {
		return len(lb.Cluster.Services) == 2 && !slices.ContainsFunc(lb.Cluster.Services, func(s lbClusterSvc) bool { return s.State != lbgw.StateReady })
	})
	fileA := rows[0].File
	tlsListener := func(lb *loadBalancer) pve.LBListener {
		t.Helper()
		i := slices.IndexFunc(lb.Listeners, func(l pve.LBListener) bool { return l.Port == 443 })
		if i < 0 {
			t.Fatalf("no listener on 443: %+v", lb.Listeners)
		}
		return lb.Listeners[i]
	}
	if l := tlsListener(lb); l.Protocol != "https" || !slices.Equal(l.CertFiles, []string{fileA}) || !slices.Equal(l.Certificates, []string{rows[0].ID}) {
		t.Fatalf("the listener: %+v", l)
	}
	// What the consoles show next to the cluster: the certificate under the id its listener names, with the Secret it
	// came from and what it says in public. Nothing of the key, the sealed blob or the Secret's hash.
	view, err := h.lbClusterView(ctx, "c1")
	if err != nil || view == nil || len(view.Certificates) != 1 {
		t.Fatalf("view: %+v, %v", view, err)
	}
	if c := view.Certificates[0]; c.ID != rows[0].ID || c.Secret != rows[0].Name || c.Secret == "" || !c.NotAfter.Equal(rows[0].NotAfter) || c.NotAfter.IsZero() ||
		c.Fingerprint != rows[0].Fingerprint || c.Subject != rows[0].Subject {
		t.Fatalf("the view's certificate %+v, the row %+v", c, rows[0].LBCertificate)
	}
	if b, _ := json.Marshal(view); strings.Contains(string(b), hashA) || strings.Contains(string(b), rows[0].Sealed) || strings.Contains(string(b), "PRIVATE KEY") ||
		strings.Contains(string(b), "sealed") || strings.Contains(string(b), "secretHash") {
		t.Fatalf("the view carries more than a certificate's public part: %s", b)
	}
	holder := "301"
	if lb.Appliances[1].HoldsVIP {
		holder = "302"
	}
	writes := certWrites(0)
	if len(writes) != 2 || !strings.HasSuffix(writes[0], " /etc/haproxy/certs/"+fileA+".pem.new") || strings.HasPrefix(writes[0], holder+" ") || !strings.HasPrefix(writes[1], holder+" ") {
		t.Fatalf("certificate writes %v, the address is on %s", writes, holder)
	}
	// The config each appliance serves now (a pass for the Service without TLS may have written one before).
	if len(f.files) < 2 {
		t.Fatalf("%d configs written", len(f.files))
	}
	for _, config := range f.files[len(f.files)-2:] {
		if !strings.Contains(config, ":443 ssl crt /etc/haproxy/certs/"+fileA+".pem alpn h2,http/1.1\n") || strings.Contains(config, ":80 ssl") {
			t.Errorf("the config served:\n%s", config)
		}
	}
	for _, config := range f.files { // and no config ever had the port without TLS
		if strings.Contains(config, ":443\n") {
			t.Errorf("a config with port 443 and no TLS:\n%s", config)
		}
	}
	vip := status(put(lbgw.Request{Services: []lbgw.Service{shop(named(hashA)), plain}}), "shop").Address
	if vip == "" {
		t.Fatal("the Service has no address")
	}
	// A quiet turn writes nothing and asks for nothing.
	at := mark()
	if ans = put(lbgw.Request{Services: []lbgw.Service{shop(named(hashA)), plain}}); len(ans.NeedCertificates) != 0 || status(ans, "shop").State != lbgw.StateReady {
		t.Fatalf("a quiet turn: %+v", ans)
	}
	h.lbClusterConverge(ctx, "c1", true)
	if got := certWrites(at); len(got) != 0 {
		t.Fatalf("a quiet pass wrote %v", got)
	}

	// 4. The Secret is rotated: asked for while the Service stays served as it was, then one push of a new file.
	ans = put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain}})
	if st := status(ans, "shop"); !slices.Equal(ans.NeedCertificates, []string{hashB}) || st.State != lbgw.StateReady || st.Address != vip || len(st.Events) != 0 ||
		!slices.Equal(stored().Services[0].Certificates, []lbgw.CertRef{named(hashA)}) {
		t.Fatalf("a rotation, before the new Secret arrived: %+v, state %+v", ans, stored().Services[0].Certificates)
	}
	at = mark()
	put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain}, CertificateData: []lbgw.CertificateData{data(second)}})
	lb = converge("the rotated certificate served", func(lb *loadBalancer) bool {
		l := tlsListener(lb)
		return len(l.CertFiles) == 1 && l.CertFiles[0] != fileA && lb.Status == lbStatusActive && lb.AppliedHash == lbAppliedHash(lb)
	})
	fileB := tlsListener(lb).CertFiles[0]
	if got := certWrites(at); len(got) != 2 || !strings.HasSuffix(got[0], "/"+fileB+".pem.new") || status(put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain}}), "shop").Address != vip {
		t.Fatalf("the rotation's writes: %v", got)
	}
	// The row of before stays while it is young (a pass that began before the new state must not lose it), and
	// goes with the first settled pass after.
	if rows = certRows(lbClusterCertOwner("c1")); len(rows) != 2 {
		t.Fatalf("%d rows after the rotation", len(rows))
	}
	old := time.Now().Add(-time.Hour).UTC()
	for _, r := range rows {
		if _, err := certStore.SetByID(ctx, r.ID, pgdoc.M{"createdAt": old}, nil); err != nil {
			t.Fatal(err)
		}
	}
	h.lbPasses.Delete("c1")
	converge("the row of before pruned", func(*loadBalancer) bool {
		rows = certRows(lbClusterCertOwner("c1"))
		return len(rows) == 1
	})
	if rows[0].SecretHash != hashB {
		t.Fatalf("the row that stayed: %+v", rows[0].SecretHash)
	}

	// 5. The Secret is gone (the controller says so): the Service stays exactly as it is served, and says why.
	at = mark()
	ans = put(lbgw.Request{Services: []lbgw.Service{shop(lbgw.CertRef{Secret: "shop-tls", Problem: lbgw.CertNotFound}), plain}})
	if st := status(ans, "shop"); st.State != lbgw.StateReady || st.Address != vip || !strings.Contains(event(st, lbgw.ReasonInvalidCertificate), "Secret web/shop-tls does not exist") ||
		!slices.Equal(stored().Services[0].Certificates, []lbgw.CertRef{named(hashB)}) || len(ans.NeedCertificates) != 0 {
		t.Fatalf("a Secret that is gone: %+v", ans)
	}
	h.lbClusterConverge(ctx, "c1", true)
	if got := certWrites(at); len(got) != 0 || !slices.Equal(tlsListener(read()).CertFiles, []string{fileB}) {
		t.Fatalf("a Secret that is gone changed the appliances: %v", got)
	}
	// The annotation alone, from a controller that sends no certificates: the same.
	if st := status(put(lbgw.Request{Services: []lbgw.Service{shop(), plain}}), "shop"); st.Address != vip || !strings.Contains(event(st, lbgw.ReasonInvalidCertificate), "upgrade the cluster") {
		t.Fatalf("the annotation without certificates: %+v", st)
	}
	// 6. A Secret whose key does not fit its certificate: asked for once, refused by the check of an upload,
	// remembered without its content, and not asked for again.
	bad := lbgw.CertificateData{Certificate: first.Chain, PrivateKey: second.Key}
	if ans = put(lbgw.Request{Services: []lbgw.Service{shop(named(hash(bad))), plain}}); !slices.Equal(ans.NeedCertificates, []string{hash(bad)}) {
		t.Fatalf("a new hash is not asked for: %+v", ans)
	}
	for i := 0; i < 2; i++ {
		req := lbgw.Request{Services: []lbgw.Service{shop(named(hash(bad))), plain}}
		if i == 0 {
			req.CertificateData = []lbgw.CertificateData{bad}
		}
		ans = put(req)
		if st := status(ans, "shop"); len(ans.NeedCertificates) != 0 || st.Address != vip || !strings.Contains(event(st, lbgw.ReasonInvalidCertificate), "The private key does not belong to the certificate") ||
			!slices.Equal(stored().Services[0].Certificates, []lbgw.CertRef{named(hashB)}) {
			t.Fatalf("a Secret the check refuses (request %d): %+v", i, ans)
		}
	}
	rows = certRows(lbClusterCertOwner("c1"))
	if i := slices.IndexFunc(rows, func(r lbCertificate) bool { return r.SecretHash == hash(bad) }); len(rows) != 2 || i < 0 || rows[i].Sealed != "" || rows[i].File != "" || rows[i].Refused == "" {
		t.Fatalf("the refused certificate's row: %+v", rows)
	}
	// 7. A Service the balancer never served, with a Secret that cannot be used: no address, and not in the state.
	fresh := lbgw.Service{UID: "fresh", Namespace: "web", Name: "fresh", ExternalTrafficPolicy: "Cluster", Ports: []lbgw.Port{{Protocol: "TCP", Port: 443, NodePort: 30444}},
		Annotations: map[string]string{"proxcloud.io/lb-tls-secret": "fresh-tls"}, Certificates: []lbgw.CertRef{{Secret: "fresh-tls", Problem: lbgw.CertWrongType}}}
	ans = put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain, fresh}})
	if st := status(ans, "fresh"); st.State != lbgw.StateRefused || st.Reason != lbgw.ReasonInvalidCertificate || st.Address != "" || !strings.Contains(st.Message, "is not of type kubernetes.io/tls") ||
		slices.ContainsFunc(stored().Services, func(s lbgw.Service) bool { return s.UID == "fresh" }) {
		t.Fatalf("a Service never served with a Secret of another type: %+v", st)
	}
	// An annotation that is there and empty (a template that filled nothing in) marks ports meant for TLS: they are
	// not opened plain. A Service never served gets no address and one Event; one that is served stays as it was,
	// with its certificate, and says so. Both were plain Services with no Event.
	blank := lbgw.Service{UID: "blank", Namespace: "web", Name: "blank", ExternalTrafficPolicy: "Cluster", Ports: []lbgw.Port{{Protocol: "TCP", Port: 443, NodePort: 30445}},
		Annotations: map[string]string{"proxcloud.io/lb-tls-secret": ""}}
	emptied := shop()
	emptied.Annotations["proxcloud.io/lb-tls-secret"] = " "
	ans = put(lbgw.Request{Services: []lbgw.Service{emptied, plain, blank}})
	if st := status(ans, "blank"); st.State != lbgw.StateRefused || st.Reason != lbgw.ReasonInvalidCertificate || st.Address != "" || len(st.Events) != 0 ||
		!strings.Contains(st.Message, "proxcloud.io/lb-tls-secret is empty") || slices.ContainsFunc(stored().Services, func(s lbgw.Service) bool { return s.UID == "blank" }) {
		t.Fatalf("a Service never served with an empty TLS annotation: %+v", st)
	}
	if st := status(ans, "shop"); st.Address != vip || len(st.Events) != 1 || !strings.Contains(event(st, lbgw.ReasonInvalidCertificate), "proxcloud.io/lb-tls-secret is empty") ||
		!slices.Equal(stored().Services[0].Certificates, []lbgw.CertRef{named(hashB)}) || stored().Services[0].Annotations["proxcloud.io/lb-tls-secret"] != "shop-tls" {
		t.Fatalf("a served Service whose TLS annotation was emptied: %+v, stored %+v", st, stored().Services[0])
	}
	// A Service that is served plain and then gets the empty annotation (one v0.11.0 served without reading it, at
	// the upgrade) keeps its address and its plain port, and its Event names no certificate: it never had one.
	templated := plain
	templated.Annotations = map[string]string{"proxcloud.io/lb-tls-secret": ""}
	ans = put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), templated}})
	was := stored().Services[1]
	if st, said := status(ans, plain.UID), event(status(ans, plain.UID), lbgw.ReasonInvalidCertificate); st.Address == "" || st.State == lbgw.StateRefused || len(st.Events) != 1 ||
		!strings.Contains(said, "proxcloud.io/lb-tls-secret is empty") || !strings.Contains(said, "as it did before this change") || strings.Contains(said, "certificate it had") ||
		was.UID != plain.UID || len(was.Annotations) != 0 || len(was.Certificates) != 0 {
		t.Fatalf("a Service served plain that got an empty TLS annotation: %+v, stored %+v", st, was)
	}
	ans = put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain}})
	addresses, _ := h.publicIPs.ForServer(ctx, "svc", LBAddressOwner(id))
	if len(addresses) != 2 {
		t.Fatalf("%d addresses: a refused Service took one", len(addresses))
	}

	// 8. Nobody else reaches the cluster's certificate. A project's listener cannot name it, the project holds no
	// certificate, and another cluster that names the same Secret content is asked for it: it has a row of its own.
	spec := pve.LBSpec{Listeners: []pve.LBListener{{Port: 443, Protocol: "https", Pool: "web", Certificates: []string{lbClusterCertID("c1", hashB)}}}}
	if _, _, why, err := h.lbResolveCerts(ctx, "p1", nil, &spec, true); err != nil || !strings.Contains(why, "not a certificate of this project") || len(certRows("p1")) != 0 {
		t.Fatalf("a project's listener naming the cluster's certificate: %q %v", why, err)
	}
	c2 := &lbgw.Credential{ID: "c2", ProjectID: "p1", ComputeServiceID: "svc", KubernetesServiceID: "k8s", NetworkID: "net-1", Vnet: "v1"}
	if kept, held, need, err := h.lbClusterTLS(ctx, c2, []lbgw.Service{shop(named(hashB))}, nil, nil, nil); err != nil || !slices.Equal(need, []string{hashB}) || len(kept.Services) != 0 || held["shop"].State != lbgw.StateBuilding {
		t.Fatalf("another cluster naming the same Secret content: need %v, kept %v, %+v %v", need, kept, held, err)
	}
	// A certificate past its last day is served, which is its owner's choice, and the Service says so.
	expired := lbCertificate{ID: lbClusterCertID("c2", hashA), ProjectID: lbClusterCertOwner("c2"), SecretHash: hashA,
		LBCertificate: pve.LBCertificate{File: strings.Repeat("e", 64), NotAfter: time.Now().Add(-48 * time.Hour)}}
	if err := certStore.Upsert(ctx, expired.ID, &expired); err != nil {
		t.Fatal(err)
	}
	if kept, held, need, err := h.lbClusterTLS(ctx, c2, []lbgw.Service{shop(named(hashA))}, nil, nil, nil); err != nil || len(need) != 0 || len(kept.Services) != 1 || held["shop"].State != "" ||
		!strings.Contains(event(held["shop"], lbgw.ReasonCertificateExpired), "expired on") {
		t.Fatalf("an expired certificate: kept %v, %+v %v", kept, held, err)
	}
	if _, err := certStore.DeleteOne(ctx, pgdoc.M{"_id": expired.ID}); err != nil {
		t.Fatal(err)
	}
	// 9. A portal without its key takes no certificate, asks for none, and gives such a Service no address.
	noKey := &Handler{svc: h.svc, cloud: h.cloud, sdnLock: h.sdnLock, publicIPs: h.publicIPs, esSvc: h.esSvc, pveFlavors: h.pveFlavors, lbGW: store, pveFor: h.pveFor}
	noKey.SetLBCertificates(certStore, nil)
	kept, held, need, err := noKey.lbClusterTLS(ctx, c2, []lbgw.Service{shop(named(hashA))}, []lbgw.CertificateData{data(first)}, nil, nil)
	if st := held["shop"]; err != nil || len(need) != 0 || len(kept.Services) != 0 || st.State != lbgw.StateRefused || st.Reason != lbgw.ReasonTLSNotAvailable || len(certRows(lbClusterCertOwner("c2"))) != 0 {
		t.Fatalf("a portal without its key: %+v, need %v, %v", st, need, err)
	}

	// The project is suspended while a pass is at work (its build takes minutes): the apply after it starts no appliance
	// and writes nothing.
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	suspend := func(status string) {
		if ok, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": status}, nil); err != nil || !ok {
			t.Fatalf("project to %s: %v", status, err)
		}
	}
	f.set("301", func(g *lbGuest) { g.stopped = true })
	suspend(StatusDisabled)
	f.mu.Lock()
	quiet := len(f.log)
	f.mu.Unlock()
	settled, waits, err := h.lbClusterApply(ctx, es, &Project{ID: "p1", Status: StatusEnabled}, ext, stored())
	f.mu.Lock()
	if !f.guests["301"].stopped || len(f.log) != quiet || settled || waits || err != nil {
		t.Errorf("an apply after the project was suspended: appliance still stopped %v, wrote %v, settled %v, waits %v, %v", f.guests["301"].stopped, f.log[quiet:], settled, waits, err)
	}
	f.mu.Unlock()
	suspend(StatusEnabled)
	f.set("301", func(g *lbGuest) { g.stopped = false })

	// A protocol 2 controller sends only the annotations. Keep a Secret on another
	// Service of the same pair throughout, including during the portal renewal.
	t.Run("PortalCertificate", func(t *testing.T) {
		const key = "proxcloud.io/lb-certificate"
		gw = gateway() // the Secret requests above used most of the gateway's rate limit
		x := &certFixture{t: t, f: f, h: h, proj: &Project{ID: "p1", Status: StatusEnabled}}
		// An old portal saved unknown annotations. A pass before the next
		// controller PUT must not use them or replace the existing Secret.
		old := stored()
		before := lbStateDigest(old)
		old.Services[0].Annotations[key] = "unknown"
		if err := store.PutState(ctx, old); err != nil || lbStateDigest(stored()) != before {
			t.Fatalf("a pre-upgrade annotation changed the state: %v", err)
		}
		portal := shop()
		portal.UID, portal.Name = "gateway", "gateway"
		delete(portal.Annotations, "proxcloud.io/lb-tls-secret")
		request := func(id string) lbgw.ServiceStatus {
			t.Helper()
			portal.Annotations[key] = id
			a := put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain, portal}})
			if len(a.NeedCertificates) != 0 {
				t.Fatal("the portal asked the cluster for its own certificate")
			}
			return status(a, portal.UID)
		}
		foreign, _, err := h.lbCertStore(ctx, "p2", "user", "foreign", first.Chain, first.Key)
		if err != nil {
			t.Fatal(err)
		}
		gone := x.upload("gone", first)
		if _, err := h.lbCertRemove(ctx, "p1", gone.ID); err != nil {
			t.Fatal(err)
		}
		var refused string
		for _, id := range []string{strings.Repeat("0", 32), foreign.ID, gone.ID, lbClusterCertID("c1", hashB)} {
			st := request(id)
			if st.State != lbgw.StateRefused || st.Reason != lbgw.ReasonInvalidCertificate || st.Address != "" || st.Message == "" ||
				(refused != "" && st.Message != refused) || len(stored().Services) != 2 {
				t.Errorf("not a project certificate: %+v, want the same refusal as %q", st, refused)
			}
			refused = st.Message
		}
		order := &acme.Order{CertificateID: strings.Repeat("a", 32), Owner: "p1", Names: []string{"shop.example.org"}, KeyType: acme.KeyRSA}
		pending := &lbCertificate{ID: order.CertificateID, ProjectID: order.Owner, Name: "waiting", Status: lbCertIssuing, ACME: certOrdered(order)}
		if err := certStore.Upsert(ctx, pending.ID, pending); err != nil {
			t.Fatal(err)
		}
		if st := request(pending.ID); st.State != lbgw.StateBuilding || st.Address != "" || !strings.Contains(st.Message, "waiting for the certificate") || len(stored().Services) != 2 {
			t.Errorf("no address or plain port before issue: %+v", st)
		}
		inUse := func(id string) {
			t.Helper()
			if _, err := h.lbCertRemove(ctx, "p1", id); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "cluster c1, Service web/gateway") {
				t.Fatalf("delete while named: %v", err)
			}
		}
		inUse(pending.ID)
		if _, _, err := h.certWatchPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := h.PublishCertificate(ctx, order, first.Chain, first.Key); err != nil {
			t.Fatal(err)
		}
		cert := x.cert(order.CertificateID)
		if st := request(cert.ID); len(st.Events) != 0 {
			t.Errorf("project certificate: %+v", st)
		}
		inUse(cert.ID) // also before the pass finishes
		lb := converge("project certificate and Secret", func(lb *loadBalancer) bool {
			return lbClusterStatus(lb, portal.UID).State == lbgw.StateReady
		})
		addr := lbClusterStatus(lb, portal.UID).Address
		if addr == "" || !strings.Contains(lbRender(lb), "bind "+addr+":443 ssl crt /etc/haproxy/certs/"+cert.File+".pem") ||
			strings.Contains(lbRender(lb), addr+":80 ssl") || !strings.Contains(lbRender(lb), "bind "+vip+":443 ssl crt /etc/haproxy/certs/"+fileB+".pem") {
			t.Fatalf("both sources on the pair:\n%s", lbRender(lb))
		}
		inUse(cert.ID)
		if p := x.place(cert.ID); p.State != lbPlaceCurrent || p.Name != "cluster c1, Service web/gateway" {
			t.Fatalf("mixed pair: %+v", p)
		}
		waiting := x.pending(strings.Repeat("b", 32), lbCertWaiting)
		unreadable := x.upload("unreadable", unasked)
		if _, err := certStore.SetByID(ctx, unreadable.ID, pgdoc.M{"keyId": "retired"}, nil); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{waiting, foreign.ID, "", unreadable.ID} {
			st := request(id)
			if st.State != lbgw.StateReady || st.Address != addr || len(st.Events) == 0 || stored().Services[2].Annotations[key] != cert.ID {
				t.Fatalf("the old certificate did not stay: %+v", st)
			}
		}
		t.Run("NewTLSPorts", func(t *testing.T) {
			// The plain Service waits for its first certificate. The gateway already
			// ends TLS on 443 and now asks for TLS on both ports with a bad id.
			ip := lbClusterStatus(lb, plain.UID).Address
			pending, mixed := plain, portal
			pending.Annotations = map[string]string{key: waiting}
			mixed.Annotations = map[string]string{key: ""}
			a := put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), pending, mixed}})
			if event(status(a, plain.UID), lbgw.ReasonWaitingForCertificate) == "" || event(status(a, portal.UID), lbgw.ReasonInvalidCertificate) == "" {
				t.Fatalf("missing certificate warnings: %+v", a.Services)
			}
			got := converge("first TLS on port 80", func(lb *loadBalancer) bool { return lb.Status == lbStatusActive })
			if lbClusterStatus(got, plain.UID).Address != ip || lbClusterStatus(got, portal.UID).Address != addr {
				t.Error("a Service lost its address")
			}
			for _, app := range got.Appliances {
				f.set(app.ServerID, func(g *lbGuest) {
					if strings.Contains(g.loaded, "bind "+ip+":80") || strings.Contains(g.loaded, "bind "+addr+":80") ||
						!strings.Contains(g.loaded, "bind "+addr+":443 ssl crt /etc/haproxy/certs/"+cert.File+".pem") || !strings.Contains(g.loaded, "bind "+vip+":80\n") {
						t.Errorf("appliance %s must close only the two newly requested TLS ports", app.ServerID)
					}
				})
			}
			request(cert.ID)
			converge("plain ports restored", func(lb *loadBalancer) bool { return strings.Contains(lbRender(lb), "bind "+ip+":80\n") })
			// Switching from the project certificate to a Secret can also mark port 80 for TLS.
			mixed.Annotations = map[string]string{"proxcloud.io/lb-tls-secret": "new"}
			mixed.Certificates = []lbgw.CertRef{{Secret: "new", SHA256: hashA}}
			a = put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain, mixed}})
			if kept := stored().Services[2]; !slices.Equal(a.NeedCertificates, []string{hashA}) || kept.Annotations[key] != cert.ID || len(kept.Ports) != 1 || kept.Ports[0].Port != 443 {
				t.Errorf("waiting for the Secret left a plain port or dropped TLS: %+v", kept)
			}
			request(cert.ID)
		})
		t.Run("UnusableReplacement", func(t *testing.T) {
			ended := x.upload("ended", lbcerttest.New(t, lbcerttest.RSA(t, 2048), time.Now().Add(-time.Hour), "shop.example.org"))
			ended.Issued, ended.CheckedAt = certOrdered(order), ended.CreatedAt
			if err := certStore.Upsert(ctx, ended.ID, ended); err != nil {
				t.Fatal(err)
			}
			// The same expired, portal-issued certificate on a new Service and a
			// running one must not block a different Service's new backend.
			portal.Annotations[key] = ended.ID
			newService := portal
			newService.UID, newService.Name = "new", "new"
			plain.Ports[0].NodePort = 30082
			a := put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain, portal, newService}})
			if st := status(a, newService.UID); st.State != lbgw.StateRefused || st.Reason != lbgw.ReasonInvalidCertificate || st.Address != "" {
				t.Errorf("unusable first certificate: %+v", st)
			}
			if st := status(a, portal.UID); st.Address != addr || event(st, lbgw.ReasonInvalidCertificate) == "" || stored().Services[2].Annotations[key] != cert.ID {
				t.Fatalf("unusable replacement displaced the served certificate: %+v", st)
			}
			lb := converge("unrelated Service updated", func(lb *loadBalancer) bool {
				return lb.Status == lbStatusActive && lb.AppliedHash == lbAppliedHash(lb) && strings.Contains(lbRender(lb), ":30082")
			})
			for _, a := range lb.Appliances {
				if a.HAProxyHash != lbHash(lbRender(lb)) || !x.serves(a.ServerID, cert) {
					t.Fatalf("appliance %s did not keep the certificate and update the other Service", a.ServerID)
				}
			}
		})
		partialReload := func(t *testing.T, oldFile string, port int) {
			t.Helper()
			// The holder and standby confirmed different files before expiry.
			replacement := x.upload(fmt.Sprintf("partial-%d", port), unasked)
			replacement.Issued, replacement.CheckedAt = certOrdered(order), replacement.CreatedAt
			if err := certStore.Upsert(ctx, replacement.ID, replacement); err != nil {
				t.Fatal(err)
			}
			for _, a := range read().Appliances {
				if a.HoldsVIP {
					f.set(a.ServerID, func(g *lbGuest) { g.applyFails = "reload refused" })
				}
			}
			request(replacement.ID)
			before := converge("partial reload", func(lb *loadBalancer) bool {
				return lb.Status == lbStatusError && x.serves("301", replacement) != x.serves("302", replacement)
			})
			if _, err := certStore.SetByID(ctx, replacement.ID, pgdoc.M{"notAfter": time.Now().Add(-time.Hour)}, nil); err != nil {
				t.Fatal(err)
			}
			for _, a := range before.Appliances {
				f.set(a.ServerID, func(g *lbGuest) { g.applyFails = "" })
			}
			plain.Ports[0].NodePort = port
			backend := fmt.Sprintf(":%d", port)
			request(replacement.ID)
			lb := converge("partial expiry", func(lb *loadBalancer) bool { return strings.Contains(lbRender(lb), backend) })
			if lbClusterStatus(lb, plain.UID).State != lbgw.StateReady {
				t.Error("the outdated holder blocked an unrelated Service")
			}
			for _, a := range before.Appliances {
				want := replacement.File
				if a.HoldsVIP {
					want = oldFile
				}
				f.set(a.ServerID, func(g *lbGuest) {
					if !strings.Contains(g.loaded, backend) || !strings.Contains(g.loaded, "bind "+addr+":443 ssl crt /etc/haproxy/certs/"+want+".pem") {
						t.Errorf("appliance %s did not update the backend beside its confirmed TLS binding", a.ServerID)
					}
				})
			}
			request(cert.ID)
			converge("original certificate", func(lb *loadBalancer) bool {
				return lb.Status == lbStatusActive && x.serves("301", cert) && x.serves("302", cert)
			})
		}
		t.Run("ExpiresAfterPartialReload", func(t *testing.T) { partialReload(t, cert.File, 30084) })
		t.Run("SecretToProjectPartialReload", func(t *testing.T) {
			old := shop(named(hashB))
			old.UID, old.Name = portal.UID, portal.Name
			put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain, old}})
			lb := converge("gateway on a Secret", func(lb *loadBalancer) bool {
				return lb.Status == lbStatusActive && strings.Contains(lbRender(lb), "bind "+addr+":443 ssl crt /etc/haproxy/certs/"+fileB+".pem")
			})
			if users := lbClusterCertUsers(lb); len(users) != 0 {
				t.Error("a Secret was counted as a project certificate")
			}
			for _, a := range lb.Appliances {
				if !slices.Equal(a.TLSBindings[portal.UID+":443"].Files, []string{fileB}) {
					t.Error("missing confirmed Secret file")
				}
			}
			// On the first change after upgrade only the old config hash is available.
			if _, err := h.lbEdit(ctx, es, ext, func(lb *loadBalancer) {
				for i := range lb.Appliances {
					lb.Appliances[i].TLSBindings = nil
				}
			}); err != nil {
				t.Fatal(err)
			}
			partialReload(t, fileB, 30085)
		})
		t.Run("ExpiresInService", func(t *testing.T) {
			// Age the issued row after both appliances took it, not the replacement.
			if _, err := certStore.SetByID(ctx, cert.ID, pgdoc.M{"notAfter": time.Now().Add(-time.Hour)}, nil); err != nil {
				t.Fatal(err)
			}
			at := mark()
			plain.Ports[0].NodePort = 30083
			if st := request(cert.ID); st.Address != addr || event(st, lbgw.ReasonInvalidCertificate) == "" {
				t.Errorf("expiry: %+v", st)
			}
			lb := converge("backend changed after expiry", func(lb *loadBalancer) bool { return strings.Contains(lbRender(lb), ":30083") })
			for _, a := range lb.Appliances {
				f.set(a.ServerID, func(g *lbGuest) {
					if !strings.Contains(g.loaded, ":30083") || !strings.Contains(g.loaded, "bind "+addr+":443 ssl crt /etc/haproxy/certs/"+cert.File+".pem") {
						t.Errorf("appliance %s did not update the backend beside the retained TLS listener", a.ServerID)
					}
				})
			}
			if writes := certWrites(at); len(writes) != 0 {
				t.Errorf("expiry caused certificate writes: %v", writes)
			}
			if files, ok := h.lbApplyCerts(ctx, x.proj, lb); !ok || len(files) != 1 || files[0].Name != fileB {
				t.Error("only the other Service's Secret may be sent after expiry")
			}
			if lbClusterStatus(lb, plain.UID).State != lbgw.StateReady || lbClusterStatus(lb, portal.UID).Address != addr {
				t.Error("expiry held the unrelated Service or released the TLS address")
			}
		})
		// No controller call from here until the new content has reached both appliances.
		renewal := lbcerttest.New(t, lbcerttest.RSA(t, 2048), until, "shop.example.org")
		keyLines = append(keyLines, strings.Split(renewal.Key, "\n")[2])
		order.BaseGeneration = 1
		if err := h.PublishCertificate(ctx, order, renewal.Chain, renewal.Key); err != nil || x.place(cert.ID).State == lbPlaceCurrent {
			t.Fatalf("renewal before delivery: %v", err)
		}
		next, reloads := x.cert(cert.ID), x.reloads()
		h.DeliverCertificates(ctx)
		h.DeliverCertificates(ctx)
		if p := x.place(cert.ID); p.State != lbPlaceCurrent || x.reloads() != reloads+2 || !x.serves("301", next) || !x.serves("302", next) {
			t.Fatalf("one renewal per appliance: %+v, %d reloads", p, x.reloads()-reloads)
		}
		// An upload under the same id also reaches the pair immediately.
		next = x.replace(cert.ID, first, 0)
		h.lbCertDeliver(ctx, x.proj, cert.ID)
		x.settle(cert.ID, lbPlaceCurrent)
		if x.reloads() != reloads+4 || !x.serves("301", next) || !x.serves("302", next) {
			t.Fatal("replacement did not reach both appliances once")
		}
		// Another id for the same file changes ownership without a reload.
		next = x.upload("same-file", first)
		request(next.ID)
		lb = converge("new id, same file", func(lb *loadBalancer) bool {
			return len(lb.Cluster.ProjectCerts[next.ID]) != 0 && lbClusterStatus(lb, portal.UID).State == lbgw.StateReady
		})
		if _, err := h.lbCertRemove(ctx, "p1", cert.ID); err != nil || x.reloads() != reloads+4 {
			t.Fatalf("old id after switching without a reload: %v, %d reloads", err, x.reloads()-reloads-4)
		}
		stale := stored()
		for _, a := range lb.Appliances {
			f.set(a.ServerID, func(g *lbGuest) { g.applyFails = "reload refused" })
		}
		delete(portal.Annotations, key)
		put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain, portal}})
		lb = converge("detach refused", func(lb *loadBalancer) bool {
			return lb.Status == lbStatusError && !strings.Contains(lbRender(lb), next.File)
		})
		if !x.serves("301", next) || !x.serves("302", next) {
			t.Fatal("failed detach did not leave both appliances serving the certificate")
		}
		detaching := func() {
			t.Helper()
			inUse(next.ID)
			v, err := h.lbCertAnswer(ctx, x.proj, next.ID)
			if err != nil || !slices.Equal(v.UsedBy, []string{"cluster c1, Service web/gateway"}) || len(v.Places) != 1 ||
				v.Places[0].State == lbPlaceCurrent || !strings.Contains(v.Places[0].Reason, "still") {
				t.Errorf("certificate while detaching: %+v, %v", v, err)
			}
		}
		detaching()
		// Let the standby detach. The holder alone still protects the certificate.
		for _, a := range lb.Appliances {
			if !a.HoldsVIP {
				f.set(a.ServerID, func(g *lbGuest) { g.applyFails = "" })
			}
		}
		converge("one appliance detached", func(*loadBalancer) bool { return x.serves("301", next) != x.serves("302", next) })
		detaching()
		for _, a := range lb.Appliances {
			f.set(a.ServerID, func(g *lbGuest) { g.applyFails = "" })
		}
		lb = converge("annotation removed", func(lb *loadBalancer) bool {
			return lb.Status == lbStatusActive && !x.serves("301", next) && !x.serves("302", next)
		})
		if !strings.Contains(lbRender(lb), "bind "+addr+":443\n") || !strings.Contains(lbRender(lb), fileB) {
			t.Fatalf("TCP passthrough beside the Secret:\n%s", lbRender(lb))
		}
		if _, _, err := h.lbClusterApply(ctx, es, x.proj, ext, stale); err == nil || strings.Contains(lbRender(read()), next.File) {
			t.Fatal("a late pass restored the removed certificate")
		}
		if v, err := h.lbCertAnswer(ctx, x.proj, next.ID); err != nil || len(v.Places)+len(v.UsedBy) != 0 {
			t.Fatalf("certificate after detach: %+v, %v", v, err)
		}
		if _, err := h.lbCertRemove(ctx, "p1", next.ID); err != nil {
			t.Fatal(err)
		}

		t.Run("LostReloadResponse", func(t *testing.T) {
			lost := x.upload("lost", unasked)
			for _, app := range lb.Appliances {
				f.set(app.ServerID, func(g *lbGuest) { g.loseReload = true })
			}
			request(lost.ID)
			converge("reload without a reply", func(*loadBalancer) bool { return x.serves("301", lost) || x.serves("302", lost) })
			delete(portal.Annotations, key)
			put(lbgw.Request{Services: []lbgw.Service{shop(named(hashB)), plain, portal}})
			got := converge("unconfirmed detach", func(lb *loadBalancer) bool { return !strings.Contains(lbRender(lb), lost.File) })
			if !x.serves("301", lost) && !x.serves("302", lost) {
				t.Fatal("the fixture did not leave a guest serving the certificate")
			}
			for _, app := range got.Appliances {
				if _, confirmed := app.TLSBindings[portal.UID+":443"]; confirmed {
					t.Error("a lost response must not confirm the new binding")
				}
			}
			if v, err := h.lbCertAnswer(ctx, x.proj, lost.ID); err != nil || !slices.Equal(v.UsedBy, []string{"cluster c1, Service web/gateway"}) || len(v.Places) != 1 || v.Places[0].State == lbPlaceCurrent {
				t.Errorf("missing unconfirmed binding: %+v, %v", v, err)
			}
			if _, err := h.lbCertRemove(ctx, "p1", lost.ID); statusOf(err) != http.StatusConflict {
				t.Errorf("delete while a guest still serves the certificate: %v", err)
			}
			for _, app := range got.Appliances {
				f.set(app.ServerID, func(g *lbGuest) { g.agentDown, g.loseReload = false, false })
			}
			converge("detach confirmed", func(lb *loadBalancer) bool {
				return lb.Status == lbStatusActive && !x.serves("301", lost) && !x.serves("302", lost)
			})
			if _, err := h.lbCertRemove(ctx, "p1", lost.ID); err != nil {
				t.Fatal(err)
			}
		})

		t.Run("SharedLimit", func(t *testing.T) {
			if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"quota": pgdoc.M{"floatingIps": 8}}, nil); err != nil {
				t.Fatal(err)
			}
			// One Secret and fifteen project ids. The same id on another Service costs no slot.
			var ids []string
			for i := range lbgw.MaxClusterCerts {
				ids = append(ids, x.upload(fmt.Sprintf("limit-%d", i), first).ID)
			}
			tls := func(name string, ids ...string) lbgw.Service {
				s := portal
				s.UID, s.Name, s.Annotations = name, name, map[string]string{key: strings.Join(ids, ",")}
				return s
			}
			full := []lbgw.Service{plain, shop(named(hashB)), tls("a", ids[:4]...), tls("b", ids[4:8]...), tls("c", ids[8:12]...), tls("d", ids[12:15]...)}
			put(lbgw.Request{Services: full})
			lb := converge("sixteen certificates", func(lb *loadBalancer) bool { return lbClusterStatus(lb, "d").State == lbgw.StateReady })
			before := slices.Clone(lb.VIPs)
			full[0].Annotations = map[string]string{key: ids[15]}
			if a := put(lbgw.Request{Services: full}); event(status(a, plain.UID), lbgw.ReasonTooLarge) == "" || len(stored().Services[0].Ports) != 0 {
				t.Errorf("a seventeenth certificate left a plaintext listener: %+v", status(a, plain.UID))
			}
			full[0].Annotations = map[string]string{key: "unknown"}
			for _, extra := range [][]lbgw.Service{nil, {tls("extra", ids[15]), tls("shared", ids[0])}} {
				if len(extra) > 0 {
					full[2] = tls("a", "unknown") // its four retained ids must still count
				}
				a := put(lbgw.Request{Services: append(extra, full...)})
				if event(status(a, plain.UID), lbgw.ReasonInvalidCertificate) == "" ||
					status(a, "d").Address != lbClusterStatus(lb, "d").Address {
					t.Errorf("invalid id displaced a running Service: %+v", a.Services)
				}
				if len(extra) > 0 && (event(status(a, "a"), lbgw.ReasonInvalidCertificate) == "" || status(a, "extra").Reason != lbgw.ReasonTooLarge || status(a, "shared").State == lbgw.StateRefused) {
					t.Errorf("only the additional id should be refused: %+v", a.Services)
				}
				got := converge("limit", func(lb *loadBalancer) bool { return lb.Status == lbStatusActive })
				if len(got.VIPs) < len(before) || !slices.Equal(got.VIPs[:len(before)], before) || len(got.Cluster.ProjectCerts) != 15 ||
					!strings.Contains(lbRender(got), "bind "+lbClusterStatus(lb, "d").Address+":443 ssl") {
					t.Fatalf("at the limit: addresses %v, want %v; %d project ids", got.VIPs, before, len(got.Cluster.ProjectCerts))
				}
			}
		})
		configLimit := func(t *testing.T, addPorts bool) {
			t.Helper()
			gw = gateway()
			nodes = nil
			for i, addr := range reserved[:14] {
				nodes = append(nodes, lbgw.Node{Name: fmt.Sprintf("worker-%d", i), Address: addr})
			}
			services := []lbgw.Service{{UID: "first", Name: "first", Namespace: "web"}, {UID: "second", Name: "second", Namespace: "web"}}
			for i := range services {
				for j := range lbgw.MaxPorts {
					services[i].Ports = append(services[i].Ports, lbgw.Port{Protocol: "TCP", Port: 8000 + j, NodePort: 30000 + i*100 + j})
				}
			}
			// In the same request as the TLS change, four workers join or the
			// second Service adds four ports. Both need room on the pair.
			workers, initial := nodes, slices.Clone(services)
			if addPorts {
				initial[1].Ports = initial[1].Ports[:lbgw.MaxPorts-4]
			} else {
				nodes = workers[:10]
			}
			put(lbgw.Request{Services: initial})
			before := converge("two running Services", func(lb *loadBalancer) bool { return lbClusterStatus(lb, "second").State == lbgw.StateReady })
			nodes = workers
			ids := []string{}
			for i := range lbgw.MaxServiceCerts {
				ids = append(ids, x.upload(fmt.Sprintf("config-%t-%d", addPorts, i), first).ID)
			}
			// Four certificates do not fit. One fits, and must then stay in place
			// when the same four are requested again.
			steps := []struct{ ask, want, peer int }{{4, 0, lbgw.MaxPorts}, {1, 1, lbgw.MaxPorts}, {4, 1, lbgw.MaxPorts}}
			if addPorts {
				// Two changes ask for the same room, and the first Service is the older one: its four
				// certificates fit beside what the second serves, and the second's four ports wait.
				steps[0].want, steps[0].peer = 4, lbgw.MaxPorts-4
			}
			for _, tc := range steps {
				services[0].Annotations = map[string]string{key: strings.Join(ids[:tc.ask], ",")}
				a := put(lbgw.Request{Services: services})
				got := converge("TLS at the config limit", func(lb *loadBalancer) bool { return lb.Status == lbStatusActive })
				config := lbRender(got)
				warned := event(status(a, "first"), lbgw.ReasonTooLarge) != ""
				binds := min(tc.want, 1) * lbgw.MaxPorts
				if !slices.Equal(got.VIPs, before.VIPs) || len(got.Cluster.Releasing) != 0 || warned != (tc.ask > tc.want) ||
					(event(status(a, "second"), lbgw.ReasonTooLarge) != "") != (tc.peer < lbgw.MaxPorts) ||
					lbClusterStatus(got, "second").State != lbgw.StateReady || strings.Count(config, "bind "+before.VIPs[1]+":") != tc.peer ||
					len(got.Cluster.ProjectCerts) != tc.want || strings.Count(config, "bind "+before.VIPs[0]+":") != binds || strings.Count(config, " ssl crt ") != binds {
					t.Fatalf("TLS expansion %+v: %d bytes before, %d after, addresses %v -> %v, Services %+v", tc, len(lbRender(before)), len(config), before.VIPs, got.VIPs, a.Services)
				}
			}
			t.Run("ProjectToSecrets", func(t *testing.T) {
				// Only the source changes. The other Service and the workers stay put.
				before := read()
				names := []string{"one", "two", "three", "four"}
				uploads := []lbgw.CertificateData{data(second), data(first), data(unasked), data(renewal)}
				services[0].Annotations = map[string]string{"proxcloud.io/lb-tls-secret": strings.Join(names, ",")}
				for i, up := range uploads {
					services[0].Certificates = append(services[0].Certificates, lbgw.CertRef{Secret: names[i], SHA256: hash(up)})
				}
				a := put(lbgw.Request{Services: services, CertificateData: uploads})
				got := converge("oversized switch to Secrets", func(lb *loadBalancer) bool { return lb.Status == lbStatusActive })
				if event(status(a, "first"), lbgw.ReasonTooLarge) == "" || len(status(a, "second").Events) != 0 ||
					stored().Services[0].Annotations[key] != ids[0] || !slices.Equal(got.VIPs, before.VIPs) || lbRender(got) != lbRender(before) {
					t.Fatalf("switch to Secrets: addresses %v -> %v, Services %+v", before.VIPs, got.VIPs, a.Services)
				}
			})
		}
		t.Run("ConfigLimit", func(t *testing.T) { configLimit(t, false) })
		t.Run("ConfigLimitPeerEdit", func(t *testing.T) { configLimit(t, true) })
	})

	// 10. Nothing but the sealed blob and the appliances' certificate files holds a key. The audit writes its events in
	// the background: the two certificates taken and the one refused.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if n, err := db.C("auditEvent").Count(ctx, pgdoc.M{}); err == nil && n >= 3 {
			break
		} else if err != nil || time.Now().After(deadline) {
			t.Fatalf("%d audit events of the cluster's certificates, want three: %v", n, err)
		}
	}
	for _, collection := range []string{"lbGatewayState", "cloudResource", "auditEvent", "lb_certificates", "lbGatewayCredential"} {
		var docs []json.RawMessage
		if err := db.C(collection).Find(ctx, pgdoc.M{}, &docs); err != nil {
			t.Fatal(err)
		}
		if collection != "lb_certificates" && len(docs) == 0 {
			t.Errorf("%s is empty: the test read the wrong collection", collection)
		}
		for _, doc := range docs {
			if holdsKey(string(doc)) || strings.Contains(string(doc), "BEGIN CERTIFICATE") {
				t.Errorf("a row of %s holds a certificate or a key", collection)
			}
		}
	}
	var audited []audit.AuditEvent
	if err := db.C("auditEvent").Find(ctx, pgdoc.M{}, &audited); err != nil {
		t.Fatal(err)
	}
	taken := 0
	for _, ev := range audited {
		if ev.ResourceMetadata["field"] == "lbCertificate" && ev.Action == audit.ActionCreate && ev.ResourceMetadata["secret"] == "web/shop-tls" && ev.ResourceMetadata["fingerprint"] != "" {
			taken++
		}
		if raw, _ := json.Marshal(ev); strings.Contains(string(raw), hashA) || strings.Contains(string(raw), hashB) {
			t.Errorf("an audit event holds the hash of a Secret's content: %s", raw)
		}
	}
	if taken != 2 {
		t.Errorf("%d audit events of a certificate taken, want the two that were", taken)
	}
	gwAudited, _ := json.Marshal(gwAudit)
	logMu.Lock()
	logged := logs.String()
	logMu.Unlock()
	for where, text := range map[string]string{"the log": logged, "the gateway's audit": string(gwAudited), "an answer": strings.Join(answers, "\n")} {
		if holdsKey(text) || strings.Contains(text, "BEGIN CERTIFICATE") {
			t.Errorf("%s holds a certificate or a key", where)
		}
	}
	wireMu.Lock()
	for _, c := range wire {
		if holdsKey(c.body) && !strings.HasPrefix(c.file, "/etc/haproxy/certs/") {
			t.Errorf("a key on the wire outside a certificate file write: %s", c.file)
		}
	}
	wireMu.Unlock()

	// A cluster whose Secrets changed faster than its passes cleared up: the rows nothing names go when one more
	// certificate arrives, and the row of a Service that is held as it was served stays, though the request names
	// that Service with a Secret that is gone.
	c3 := &lbgw.Credential{ID: "c3", ProjectID: "p1", ComputeServiceID: "svc", KubernetesServiceID: "k8s", NetworkID: "net-1", Vnet: "v1"}
	if err := store.PutState(ctx, &lbgw.State{ID: "c3", Services: []lbgw.Service{shop(named(hashA))}, CertHashes: []string{hashA}}); err != nil {
		t.Fatal(err)
	}
	leftovers := []lbCertificate{{ID: lbClusterCertID("c3", hashA), ProjectID: lbClusterCertOwner("c3"), SecretHash: hashA,
		LBCertificate: pve.LBCertificate{File: strings.Repeat("a", 64), NotAfter: until}}}
	for i := range lbClusterCertRows {
		gone := fmt.Sprintf("%064x", i)
		leftovers = append(leftovers, lbCertificate{ID: lbClusterCertID("c3", gone), ProjectID: lbClusterCertOwner("c3"), SecretHash: gone})
	}
	for i := range leftovers {
		if err := certStore.Upsert(ctx, leftovers[i].ID, &leftovers[i]); err != nil {
			t.Fatal(err)
		}
	}
	api := lbgw.Service{UID: "api", Namespace: "web", Name: "api", ExternalTrafficPolicy: "Cluster", Certificates: []lbgw.CertRef{{Secret: "api-tls", SHA256: hashB}},
		Ports: []lbgw.Port{{Protocol: "TCP", Port: 8443, NodePort: 30843}}, Annotations: map[string]string{"proxcloud.io/lb-tls-secret": "api-tls"}}
	kept, held, _, err = h.lbClusterTLS(ctx, c3, []lbgw.Service{shop(lbgw.CertRef{Secret: "shop-tls", Problem: lbgw.CertNotFound}), api}, []lbgw.CertificateData{data(second)}, nil, nil)
	var left []string
	for _, row := range certRows(lbClusterCertOwner("c3")) {
		left = append(left, row.SecretHash)
	}
	slices.Sort(left)
	want := []string{hashA, hashB}
	slices.Sort(want)
	if err != nil || len(kept.Services) != 2 || !slices.Equal(kept.Services[0].Certificates, []lbgw.CertRef{named(hashA)}) || event(held["shop"], lbgw.ReasonInvalidCertificate) == "" || !slices.Equal(left, want) {
		t.Fatalf("more rows than a cluster may leave: %d rows left, kept %+v, %+v %v", len(left), kept, held, err)
	}
	if err := h.lbDropState(ctx, "c3"); err != nil {
		t.Fatal(err)
	}

	// 11. The certificates go with the cluster: the last step of its release (LBReleaseCluster, whose appliances'
	// part TestLBClusterStateConverges runs) drops them with the state.
	if err := h.lbDropState(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if st, _ := store.State(ctx, "c1"); st != nil || len(certRows(lbClusterCertOwner("c1"))) != 0 {
		t.Fatalf("after the release: state %v, %d certificate rows", st != nil, len(certRows(lbClusterCertOwner("c1"))))
	}
}

// A cluster that never used project certificates must not hold up a revocation.
// But the last listener can have gone while an appliance still has its certificate.
func TestLBCertificateAfterClusterDetach(t *testing.T) {
	x := newCertFixture(t)
	x.balancer("abc", "192.0.2.1")
	confirmed := map[string]lbClusterBinding{"shop:443": {Service: "web/shop", IDs: []string{"shop"}}}
	pending := map[string][]string{"shop": {"web/shop"}}
	for _, tc := range []struct {
		state   string
		users   map[string]lbClusterBinding
		pending map[string][]string
		gens    map[string]int
		used    bool
	}{
		{lbAppUp, nil, nil, nil, false},
		{lbAppDown, map[string]lbClusterBinding{"shop:443": {Files: []string{"secret-file"}}}, nil, nil, false},
		{lbAppUp, nil, nil, map[string]int{"shop": 1}, true},
		{lbAppDown, confirmed, nil, nil, true}, // an upload from before generations
		{lbAppDown, nil, pending, nil, true},
		{lbAppGone, confirmed, pending, map[string]int{"shop": 1}, false},
	} {
		if _, err := x.h.lbEdit(t.Context(), x.es, "lb-abc", func(lb *loadBalancer) {
			lb.Cluster = &lbCluster{ID: "c1"}
			a := &lb.Appliances[0]
			a.State, a.TLSBindings, a.PendingProjectCerts, a.CertGenerations = tc.state, tc.users, tc.pending, tc.gens
		}); err != nil {
			t.Fatal(err)
		}
		if places, err := x.h.certMayServe(t.Context(), "p1"); err != nil || (len(places) != 0) != tc.used {
			t.Errorf("revocation with %+v: %+v, %v", tc, places, err)
		}
		if used, err := x.h.lbCertsUsed(t.Context(), "p1"); err != nil || (len(used["shop"]) != 0) != (tc.used && (tc.users != nil || tc.pending != nil)) {
			t.Errorf("delete with %+v: %+v, %v", tc, used, err)
		}
	}
}
