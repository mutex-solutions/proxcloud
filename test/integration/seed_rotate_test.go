//go:build integration

package integration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// tokenSeed is a seed's API with the portal's token Secrets: a token works while its Secret is there.
type tokenSeed struct {
	mu      sync.Mutex
	secrets map[string]string // name: UID
	made    int
	onMade  func() // runs once, when a Secret has been made
}

func seedToken(name string) string { return "token-of-" + name }

func (s *tokenSeed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const path = "/api/v1/namespaces/proxcloud-system/secrets"
	s.mu.Lock()
	var after func()
	defer func() {
		s.mu.Unlock()
		if after != nil {
			after()
		}
	}()
	answer := func(status int, v any) { w.WriteHeader(status); _ = json.NewEncoder(w).Encode(v) }
	object := func(name string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": name, "uid": s.secrets[name]},
			"data": map[string]any{"token": base64.StdEncoding.EncodeToString([]byte(seedToken(name)))}}
	}
	if s.secrets[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer token-of-")] == "" {
		answer(http.StatusUnauthorized, map[string]any{"message": "Unauthorized"})
		return
	}
	var body struct {
		Metadata      struct{ Name string }
		Preconditions struct{ UID string }
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	name := strings.TrimPrefix(r.URL.Path, path+"/")
	switch {
	case strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews"):
		answer(http.StatusCreated, map[string]any{"status": map[string]any{"allowed": true}})
	case r.Method == http.MethodGet && r.URL.Path == path:
		items := []any{}
		for name := range s.secrets {
			items = append(items, object(name))
		}
		answer(http.StatusOK, map[string]any{"items": items})
	case r.Method == http.MethodPost && r.URL.Path == path && s.secrets[body.Metadata.Name] == "":
		s.made++
		s.secrets[body.Metadata.Name] = fmt.Sprintf("uid-%d", s.made)
		after, s.onMade = s.onMade, nil
		answer(http.StatusCreated, object(body.Metadata.Name))
	case s.secrets[name] == "":
		answer(http.StatusNotFound, map[string]any{"message": "not found"})
	case r.Method == http.MethodGet:
		answer(http.StatusOK, object(name))
	case r.Method == http.MethodDelete && body.Preconditions.UID == s.secrets[name]:
		delete(s.secrets, name)
		answer(http.StatusOK, map[string]any{})
	default:
		answer(http.StatusConflict, map[string]any{"message": "conflict"})
	}
}

// Two replacements of the seed credential at once, from two API replicas: one goes through and the other answers that one
// is going on; the stored credential opens the seed after every round. A run that started and ended while the token was
// made refuses the store, as its stage 6 may have swept the new Secret.
func TestRotateSeedOneAtATime(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	jobs := durablejobs.New(db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	stores := []*platformlife.Store{platformlife.NewStore(db, textcrypt.New("test-key")), platformlife.NewStore(db, textcrypt.New("test-key"))}
	store := stores[0]
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	first := "proxcloud-portal-token-g1"
	seed := &tokenSeed{secrets: map[string]string{first: "uid-0"}}
	srv := httptest.NewTLSServer(seed)
	defer srv.Close()
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	in := &platformlife.Installation{Name: "lab", ServiceID: "svc-pve"}
	if err := store.Create(ctx, in); err != nil {
		t.Fatal(err)
	}
	run, err := store.StartRun(ctx, jobs, in.ID, platformlife.RunApply, "admin-sub", "", "", "", platformlife.SeedBackup{}, platformlife.RollRead{}, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(state string) {
		t.Helper()
		if err := store.Mutate(ctx, run.ID, func(r *platformlife.Run, in *platformlife.Installation, sec *platformlife.Secrets) error {
			r.State = state
			if in.Status.Seed == nil {
				in.Status.Seed = &platformlife.SeedStatus{VMID: 120, APIServer: srv.URL, CACert: ca, TokenSecret: first}
				sec.SeedKubeconfig = &platformlife.SeedKubeconfig{Server: srv.URL, CA: ca, Token: seedToken(first)}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	works := func() {
		t.Helper()
		got, err := store.Get(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		sec, err := store.Secrets(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		seed.mu.Lock()
		defer seed.mu.Unlock()
		if name := got.Status.Seed.TokenSecret; len(seed.secrets) != 1 || seed.secrets[name] == "" || sec.SeedKubeconfig.Token != seedToken(name) {
			t.Fatalf("the record names %s, the seed has %v", name, seed.secrets)
		}
	}
	mutate(platformlife.RunRunning)
	if _, err := store.RotateSeed(ctx, in.ID); !errors.Is(err, platformlife.ErrRunActive) {
		t.Fatalf("a rotation during a run: %v", err)
	}
	mutate(platformlife.RunSucceeded)

	// The second call comes while the first waits for its token.
	var second error
	seed.onMade = func() { _, second = stores[1].RotateSeed(ctx, in.ID) }
	if before, err := store.RotateSeed(ctx, in.ID); err != nil || before.Status.Seed.TokenSecret != first {
		t.Fatalf("the first call: %v", err)
	}
	if !errors.Is(second, platformlife.ErrSeedRotating) || seed.made != 1 {
		t.Fatalf("the second call: %v, %d Secrets made", second, seed.made)
	}
	works()

	for round := range 25 {
		errs := make([]error, 4)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() { _, errs[i] = stores[i%2].RotateSeed(ctx, in.ID) })
		}
		wg.Wait()
		done := 0
		for _, err := range errs {
			if err == nil {
				done++
			} else if !errors.Is(err, platformlife.ErrSeedRotating) {
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if done == 0 {
			t.Fatalf("round %d: no call went through", round)
		}
		works()
	}

	seed.onMade = func() { mutate(platformlife.RunSucceeded) }
	if _, err := store.RotateSeed(ctx, in.ID); !errors.Is(err, platformlife.ErrRevConflict) {
		t.Fatalf("a run came and went: %v", err)
	}
	works()
	if _, err := store.RotateSeed(ctx, "nobody"); !errors.Is(err, platformlife.ErrNotFound) {
		t.Fatalf("no installation: %v", err)
	}
}
