package pgdoc

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// An id that PostgreSQL cannot take names no document: "not found", without asking the database (nothing listens here).
func TestGetWithAMalformedIDFindsNothing(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := (&DB{Pool: pool}).C("project")
	for _, id := range []string{"", "abc\x00", "abc\xff"} {
		var out M
		if found, err := s.Get(t.Context(), id, &out); found || err != nil {
			t.Errorf("Get(%q) = %v, %v, want false without an error", id, found, err)
		}
		if found, err := s.GetForUpdate(t.Context(), id, &out); found || err != nil {
			t.Errorf("GetForUpdate(%q) = %v, %v, want false without an error", id, found, err)
		}
		if found, err := s.GetForShare(t.Context(), id, &out); found || err != nil {
			t.Errorf("GetForShare(%q) = %v, %v, want false without an error", id, found, err)
		}
	}
	if _, err := s.Get(t.Context(), "abc", &M{}); err == nil {
		t.Error("a well-formed id must reach the database")
	}
}
