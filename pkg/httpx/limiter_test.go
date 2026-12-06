package httpx

import "testing"

func TestLimiter(t *testing.T) {
	l := NewLimiter(2)
	if !l.Allow("a") || !l.Allow("a") || l.Allow("a") {
		t.Fatal("limit not applied")
	}
	if !l.Allow("b") {
		t.Fatal("keys must be independent")
	}
}
