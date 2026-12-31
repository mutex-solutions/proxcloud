package vault

import (
	"context"
	"net/http"
	"time"
)

var namespaceGonePoll = time.Second // tests shorten it

// FindNamespace looks up the namespace of a saved creation intent and changes nothing.
func (c *Client) FindNamespace(ctx context.Context, provisioner string, intent Intent) (Binding, error) {
	if !intent.Valid() {
		return Binding{}, ErrInvalid
	}
	return c.lookup(ctx, provisioner, intent)
}

// DeleteNamespace deletes the namespace of one recorded binding and reports
// whether it is gone. OpenBao deletes in the background: false without an error
// means ask again. The caller has recorded the deletion before the first call,
// so an absent namespace is the end of it. The ID and the ownership metadata
// must match before every DELETE. OpenBao refuses a namespace that has child
// namespaces, and nothing here forces it.
func (c *Client) DeleteNamespace(ctx context.Context, provisioner string, b Binding) (bool, error) {
	if !b.Valid() {
		return false, ErrInvalid
	}
	for try := range 6 {
		if try > 1 {
			select {
			case <-ctx.Done():
				return false, ErrUnavailable
			case <-time.After(namespaceGonePoll):
			}
		}
		var result namespaceResponse
		err := c.call(ctx, http.MethodGet, "sys/namespaces/"+b.Path, "", provisioner, nil, &result)
		if err == ErrNotFound {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		// A namespace that is being deleted is tainted. It has to be ours all the same.
		result.Tainted = false
		if result.Data != nil {
			result.Data.Tainted = false
		}
		if got, err := result.binding(b.Intent); err != nil || got != b {
			return false, ErrIdentity
		}
		if try > 0 {
			continue
		}
		// Sent again to a tainted one too: OpenBao then goes on with a deletion that a
		// restart interrupted. Without an answer the next read tells.
		switch err := c.call(ctx, http.MethodDelete, "sys/namespaces/"+b.Path, "", provisioner, nil, nil); err {
		case nil, ErrUnavailable:
		case ErrNotFound: // the edge answers this for a route it does not have
			return false, ErrUnavailable
		default:
			return false, err
		}
	}
	return false, nil
}
