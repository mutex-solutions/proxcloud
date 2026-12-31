package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Decode reads the JSON body of r into v. A body that is empty, no JSON or of another shape answers 400 and returns
// false: the caller must stop, since v may hold a part of it.
func Decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decoded(w, json.NewDecoder(r.Body).Decode(v))
}

// DecodeOptional is Decode for a request whose every field may be left out: no body at all leaves v as it is.
func DecodeOptional(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(r.Body).Decode(v)
	return errors.Is(err, io.EOF) || decoded(w, err)
}

func decoded(w http.ResponseWriter, err error) bool {
	return err == nil || !WriteError(w, BadRequest("Invalid request body"))
}

// maxName is the longest name Name takes, in characters.
const maxName = 255

// Name reads the name a person gives a project, an organization or themselves: without the spaces around it, one line of
// 1 to maxName characters, no control characters. Anything else is a 400.
func Name(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxName || strings.ContainsFunc(name, unicode.IsControl) ||
		strings.ContainsAny(name, "\u2028\u2029") {
		return "", BadRequest(fmt.Sprintf("The name must be one line of 1 to %d characters, without control characters", maxName))
	}
	return name, nil
}
