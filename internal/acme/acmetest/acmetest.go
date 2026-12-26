// Package acmetest is what the tests need beside Pebble, Let's Encrypt's test authority.
package acmetest

import (
	"net/http"
	"strings"
	"sync"

	"github.com/letsencrypt/pebble/v2/acme"
	"github.com/letsencrypt/pebble/v2/core"
	pebbledb "github.com/letsencrypt/pebble/v2/db"
)

// EveryProof is front, Pebble's handler over db, made to ask for a proof at every order. Pebble alone goes by a proof that the account
// gave for an earlier order once in a hundred times even with PEBBLE_AUTHZREUSE=0 (it compares rand.Intn(100) > 0), and takes no lower
// value. The order then writes nothing into the DNS, so that a renewal whose write would be refused gets its certificate.
//
// Set PEBBLE_AUTHZREUSE=100 with it: a proof that is missed here then shows in every run.
func EveryProof(front http.Handler, db *pebbledb.MemoryStore) http.Handler {
	var mu sync.Mutex
	var given []*core.Authorization
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/order-plz" {
			front.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, a := range given {
			a.Lock()
			if a.Status == acme.StatusValid { // Pebble finds it by its name, and its own order goes by the status
				a.Identifier.Value = "used"
			}
			a.Unlock()
		}
		front.ServeHTTP(w, r)
		at := w.Header().Get("Location")
		if o := db.GetOrderByID(at[strings.LastIndex(at, "/")+1:]); o != nil {
			o.RLock()
			given = append(given, o.AuthorizationObjects...)
			o.RUnlock()
		}
	})
}
