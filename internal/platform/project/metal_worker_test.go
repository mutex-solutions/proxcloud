package project

import (
	"fmt"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"testing"
)

func TestMetalWorkerNetwork(t *testing.T) {
	for _, name := range []string{"match", "foreign pool", "other registration", "other subnet", "other gateway", "other VNet", "other project", "worker has metal address", "missing allocation", "repeated worker", "wrong cluster owner"} {
		t.Run(name, func(t *testing.T) {
			b := metal.NetworkBinding{NetworkRequest: metal.NetworkRequest{ServiceID: "svc", ProjectID: "p", VNet: "v", IP: "10.8.0.5", CIDR: "10.8.0.0/24"}, Gateway: "10.8.0.1"}
			c := metal.WorkerCandidate{Site: "s", Binding: b}
			var rows []PublicIP
			for i := 0; i < 24; i++ {
				rows = append(rows, PublicIP{ServiceID: "svc", ProjectID: "p", NetworkID: "v", IP: fmt.Sprintf("10.8.0.%d", 240-i), ServerID: kamajiReservation("c"), NIC: ReservedNIC, Prefix: 24})
			}
			s := kamaji.WorkerSnapshot{Pool: "pc-p", ComputeID: "svc", Region: "s", Bridge: "v", Gateway: b.Gateway, Prefix: 24, Workers: kamajiWorkerPart(rows)}
			switch name {
			case "foreign pool":
				s.Pool = "other"
			case "other registration":
				s.ComputeID = "other"
			case "other subnet":
				s.Prefix = 25
			case "other gateway":
				s.Gateway = "10.8.0.2"
			case "other VNet":
				rows[0].NetworkID = "other"
			case "other project":
				rows[0].ProjectID = "other"
			case "worker has metal address":
				s.Workers[0] = b.IP
			case "missing allocation":
				rows = rows[1:]
			case "repeated worker":
				s.Workers[0] = s.Workers[1]
			case "wrong cluster owner":
				rows[1].ServerID = "k8s:x"
			}
			if workerNetworkMatches(c, "c", "pc-p", s, rows) != (name == "match") {
				t.Fatal("incorrect match")
			}
		})
	}
}
