package httpx

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecodeRefusesABodyItCannotRead(t *testing.T) {
	for _, c := range []struct {
		body               string
		required, optional bool
	}{
		{`{"name":"a"}`, true, true},
		{`{}`, true, true},
		{``, false, true},
		{`{"name":`, false, false},
		{`[]`, false, false},
		{`{"name":123}`, false, false},
		{`{"name":["a"]}`, false, false},
	} {
		for kind, f := range map[string]struct {
			decode func(http.ResponseWriter, *http.Request, any) bool
			want   bool
		}{"Decode": {Decode, c.required}, "DecodeOptional": {DecodeOptional, c.optional}} {
			var v struct {
				Name string `json:"name"`
			}
			w := httptest.NewRecorder()
			got := f.decode(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body)), &v)
			if got != f.want || (!got && w.Code != http.StatusBadRequest) || (got && w.Body.Len() != 0) {
				t.Errorf("%s %q = %v (HTTP %d %s), want %v", kind, c.body, got, w.Code, w.Body, f.want)
			}
		}
	}
}

func TestName(t *testing.T) {
	for in, want := range map[string]string{
		"a": "a", "  Shop 1 ": "Shop 1", "Cửa hàng": "Cửa hàng", strings.Repeat("ử", 255): strings.Repeat("ử", 255),
		"<b>x</b>": "<b>x</b>",
		// Refused:
		"": "", " \t ": "", "a\x00b": "", "a\nb": "", "a\x7f": "", "a\u2028b": "", strings.Repeat("x", 256): "",
	} {
		got, err := Name(in)
		var he *HTTPError
		if got != want || (want == "") != (errors.As(err, &he) && he.Status == http.StatusBadRequest) {
			t.Errorf("Name(%.20q) = %.20q, %v, want %.20q", in, got, err, want)
		}
	}
}

type sqlError string

func (e sqlError) Error() string    { return "ERROR (SQLSTATE " + string(e) + ")" }
func (e sqlError) SQLState() string { return string(e) }

// A text PostgreSQL cannot store is the request's fault, whichever way the error is answered.
func TestTextThatCannotBeStoredIsABadRequest(t *testing.T) {
	for code, want := range map[string][2]int{"22021": {400, 400}, "22P05": {400, 400}, "57P01": {500, 503}} {
		err := fmt.Errorf("save: %w", sqlError(code))
		for i, answered := range []error{err, AccessUnchecked(err)} {
			w := httptest.NewRecorder()
			WriteError(w, answered)
			if w.Code != want[i] {
				t.Errorf("SQLSTATE %s, way %d: HTTP %d, want %d", code, i, w.Code, want[i])
			}
		}
	}
	own := NewError(http.StatusConflict, http.StatusConflict, "taken").WithCause(sqlError("22021"))
	if w := httptest.NewRecorder(); !WriteError(w, own) || w.Code != http.StatusConflict {
		t.Errorf("an error with its own answer: HTTP %d, want 409", w.Code)
	}
}
