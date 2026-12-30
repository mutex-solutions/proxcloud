package vault

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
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
	const good = `{"data":{"current_version":5,"custom_metadata":{"name":"private"},"versions":{"5":{"destroyed":false,"deletion_time":""},"4":{"destroyed":false,"deletion_time":"2026-01-01T12:00:01Z"},"3":{"destroyed":true,"deletion_time":""}}}}`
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
		if err != nil || h.Current != 5 || len(h.Versions) != 3 || h.Versions[0].Deleted || !h.Versions[1].Deleted || !h.Versions[2].Destroyed || strings.Contains(string(b), "private") {
			t.Fatal("unexpected version projection")
		}
	}
}
