package project

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

func TestVaultAppExpiryWindows(t *testing.T) {
	v, g, owner, f := runtimeFixture()
	if _, err := resolveVaultBinding(t.Context(), g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	scope, quota, err := v.appScope(t.Context(), g.target, owner.Organization, &g.in)
	if err != nil {
		t.Fatal(err)
	}
	p := &Project{ID: vaultProjectID}
	now := time.Date(2027, 1, 1, 12, 34, 56, 789, time.FixedZone("local", 7*3600))
	l := vaultLogin{ID: vaultRandomID(), Scope: scope, Epoch: appEpoch(p), Item: quota.Secrets["orders/db"].ID, Path: "orders/db", Name: "orders", Credential: vaultRandomID(), State: loginActive, Role: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", Accessor: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb", Days: 90}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		left time.Duration
		want int
	}{
		{14*day + time.Nanosecond, 0}, {14 * day, 14}, {day + time.Nanosecond, 14}, {day, 1}, {time.Nanosecond, 1}, {0, 0}, {-time.Nanosecond, 0},
	} {
		l.Expires = now.Add(tc.left).UTC()
		got := l.listView(scope, quota, l.Epoch, now, false)
		if got.ExpiryWarningDays != tc.want || got != l.listView(scope, quota, l.Epoch, now, false) {
			t.Errorf("remaining %v: got %d, want %d", tc.left, got.ExpiryWarningDays, tc.want)
		}
		if (got.State == "expired") != (tc.left <= 0) {
			t.Error("expiry boundary disagrees with grant state")
		}
		// The warning and generated policy are safe metadata. No notification
		// text, upstream identifiers or new credential fields.
		b, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var data map[string]any
		if json.Unmarshal(b, &data) != nil {
			t.Fatal("bad projection")
		}
		value, exists := data["expiryWarningDays"]
		if exists != (tc.want != 0) || exists && value != float64(tc.want) {
			t.Fatal("unexpected warning field")
		}
		delete(data, "expiryWarningDays")
		if len(data) != 6 || data["name"] != l.Name || data["path"] != l.Path || data["id"] != l.ID || data["expiresAt"] == nil || data["state"] != got.State || data["policy"] != l.Grant.ACL(l.Path) {
			t.Fatal("login projection widened")
		}
	}
	l.Expires = now.Add(day)
	for _, mutate := range []func(*vaultLogin){
		func(l *vaultLogin) { l.State = loginBlocked }, func(l *vaultLogin) { l.State = loginRevoked }, func(l *vaultLogin) { l.State = loginPending }, func(l *vaultLogin) { l.State = loginAuthorized },
		func(l *vaultLogin) { l.Scope.Owner.Organization = "another" }, func(l *vaultLogin) { l.Scope.Namespace.ID = "other" }, func(l *vaultLogin) { l.Item = vaultRandomID() }, func(l *vaultLogin) { l.Credential = "" }, func(l *vaultLogin) { l.Accessor = "" },
	} {
		changed := l
		mutate(&changed)
		if changed.listView(scope, quota, l.Epoch, now, false).ExpiryWarningDays != 0 {
			t.Error("stale or unusable grant carried a warning")
		}
	}
	p.VaultTransferID = "another"
	if got := l.listView(scope, quota, appEpoch(p), now, false); got.State != loginBlocked || got.ExpiryWarningDays != 0 {
		t.Error("transfer retained warning")
	}
	quota.Secrets[l.Path] = vaultSlot{ID: l.Item, Pending: true}
	if l.listView(scope, quota, l.Epoch, now, false).ExpiryWarningDays != 0 {
		t.Error("pending item carried a warning")
	}
	f.Patterns = []string{rbac.VaultRead}
	if vaultRights(f, vaultAppList) == nil {
		t.Error("reader saw admin login list")
	}
}
