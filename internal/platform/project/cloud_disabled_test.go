package project

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestRequireOfferOnADisabledProvider(t *testing.T) {
	es := &externalservice.ExternalService{Status: externalservice.StatusDisabled, Config: map[string]any{"provider": "proxmox"}}
	for kind, service := range createOffer {
		if err := requireOffer(es, service); err != errLocationOff {
			t.Errorf("%s: %v", kind, err)
		}
	}
	if err := requireOffer(es, ""); err != errLocationOff {
		t.Errorf("a type with no switch: %v", err)
	}
	es.Status = externalservice.StatusPrivate
	if err := requireOffer(es, ""); err != nil {
		t.Errorf("PRIVATE: %v", err)
	}
}

func TestOrdersMore(t *testing.T) {
	for _, c := range []struct {
		kind, action string
		data         map[string]any
		want         bool
	}{
		{cloud.TypeServer, "CREATE_SNAPSHOT", nil, true},
		{cloud.TypeServer, "CREATE_BACKUP", nil, true},
		{cloud.TypeServer, "ATTACH_PUBLIC_NETWORK", nil, true},
		{cloud.TypeServer, "INVOKEACTION", map[string]any{"action": "create_snapshot"}, true},
		{cloud.TypeServer, "INVOKEACTION", map[string]any{"action": "STOP"}, false},
		{cloud.TypeServer, "STOP", nil, false},
		{cloud.TypeServer, "DELETE_SNAPSHOT", nil, false},
		{cloud.TypeServer, "DETACH_PUBLIC_NETWORK", nil, false},
		{cloud.TypeVolume, "RETYPE", nil, true},
		{cloud.TypeVolume, "DETACH", nil, false},
		{cloud.TypeNetwork, "ADD_SUBNET", nil, true},
		{cloud.TypeShare, "EXTEND", nil, true},
		{cloud.TypeKubernetesCluster, "SET_HA", nil, true},
		{cloud.TypeKubernetesCluster, "UPGRADE", nil, false},
		{cloud.TypeBucket, "GET_SETTINGS", nil, false},
	} {
		if got := ordersMore(c.kind, c.action, c.data); got != c.want {
			t.Errorf("%s %s %v: %t, want %t", c.kind, c.action, c.data, got, c.want)
		}
	}
}

// The fixture runs 3 instances of 2 CPU and 4 GiB; its row says 1 instance, which must not be asked.
func TestDatabaseActionsOnADisabledProvider(t *testing.T) {
	for _, c := range []struct {
		action  string
		data    map[string]any
		refused bool
	}{
		{"RESIZE", map[string]any{"cpu": float64(4), "memoryGiB": float64(4)}, true},
		{"RESIZE", map[string]any{"cpu": float64(1), "memoryGiB": float64(8)}, true},
		{"RESIZE", map[string]any{"cpu": float64(1), "memoryGiB": float64(2)}, false},
		{"RESIZE_STORAGE", map[string]any{"storageGiB": float64(40)}, true},
		{"SCALE_REPLICAS", map[string]any{"replicas": float64(5)}, true},
		{"SCALE_REPLICAS", map[string]any{"replicas": float64(2)}, false},
		{"SET_AUTOSCALE", map[string]any{"enabled": true, "maxCpu": float64(4), "maxMemoryGiB": float64(8)}, true},
		{"SET_AUTOSCALE", map[string]any{"enabled": false}, false},
		{"SET_READ_ENDPOINT", map[string]any{"enabled": true}, true},
		{"SET_READ_ENDPOINT", map[string]any{"enabled": false}, false},
	} {
		h, a, p, es, cr := readInvariantFixture(dbaas.EnginePostgreSQL, 3, false)
		es.Status = externalservice.StatusDisabled
		w := callReadInvariantAction(t, h, p, es, cr, c.action, c.data)
		refused := w.Code == http.StatusServiceUnavailable && strings.Contains(w.Body.String(), errLocationOff.Msg)
		if refused != c.refused || refused && a.applies != 0 {
			t.Errorf("%s %v: %d %s, %d applies", c.action, c.data, w.Code, w.Body, a.applies)
		}
	}
}
