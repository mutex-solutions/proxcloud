package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type historyTransport func(*http.Request) (*http.Response, error)

func (f historyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVaultVersionVisibilityWire(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		calls := 0
		op, stamp := "undelete", ""
		if deleted {
			op, stamp = "delete", "2026-12-30T12:00:00Z"
		}
		transport := historyTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Header.Get("X-Vault-Token") != "fixture-child" || r.Header.Get("X-Vault-Namespace") != "fixture-scope" {
				t.Fatal("lost child scope")
			}
			var body string
			switch calls {
			case 1:
				if r.Method != "POST" || r.URL.RequestURI() != "/v1/secret/"+op+"/shop/db" {
					t.Fatal("wrong version operation")
				}
				b, _ := io.ReadAll(r.Body)
				r.Body.Close()
				if string(b) != `{"versions":[3]}` {
					t.Fatal("not exactly one version")
				}
			case 2:
				if r.Method != "GET" || r.URL.RequestURI() != "/v1/secret/metadata/shop/db" {
					t.Fatal("expected metadata-only readback")
				}
				body = `{"data":{"current_version":3,"versions":{"3":{"destroyed":false,"deletion_time":"` + stamp + `"}}}}`
			default:
				t.Fatal("unexpected retry")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		c := &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}
		n := Namespace{client: c, path: "fixture-scope"}
		if err := n.SetDeleted(t.Context(), "fixture-child", "shop/db", 3, deleted); err != nil || calls != 2 {
			t.Fatal("version visibility not verified")
		}
	}
}

func TestVaultHistoryProjection(t *testing.T) {
	const good = `{"data":{"current_version":5,"created_time":"2025-01-01T00:00:00Z","custom_metadata":{"name":"private","pc_item":"1234567890abcdef12345678"},"versions":{"5":{"destroyed":false,"deletion_time":""},"4":{"destroyed":false,"deletion_time":"2026-01-01T12:00:01Z"},"3":{"destroyed":true,"deletion_time":""}}}}`
	for _, in := range []string{good, strings.Replace(good, `"4"`, `"1"`, 1), strings.Replace(good, `false`, `null`, 1), strings.Replace(good, "2026-01-01T12:00:01Z", "invalid", 1)} {
		var r historyResponse
		if err := json.Unmarshal([]byte(in), &r); err != nil {
			t.Fatal(err)
		}
		h, err := r.history()
		if in != good {
			if err != ErrUnavailable {
				t.Fatal("incomplete history accepted")
			}
			continue
		}
		b, _ := json.Marshal(h)
		if err != nil || h.Current != 5 || len(h.Versions) != 3 || h.Versions[0].Deleted || !h.Versions[1].Deleted || !h.Versions[2].Destroyed || strings.Contains(string(b), "private") || strings.Contains(string(b), "1234567890abcdef") ||
			h.ItemID != "1234567890abcdef12345678" || h.CreatedAt.Year() != 2025 {
			t.Fatal("unexpected version projection")
		}
	}
}

func TestVaultStampItemWire(t *testing.T) {
	const item = "1234567890abcdef12345678"
	transport := historyTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.RequestURI() != "/v1/secret/metadata/shop/db" || r.Header.Get("X-Vault-Namespace") != "child" {
			t.Fatal("wrong stamp operation")
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || string(body["custom_metadata"]) != `{"pc_item":"`+item+`"}` {
			t.Fatal("stamp changed fields beyond the item ID")
		}
		r.Body.Close()
		status := http.StatusForbidden
		if r.Header.Get("X-Vault-Token") == "service" {
			status = http.StatusNoContent
		}
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})
	n := Namespace{path: "child", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}}
	if err := n.StampItem(t.Context(), "service", "shop/db", item); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"console", "native"} {
		if err := n.StampItem(t.Context(), token, "shop/db", item); err != ErrDenied {
			t.Fatal("stamp did not preserve the permission boundary")
		}
	}
}

func TestVaultItemAbsenceProof(t *testing.T) {
	for _, body := range []string{`{"errors":[]}`, "", `{"errors":["unsupported path"]}`} {
		transport := historyTransport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		n := Namespace{path: "child", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}}
		want := ErrUnavailable
		if body == `{"errors":[]}` {
			want = ErrNotFound
		}
		if _, err := n.History(t.Context(), "service", "shop/db"); err != want {
			t.Fatalf("unexpected KV absence proof: %v", err)
		}
		if _, err := n.Key(t.Context(), "service", "demo"); err != want {
			t.Fatalf("unexpected Transit absence proof: %v", err)
		}
	}
}

func TestVaultDestroyOnlySelectedVersion(t *testing.T) {
	const id = "1234567890abcdef12345678"
	created := time.Date(2026, 1, 1, 0, 0, 0, 17, time.UTC)
	destroyed, writes := false, 0
	transport := historyTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Vault-Namespace") != "child" || r.Header.Get("X-Vault-Token") != "admin" {
			t.Fatal("wrong destroy scope")
		}
		status, body := 200, ""
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /v1/secret/metadata/shop/db":
			body = fmt.Sprintf(`{"data":{"current_version":2,"created_time":%q,"custom_metadata":{"pc_item":%q},"versions":{"2":{"destroyed":false,"deletion_time":""},"1":{"destroyed":%t,"deletion_time":""}}}}`, created.Format(time.RFC3339Nano), id, destroyed)
		case "POST /v1/secret/destroy/shop/db":
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if string(b) != `{"versions":[1]}` {
				t.Fatal("not one version")
			}
			writes++
			// First response claims success but the readback does not.
			destroyed = writes == 2
			status = 204
		case "GET /v1/secret/data/shop/db?version=1", "POST /v1/secret/undelete/shop/db":
			if !destroyed {
				t.Fatal("unexpected data request")
			}
			status = 404
		case "GET /v1/secret/data/shop/db?version=2":
			body = `{"data":{"data":{"key":"value"},"metadata":{"version":2}}}`
		default:
			t.Fatal("unexpected destroy request")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	n := Namespace{path: "child", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}}
	ctx := t.Context()
	if err := n.Destroy(ctx, "admin", "shop/db", 1, id, created.Add(time.Nanosecond)); err != ErrIdentity || writes != 0 {
		t.Fatal("destroyed an unmatched item")
	}
	if err := n.Destroy(ctx, "admin", "shop/db", 1, id, created); err != ErrConflict || writes != 1 {
		t.Fatal("accepted unverified destruction")
	}
	for range 2 {
		if err := n.Destroy(ctx, "admin", "shop/db", 1, id, created); err != nil || writes != 2 {
			t.Fatal("destroy did not settle exactly once")
		}
	}
	if _, err := n.Read(ctx, "admin", "shop/db", 1); err != ErrNotFound {
		t.Fatal("destroyed version was readable")
	}
	if _, err := n.Restore(ctx, "admin", "shop/db", 1, 2); err != ErrNotFound {
		t.Fatal("destroyed version was restorable")
	}
	if err := n.SetDeleted(ctx, "admin", "shop/db", 1, false); err != ErrNotFound {
		t.Fatal("destroyed version could be undeleted")
	}
	if _, err := n.Read(ctx, "admin", "shop/db", 2); err != nil {
		t.Fatal("other version was lost")
	}
}

func TestVaultForgetRequiresIdentityAndConfirmedAbsence(t *testing.T) {
	const id = "1234567890abcdef12345678"
	created := time.Date(2026, 1, 1, 0, 0, 0, 17, time.UTC)
	item, absence, deletes := id, "", 0
	transport := historyTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Vault-Namespace") != "child" || r.URL.RequestURI() != "/v1/secret/metadata/shop/db" {
			t.Fatal("wrong metadata delete scope")
		}
		status, body := 200, ""
		switch {
		case r.Method == "GET" && item != "":
			body = fmt.Sprintf(`{"data":{"current_version":1,"created_time":%q,"custom_metadata":{"pc_item":%q},"versions":{"1":{"destroyed":false,"deletion_time":""}}}}`, created.Format(time.RFC3339Nano), item)
		case r.Method == "GET":
			status, body = 404, absence
		case r.Method == "DELETE" && r.Header.Get("X-Vault-Token") == "service":
			deletes++
			status, item = 204, ""
		case r.Method == "DELETE":
			status = 403
		default:
			t.Fatal("unexpected forget method")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	n := Namespace{path: "child", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}}
	ctx := t.Context()
	if err := n.ForgetItem(ctx, "console", "shop/db", id, created); err != ErrDenied || deletes != 0 {
		t.Fatal("console deleted metadata")
	}
	if err := n.ForgetItem(ctx, "service", "shop/db", id, created); err != ErrUnavailable || deletes != 1 {
		t.Fatal("accepted an unverified 404 after delete")
	}
	absence = `{"errors":[]}`
	if err := n.ForgetItem(ctx, "service", "shop/db", id, created); err != nil || deletes != 1 {
		t.Fatal("retry did not settle without a second delete")
	}
	item = strings.Repeat("a", 24)
	if err := n.ForgetItem(ctx, "service", "shop/db", id, created); err != ErrIdentity || deletes != 1 {
		t.Fatal("old receipt could delete replacement")
	}
}
