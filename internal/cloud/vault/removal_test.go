package vault

import (
	"fmt"
	"testing"
	"time"
)

func TestDeleteNamespace(t *testing.T) {
	old := namespaceGonePoll
	namespaceGonePoll = time.Millisecond
	t.Cleanup(func() { namespaceGonePoll = old })
	i, err := NewIntent(project, "vault-service")
	if err != nil {
		t.Fatal(err)
	}
	b := Binding{Intent: i, ID: "child"}
	path := "sys/namespaces/" + i.Path
	read := func(id string, tainted bool, service string) exchange {
		return exchange{"GET", path, "parent", "", 200, fmt.Sprintf(`{"data":{"id":%q,"path":%q,"tainted":%v,"custom_metadata":{"pc_project":%q,"pc_service":%q}}}`,
			id, i.Path+"/", tainted, project, service)}
	}
	drop := func(status int) exchange { return exchange{"DELETE", path, "parent", "", status, `{"errors":[]}`} }
	absent := exchange{"GET", path, "parent", "", 404, `{"errors":[]}`}
	ours, going := read("child", false, "vault-service"), read("child", true, "vault-service")
	for name, tc := range map[string]struct {
		calls []exchange
		gone  bool
		err   error
	}{
		"deleted":              {[]exchange{ours, drop(200), going, absent}, true, nil},
		"already absent":       {[]exchange{absent}, true, nil},
		"answer lost":          {[]exchange{ours, drop(502), absent}, true, nil},
		"deletion resumed":     {[]exchange{going, drop(200), absent}, true, nil},
		"still there":          {[]exchange{ours, drop(200), going, going, going, going, going}, false, nil},
		"another ID":           {[]exchange{read("other", false, "vault-service")}, false, ErrIdentity},
		"another owner":        {[]exchange{read("child", false, "other")}, false, ErrIdentity},
		"replaced meanwhile":   {[]exchange{ours, drop(200), read("other", false, "vault-service")}, false, ErrIdentity},
		"child namespaces":     {[]exchange{ours, drop(400)}, false, ErrInvalid},
		"edge without a route": {[]exchange{ours, drop(404)}, false, ErrUnavailable},
		"no right":             {[]exchange{ours, drop(403)}, false, ErrDenied},
	} {
		t.Run(name, func(t *testing.T) {
			if gone, err := script(t, "", tc.calls...).DeleteNamespace(t.Context(), "parent", b); gone != tc.gone || err != tc.err {
				t.Fatalf("gone %v, err %v", gone, err)
			}
		})
	}
	if _, err := new(Client).DeleteNamespace(t.Context(), "parent", Binding{Intent: i}); err != ErrInvalid {
		t.Fatal("a namespace without a recorded ID", err)
	}
}
