//go:build integration

package platformlife

import (
	"context"
	"crypto/x509"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// An upload checked against the saved public domain waits for the installation's lock while another replica changes the
// domain and stores its certificate, or takes the address away with its certificate: the upload then stores nothing.
func TestPublicCertificateDomainChangesDuringUpload(t *testing.T) {
	ctx := t.Context()
	db := vaultTestDB(t)
	s := NewStore(db, textcrypt.New("test-key-0123456789abcdef0123456789"))
	s.Keys = testCertKeys(t)
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	in := validInstallation(t)
	in.Spec.Sandbox = withFunctions(sharedSandbox(), portalURL)
	address := netip.MustParseAddr(in.Spec.Sandbox.ProxyAddress).Next().String()
	in.Spec.Sandbox.Functions.PublicEdge = &sandbox.FunctionPublicEdge{Domain: "a.example.org", Address: address}
	if err := s.Create(ctx, in); err != nil {
		t.Fatal(err)
	}
	ca := newTestIssuer(t)
	publicRoots = x509.NewCertPool()
	publicRoots.AddCert(ca.cert)
	t.Cleanup(func() { publicRoots = nil })
	save := func(ctx context.Context, domain string) (*OperatorCertificate, error) {
		chain, key := ca.issue(t, []string{"*." + domain}, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), false)
		return s.SaveCertificate(ctx, in.ID, CertFunctionsPublic, domain, chain, key, "test")
	}
	if _, err := save(ctx, "a.example.org"); err != nil {
		t.Fatalf("an upload for the saved domain: %v", err)
	}
	// during runs change under the lock while an upload for domain waits for it, and answers that upload's error.
	during := func(domain string, change func(ctx context.Context) error) error {
		t.Helper()
		done := make(chan error, 1)
		if err := db.WithTx(ctx, func(tc context.Context) error {
			if err := db.LockXact(tc, "platform-run:"+in.ID); err != nil {
				return err
			}
			go func() { _, err := save(ctx, domain); done <- err }()
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				var waiting int
				if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted`).Scan(&waiting); err != nil {
					return err
				} else if waiting > 0 {
					return change(tc)
				} else if time.Now().After(deadline) {
					return errors.New("the upload did not wait for the lock")
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		return <-done
	}
	setEdge := func(ctx context.Context, edge *sandbox.FunctionPublicEdge) error {
		cur, err := s.Get(ctx, in.ID)
		if err != nil {
			return err
		}
		_, _, err = s.Update(ctx, in.ID, cur.Rev, false, func(old Installation) (*Installation, error) {
			sb, fn := *old.Spec.Sandbox, *old.Spec.Sandbox.Functions
			fn.PublicEdge, sb.Functions, old.Spec.Sandbox = edge, &fn, &sb
			return &old, nil
		})
		return err
	}

	var next *OperatorCertificate
	err := during("a.example.org", func(ctx context.Context) (err error) {
		if err = setEdge(ctx, &sandbox.FunctionPublicEdge{Domain: "b.example.org", Address: address}); err == nil {
			next, err = save(ctx, "b.example.org")
		}
		return err
	})
	if !errors.Is(err, ErrCertificateDomain) {
		t.Fatalf("an upload for the domain before: %v", err)
	}
	if sec, err := s.Secrets(ctx, in.ID); err != nil || sec.CertificateOf(CertFunctionsPublic) == nil || sec.CertificateOf(CertFunctionsPublic).Fingerprint != next.Fingerprint {
		t.Fatalf("the new domain's certificate did not stay: %v", err)
	}

	err = during("b.example.org", func(ctx context.Context) error {
		if err := setEdge(ctx, nil); err != nil {
			return err
		}
		sec, err := s.Secrets(ctx, in.ID)
		if err != nil {
			return err
		}
		delete(sec.Certificates, CertFunctionsPublic) // as the run that takes the edge away
		return s.secrets().Upsert(ctx, in.ID, s.seal(*sec, s.enc.Encrypt))
	})
	if !errors.Is(err, ErrCertificateDomain) {
		t.Fatalf("an upload after the address was taken away: %v", err)
	}
	if sec, err := s.Secrets(ctx, in.ID); err != nil || sec.CertificateOf(CertFunctionsPublic) != nil {
		t.Fatalf("the removed certificate came back: %v", err)
	}
}
