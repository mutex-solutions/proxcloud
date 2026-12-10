//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// A volume's attach and a volume created on a server name the server in the request: the row's id, or the VM number.
// A server the project cannot use gets one answer, whether another project has it or nobody does
// (docs/cloud-integration.md, "Volumes"). A server of the project that cannot take the volume keeps its own answer,
// and one that can takes it.
func TestAttachAnswersTheSameForAServerOutsideTheProject(t *testing.T) {
	ctx := context.Background()
	const vol = "local-zfs:vm-101-disk-1"

	// Server 103 has a disk in every slot a volume can take.
	full := map[string]string{"scsi0": "local-zfs:vm-103-disk-0,size=10G"}
	for i := 1; i < 30; i++ {
		full["scsi"+strconv.Itoa(i)] = fmt.Sprintf("local-zfs:vm-103-disk-%d,size=1G", i)
	}
	repo, ids, send := rowsSite(t, &rowsPVE{foreign: 900}, map[int]map[string]string{
		101: {"scsi0": "local-zfs:vm-101-disk-0,size=10G", "unused0": vol + ",size=5G"},
		102: {"scsi0": "local-zfs:vm-102-disk-0,size=10G"},
		103: full,
	})
	// VM 900 as the row of another project's server.
	theirs, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p2", Region: "r", Type: cloud.TypeServer,
		ExternalID: "900", Data: map[string]any{"server": map[string]any{"name": "srv900"}}})
	if err != nil {
		t.Fatal(err)
	}
	own, foreign := ids["102"], theirs.ID
	// post answers the status and the body of a request of the project's owner; serverID fills the body's %s.
	post := func(path, body, serverID string) (int, string) { return send(path, fmt.Sprintf(body, serverID)) }
	const action, attach = "/cloud/%s/action", `{"action":"ATTACH","data":{"serverId":"%s"}}`

	const notFound = `{"errors":{"code":404,"message":"Server not found"}}`
	for _, rq := range []struct{ name, path, body string }{
		{"attach", fmt.Sprintf(action, ids[vol]), attach},
		{"create on a server", "/cloud", `{"type":"VOLUME","data":{"sizeGiB":1,"serverId":"%s"}}`},
	} {
		for _, tt := range []struct{ name, serverID string }{
			{"another project's server, by its VM number", "900"},
			{"another project's server, by its row", foreign},
			{"a VM number that is not there", "999"},
			{"a row that is not there", "no-such-server"},
		} {
			t.Run(rq.name+": "+tt.name, func(t *testing.T) {
				if code, body := post(rq.path, rq.body, tt.serverID); code != http.StatusNotFound || body != notFound {
					t.Fatalf("answer = %d %s, want 404 %s", code, body, notFound)
				}
			})
		}
	}
	t.Run("attach: a server of the project with no free slot keeps its answer", func(t *testing.T) {
		if code, body := post(fmt.Sprintf(action, ids[vol]), attach, "103"); code != http.StatusConflict || !strings.Contains(body, "has no free disk slot") {
			t.Fatalf("answer = %d %s, want 409 and that the server has no free disk slot", code, body)
		}
	})
	// Last: the refusals above left the volume where it was, and free to move.
	t.Run("attach: a server of the project takes the volume", func(t *testing.T) {
		if code, body := post(fmt.Sprintf(action, ids[vol]), attach, own); code != http.StatusOK {
			t.Fatalf("answer = %d %s, want 200", code, body)
		}
		const moved = "local-zfs:vm-102-disk-1"
		if row, err := repo.FindByID(ctx, ids[vol]); err != nil || row == nil || row.ExternalID != moved {
			t.Fatalf("the volume's row: %+v, %v, want it on %s", row, err, moved)
		}
	})
}
