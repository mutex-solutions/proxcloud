package dbaas

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// mariaDBCluster is fakeAPI with a server and mariadb-operator as its source at 26.10.2 has it: the server gets the
// password of a Secret only when that has the operator's label, and a Connection is Ready once its own password works.
// A patch over a revision that is not the current one is refused, as the API server does.
type mariaDBCluster struct {
	*fakeAPI
	away      bool              // the operator does nothing
	follows   bool              // the operator changes the server
	server    map[string]string // Secret of the account → the password the server takes
	revision  map[string]int    // Secret → its resourceVersion
	says      string            // the message of a Connection that is not Ready
	refuseCR  error             // what the create of a Connection answers
	refuseGet error             // what a read of the Connections answers
	refuseGo  error             // what the write of the password answers after it was stored
	hang      bool              // nothing answers before the caller gives up
	onPoll    func()
}

const accessDenied = "failed to connect: Error 1045 (28000): Access denied for user '%s'@'10.0.0.1' (using password: YES)"

func (f *mariaDBCluster) GetCore(ctx context.Context, plural, ns, name string) (map[string]any, error) {
	if plural != "secrets" {
		return f.fakeAPI.GetCore(ctx, plural, ns, name)
	}
	if err := f.gone(ctx); err != nil {
		return nil, err
	}
	sec := f.secrets[key(ns, name)]
	if sec == nil {
		return nil, nil
	}
	data := map[string]any{}
	for k, v := range f.secretData[key(ns, name)] {
		data[k] = base64.StdEncoding.EncodeToString(v)
	}
	annotations := map[string]any{} // a copy: a test keeps one read over a later write
	for k, v := range dig(sec, "metadata", "annotations").(map[string]any) {
		annotations[k] = v
	}
	return map[string]any{"data": data, "metadata": map[string]any{"name": name, "uid": "uid-" + name,
		"resourceVersion": strconv.Itoa(f.revision[name]), "annotations": annotations}}, nil
}

func (f *mariaDBCluster) gone(ctx context.Context) error {
	if f.hang {
		<-ctx.Done()
	}
	return ctx.Err()
}

func (f *mariaDBCluster) MergePatchCore(ctx context.Context, plural, ns, name string, patch map[string]any) error {
	if plural != "secrets" {
		return f.fakeAPI.MergePatchCore(ctx, plural, ns, name, patch)
	}
	if err := f.gone(ctx); err != nil {
		return err
	}
	f.ops = append(f.ops, "patchsecret:"+name)
	if digStr(patch, "metadata", "resourceVersion") != strconv.Itoa(f.revision[name]) {
		return &kamajik8s.APIError{Status: 409, Message: "the object has been modified"}
	}
	f.revision[name]++
	for _, part := range []string{"labels", "annotations"} {
		has := dig(f.secrets[key(ns, name)], "metadata", part).(map[string]any)
		set, _ := dig(patch, "metadata", part).(map[string]any)
		for k, v := range set {
			if has[k] = v; v == nil {
				delete(has, k)
			}
		}
	}
	before := string(f.secretData[key(ns, name)]["password"])
	for k, v := range patch["data"].(map[string]any) {
		if v == nil {
			delete(f.secretData[key(ns, name)], k)
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(v.(string))
		if err != nil {
			return err
		}
		f.secretData[key(ns, name)][k] = raw
	}
	if f.refuseGo != nil && string(f.secretData[key(ns, name)]["password"]) != before {
		err := f.refuseGo
		f.refuseGo = nil
		return err
	}
	return nil
}

func (f *mariaDBCluster) ApplyCR(ctx context.Context, group, version, plural string, obj map[string]any) error {
	if f.refuseCR != nil {
		return f.refuseCR
	}
	return f.fakeAPI.ApplyCR(ctx, group, version, plural, obj)
}

func (f *mariaDBCluster) DeleteSecret(ctx context.Context, ns, name string) error {
	if err := f.gone(ctx); err != nil {
		return err
	}
	return f.fakeAPI.DeleteSecret(ctx, ns, name)
}

func (f *mariaDBCluster) ListCRs(ctx context.Context, group, version, plural, ns, sel string) ([]map[string]any, error) {
	list, err := f.fakeAPI.ListCRs(ctx, group, version, plural, ns, sel)
	if plural != "connections" {
		return list, err
	}
	if f.onPoll != nil {
		f.onPoll()
	}
	if err := f.gone(ctx); err != nil {
		return nil, err
	}
	if f.refuseGet != nil {
		return nil, f.refuseGet
	}
	if f.away {
		return list, nil
	}
	for name := range f.server {
		if _, watched := dig(f.secrets[key(ns, name)], "metadata", "labels", labelMariaDBWatch).(string); watched && f.follows {
			f.server[name] = f.password(name)
		}
	}
	for _, c := range list {
		if dig(c, "spec", "healthCheck") == nil {
			return nil, errors.New("this Connection would be Ready without a login")
		}
		user := digStr(c, "spec", "username")
		account := AuthSecretName(digStr(c, "spec", "mariaDbRef", "name"))
		if user != "app" {
			account = UserSecretName(digStr(c, "spec", "mariaDbRef", "name"), user)
		}
		cond := map[string]any{"type": "Ready", "status": "False", "message": f.says}
		if f.says == "" {
			cond["message"] = fmt.Sprintf(accessDenied, user)
		}
		if own := f.password(digStr(c, "spec", "passwordSecretKeyRef", "name")); own == f.server[account] {
			cond = map[string]any{"type": "Ready", "status": "True", "message": "Healthy"}
		}
		c["status"] = map[string]any{"conditions": []any{cond}}
	}
	return list, nil
}

func newMariaDBCluster(t *testing.T) (*mariaDBCluster, *Service, DatabaseSpec) {
	t.Helper()
	times := resetTimes
	t.Cleanup(func() { resetTimes = times })
	resetTimes.try, resetTimes.take, resetTimes.back, resetTimes.all = 100*time.Millisecond, 200*time.Millisecond, 400*time.Millisecond, 500*time.Millisecond
	resetTimes.poll = time.Millisecond
	f := &mariaDBCluster{fakeAPI: newFakeAPI(), follows: true, revision: map[string]int{}}
	s, spec := NewWithAPI(f, testConfig(), "svc-dbaas"), testSpec(EngineMariaDB, "11.8")
	if _, err := s.CreateDatabase(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAccess(t.Context(), spec.ProjectID, spec.ID, EngineMariaDB, []DBDatabase{{Name: "shop"}},
		[]DBUser{{Name: "shop_app", Databases: []string{"shop"}}, {Name: "max_user_connections", Databases: []string{"shop"}}, {Name: "login_x", Databases: []string{"shop"}}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.crs["mariadbs"] = map[string]map[string]any{key("pc-db-p1", spec.ID): {"metadata": map[string]any{"name": spec.ID},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "message": "Running"}}}}}
	f.server = map[string]string{}
	for _, name := range []string{AuthSecretName(spec.ID), UserSecretName(spec.ID, "shop_app"), UserSecretName(spec.ID, "max_user_connections"), UserSecretName(spec.ID, "login_x")} {
		if _, ok := dig(f.secrets[key("pc-db-p1", name)], "metadata", "labels", labelMariaDBWatch).(string); !ok {
			t.Errorf("%s is made without the operator's label: it would follow a change after 10 hours", name)
		}
		f.server[name] = f.password(name)
	}
	f.services[key("pc-db-p1", LBServiceNameFor(EngineMariaDB, spec.ID))] = map[string]any{"status": map[string]any{"loadBalancer": map[string]any{"ingress": []any{map[string]any{"ip": "192.0.2.10"}}}}}
	f.ops = nil
	return f, s, spec
}

func (f *mariaDBCluster) password(name string) string {
	return string(f.secretData[key("pc-db-p1", name)]["password"])
}

// open: the Secret says that its password may not work.
func (f *mariaDBCluster) open(name string) bool {
	op, _ := resetOf(f.secrets[key("pc-db-p1", name)])
	_, previous := f.secretData[key("pc-db-p1", name)][previousPassword]
	return op != "" || previous
}

// logins are the Secrets of the logins still there; with one, in a cluster, goes the Connection it owns.
func (f *mariaDBCluster) logins() (names []string) {
	for name, sec := range f.secrets {
		if digStr(sec, "metadata", "annotations", annotationPasswordReset) == loginMark {
			names = append(names, name)
		}
	}
	return names
}

func (f *mariaDBCluster) nothingLeft(t *testing.T, account string) {
	t.Helper()
	if left := f.logins(); len(left) > 0 || f.open(account) {
		t.Errorf("logins %v stay, the reset is open: %v", left, f.open(account))
	}
}

func answer(t *testing.T, err error, status int, text string) {
	t.Helper()
	var he *httpx.HTTPError
	if !errors.As(err, &he) || he.Status != status || !strings.Contains(he.Msg, text) {
		t.Errorf("the answer: %v, want %d with %q", err, status, text)
	}
}

// Both accounts: the answer comes only when the server takes the password. A database from before the label gets it with
// the reset, and the ownership labels stay.
func TestMariaDBPasswordReset(t *testing.T) {
	for user, account := range map[string]func(string) string{
		"app": AuthSecretName, "shop_app": func(id string) string { return UserSecretName(id, "shop_app") }} {
		f, s, spec := newMariaDBCluster(t)
		name := account(spec.ID)
		labels := dig(f.secrets[key("pc-db-p1", name)], "metadata", "labels").(map[string]any)
		delete(labels, labelMariaDBWatch)
		reset := func() (string, error) { return s.ResetPassword(t.Context(), "p1", spec.ID, EngineMariaDB) }
		if user != "app" {
			reset = func() (string, error) { return s.ResetUserPassword(t.Context(), "p1", spec.ID, user) }
		}
		before := f.password(name)
		pw, err := reset()
		if err != nil || pw == "" || pw == before || f.server[name] != pw || f.password(name) != pw || labels[LabelManagedBy] != ManagedByValue {
			t.Errorf("%s: %q %v, the server takes %q, the Secret has %q, labels %v", user, pw, err, f.server[name], f.password(name), labels)
		}
		f.nothingLeft(t, name)
		for _, c := range f.crs["connections"] {
			ref, _ := dig(c, "metadata", "ownerReferences").([]any)
			own := digStr(c, "spec", "passwordSecretKeyRef", "name")
			if digStr(c, "spec", "username") != user || own == name || len(ref) != 1 || digStr(ref[0].(map[string]any), "uid") != "uid-"+own || digStr(c, "spec", "secretName") == own {
				t.Errorf("%s: the Connection signs in with a Secret of its own, which owns it: %v", user, c)
			}
		}
		if len(f.crs["connections"]) != 1 {
			t.Errorf("%s: %d logins", user, len(f.crs["connections"]))
		}
	}
}

// A server that does not take the password keeps the old one, in the Secret too, whatever ended the wait, and the answer
// says so because a login with it worked.
func TestMariaDBPasswordResetPutsTheOldOneBack(t *testing.T) {
	for name, edit := range map[string]func(f *mariaDBCluster, written func() bool, cancel context.CancelFunc){
		"the operator does not change the server": func(*mariaDBCluster, func() bool, context.CancelFunc) {},
		"the caller is gone": func(f *mariaDBCluster, written func() bool, cancel context.CancelFunc) {
			f.onPoll = func() {
				if written() {
					cancel()
				}
			}
		},
		"the write failed and arrived": func(f *mariaDBCluster, _ func() bool, _ context.CancelFunc) { f.refuseGo = errors.New("timeout") },
	} {
		t.Run(name, func(t *testing.T) {
			f, s, spec := newMariaDBCluster(t)
			f.follows = false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			secret := AuthSecretName(spec.ID)
			before := f.password(secret)
			edit(f, func() bool { return f.password(secret) != before }, cancel)
			pw, err := s.ResetPassword(ctx, "p1", spec.ID, EngineMariaDB)
			answer(t, err, http.StatusServiceUnavailable, "the old one stays: it was checked and works")
			if pw != "" || f.password(secret) != before || f.revision[secret] < 3 {
				t.Errorf("handed out %q, the Secret has %q, before %q, written %d times", pw, f.password(secret), before, f.revision[secret])
			}
			f.nothingLeft(t, secret)
		})
	}
}

// The server took the new password and the operator went away before it said so. Nobody can say then which password works:
// the answer does not promise the old one, the connection page shows none, and the sweep settles it once the operator is
// back, also after a restart of the API.
func TestMariaDBPasswordResetLeftOpen(t *testing.T) {
	f, s, spec := newMariaDBCluster(t)
	secret := AuthSecretName(spec.ID)
	before := f.password(secret)
	f.onPoll = func() {
		if now := f.password(secret); now != before {
			f.server[secret], f.away = now, true
		}
		if _, err := s.ConnectionInfo(t.Context(), "p1", spec.ID); f.open(secret) {
			answer(t, err, http.StatusConflict, "it was not checked yet which one works")
		}
	}
	_, err := s.ResetPassword(t.Context(), "p1", spec.ID, EngineMariaDB)
	answer(t, err, http.StatusServiceUnavailable, "could not be checked yet")
	if f.password(secret) != before || !f.open(secret) || f.server[secret] == before {
		t.Fatalf("the Secret has %q, before %q, open %v", f.password(secret), before, f.open(secret))
	}
	_, err = s.ConnectionInfo(t.Context(), "p1", spec.ID)
	answer(t, err, http.StatusConflict, "being changed")

	f.onPoll = nil
	sweep := func() error {
		for _, sec := range f.secrets {
			dig(sec, "metadata").(map[string]any)["namespace"] = "pc-db-p1"
		}
		_, err := s.FinalizeAllOrphans(t.Context())
		return err
	}
	if err := sweep(); err != nil || !f.open(secret) {
		t.Errorf("within the claim the reset is its request's: %v, open %v", err, f.open(secret))
	}
	mark := dig(f.secrets[key("pc-db-p1", secret)], "metadata", "annotations").(map[string]any)
	_, op, _ := strings.Cut(mark[annotationPasswordReset].(string), " ")
	mark[annotationPasswordReset] = "2026-01-01T00:00:00Z " + op
	if err := sweep(); err == nil || !f.open(secret) || len(f.logins()) != 1 {
		t.Errorf("the operator is still away: %v, open %v, logins %v", err, f.open(secret), f.logins())
	}
	f.away = false
	if err := sweep(); err != nil || f.server[secret] != before || f.password(secret) != before {
		t.Errorf("the operator is back: %v, the server takes %q, the Secret has %q, want %q", err, f.server[secret], f.password(secret), before)
	}
	f.nothingLeft(t, secret)
	if info, err := s.ConnectionInfo(t.Context(), "p1", spec.ID); err != nil || info.Password != before {
		t.Errorf("%v %v", info, err)
	}

	// The API died right after its write: the Secret still has the new password, and nobody has seen it.
	name := UserSecretName(spec.ID, "login_x")
	was := f.password(name)
	login := spec.ID + "-login-abc"
	if err := s.mariaDBLogin(t.Context(), "p1", spec.ID, "login_x", "never-shown", login, "1s"); err != nil {
		t.Fatal(err)
	}
	dig(f.secrets[key("pc-db-p1", name)], "metadata", "annotations").(map[string]any)[annotationPasswordReset] = "2026-01-01T00:00:00Z " + login
	f.secretData[key("pc-db-p1", name)]["password"], f.secretData[key("pc-db-p1", name)][previousPassword] = []byte("never-shown"), []byte(was)
	f.server[name] = "never-shown"
	if err := sweep(); err != nil || f.server[name] != was || f.password(name) != was {
		t.Errorf("after a restart: %v, the server takes %q, the Secret has %q, want %q", err, f.server[name], f.password(name), was)
	}
	f.nothingLeft(t, name)
}

// Two resets of one account at a time: whoever fails, the Secret ends with a password somebody has.
func TestMariaDBPasswordResetsOverlap(t *testing.T) {
	overlap := func(t *testing.T, claim time.Duration, follows, afterWrite bool, second func(error, string)) (f *mariaDBCluster, secret, before string, err error) {
		f, s, spec := newMariaDBCluster(t)
		resetTimes.claim = claim
		secret = AuthSecretName(spec.ID)
		before = f.password(secret)
		f.follows = follows
		f.onPoll = func() {
			if !afterWrite || f.password(secret) != before {
				f.onPoll = nil
				pw, err := s.ResetPassword(t.Context(), "p1", spec.ID, EngineMariaDB)
				second(err, pw)
			}
		}
		_, err = s.ResetPassword(t.Context(), "p1", spec.ID, EngineMariaDB)
		return f, secret, before, err
	}
	const refused = "Another request is resetting this password, so nothing was changed"
	t.Run("the second is refused while the first runs", func(t *testing.T) {
		f, secret, before, err := overlap(t, time.Minute, false, true, func(err error, _ string) { answer(t, err, http.StatusConflict, refused) })
		answer(t, err, http.StatusServiceUnavailable, "the old one stays")
		if f.password(secret) != before {
			t.Errorf("the Secret has %q, want %q", f.password(secret), before)
		}
		f.nothingLeft(t, secret)
	})
	t.Run("both fail, and the second took over", func(t *testing.T) {
		f, secret, before, err := overlap(t, 0, false, true, func(err error, _ string) {
			answer(t, err, http.StatusServiceUnavailable, "the old one stays")
		})
		if err == nil || f.password(secret) != before {
			t.Errorf("%v, the Secret has %q, want the password of before both, %q", err, f.password(secret), before)
		}
		f.nothingLeft(t, secret)
	})
	t.Run("the second is done before the first writes", func(t *testing.T) {
		var theirs string
		f, secret, _, err := overlap(t, time.Minute, true, false, func(err error, pw string) {
			if theirs = pw; err != nil {
				t.Error(err)
			}
		})
		answer(t, err, http.StatusConflict, refused)
		if theirs == "" || f.password(secret) != theirs || f.server[secret] != theirs {
			t.Errorf("handed out %q, the Secret has %q, the server takes %q", theirs, f.password(secret), f.server[secret])
		}
		f.nothingLeft(t, secret)
	})
}

// What stops a reset before the password changes: the Secret is not written at all.
func TestMariaDBPasswordResetRefused(t *testing.T) {
	ready := func(conds ...any) func(*mariaDBCluster, string) {
		return func(f *mariaDBCluster, id string) {
			f.crs["mariadbs"][key("pc-db-p1", id)]["status"] = map[string]any{"conditions": conds}
		}
	}
	forbidden := &kamajik8s.APIError{Status: 403, Message: "connections is forbidden"}
	for name, tc := range map[string]struct {
		edit   func(*mariaDBCluster, string)
		status int
		text   string
	}{
		"an instance is away": {ready(map[string]any{"type": "Ready", "status": "False", "message": "Not healthy"}),
			http.StatusConflict, "only while all its instances are ready, so nothing was changed. Try again when they are. The database operator says: Not healthy"},
		"not ready without a word": {ready(map[string]any{"type": "Ready", "status": "False"}), http.StatusConflict, "only while all its instances are ready"},
		"no condition yet":         {ready(), http.StatusConflict, "only while all its instances are ready"},
		"no MariaDB yet":           {func(f *mariaDBCluster, id string) { delete(f.crs, "mariadbs") }, http.StatusConflict, "not ready yet"},
		"no Secret yet":            {func(f *mariaDBCluster, id string) { delete(f.secrets, key("pc-db-p1", AuthSecretName(id))) }, http.StatusConflict, "not ready yet"},
		"the webhook is down": {func(f *mariaDBCluster, id string) {
			f.refuseCR = &kamajik8s.APIError{Status: 500, Message: "failed calling webhook"}
		}, http.StatusServiceUnavailable, "so nothing was changed"},
		"the operator is down":           {func(f *mariaDBCluster, id string) { f.away = true }, http.StatusServiceUnavailable, "so nothing was changed"},
		"no right to make a login":       {func(f *mariaDBCluster, id string) { f.refuseCR = forbidden }, http.StatusConflict, "apply deploy/dbaas-cluster/rbac.yaml again"},
		"no right to read how one ended": {func(f *mariaDBCluster, id string) { f.refuseGet = forbidden }, http.StatusConflict, "apply deploy/dbaas-cluster/rbac.yaml again"},
	} {
		t.Run(name, func(t *testing.T) {
			f, s, spec := newMariaDBCluster(t)
			tc.edit(f, spec.ID)
			_, err := s.ResetPassword(t.Context(), "p1", spec.ID, EngineMariaDB)
			answer(t, err, tc.status, tc.text)
			for _, op := range f.ops {
				if strings.HasPrefix(op, "patchsecret:") {
					t.Errorf("the password was written: %v", f.ops)
				}
			}
			if left := f.logins(); len(left) > 0 {
				t.Errorf("logins %v stay", left)
			}
		})
	}
}

// A user with as many connections as it may have gets that refusal (1226) only after the server took the password. The
// name of a user, which every refusal carries, proves nothing.
func TestMariaDBPasswordResetOfABusyUser(t *testing.T) {
	f, s, spec := newMariaDBCluster(t)
	secret := AuthSecretName(spec.ID)
	before := f.password(secret)
	f.follows = false
	f.onPoll = func() {
		if f.password(secret) != before {
			f.says = "failed to connect: Error 1226 (42000): User 'app' has exceeded the 'max_user_connections' resource (current value: 20)"
		}
	}
	if pw, err := s.ResetPassword(t.Context(), "p1", spec.ID, EngineMariaDB); err != nil || pw == before || f.password(secret) != pw {
		t.Errorf("%q %v", pw, err)
	}
	f, s, spec = newMariaDBCluster(t)
	f.follows = false
	if pw, err := s.ResetUserPassword(t.Context(), "p1", spec.ID, "max_user_connections"); err == nil {
		t.Errorf("a login that was refused (%s) handed out %q", fmt.Sprintf(accessDenied, "max_user_connections"), pw)
	}
}

// The answer is there within the budget, also when the cluster stops to answer after the password was written.
func TestMariaDBPasswordResetEndsInTime(t *testing.T) {
	if r := resetTimes; r.try >= r.take || r.take >= r.back || r.back >= r.all || r.all >= time.Minute || r.claim <= r.all {
		t.Errorf("a reverse proxy gives up after a minute, and nobody else may finish a reset that runs: %+v", r)
	}
	f, s, spec := newMariaDBCluster(t)
	secret := AuthSecretName(spec.ID)
	before := f.password(secret)
	f.onPoll = func() { f.hang = f.password(secret) != before }
	start := time.Now()
	_, err := s.ResetPassword(t.Context(), "p1", spec.ID, EngineMariaDB)
	answer(t, err, http.StatusServiceUnavailable, "could not be checked yet")
	if took := time.Since(start); took > resetTimes.all+2*time.Second {
		t.Errorf("took %s, the budget is %s", took, resetTimes.all)
	}
}
