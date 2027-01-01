package platformlife

import (
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
)

// Effect is what the customers of one service notice of an upgrade.
type Effect struct {
	Service string `json:"service"`
	// Interrupts: the service, or something customers have open through it, stops for a time. They are told first.
	Interrupts bool   `json:"interrupts"`
	What       string `json:"what"`
}

// effects says what customers notice of a move with these rows. The clusters, the databases, load balancers and servers are
// always named; object storage, the registry, Vault and sandboxes when the move touches what this installation runs of them, and what is left to
// do when new clusters start to request CPU. None for a move that replaces machines.
// Its sentences are for the moves the releases make now: TestEffectsKnowEveryMove fails when a release moves another
// component, so that somebody reads them again.
func (in *Installation) effects(changes []PlanChange) []Effect {
	if hasMachines(changes) || len(in.Spec.Clusters) == 0 {
		return nil
	}
	row := func(name string) (PlanChange, bool) {
		i := slices.IndexFunc(changes, func(c PlanChange) bool { return c.Cluster != ClusterSeed && c.Name == name && c.Class == ClassChart })
		if i < 0 {
			return PlanChange{}, false
		}
		return changes[i], true
	}
	moves := func(name string) bool { _, ok := row(name); return ok }
	clusters := Effect{Service: "Kubernetes clusters", What: "No interruption expected: no API server is replaced. Nodes and workloads are not touched."}
	oneMember := false // etcd restarts and nothing takes over
	grows, unread := false, false
	for _, c := range changes {
		if c.Name == etcdMembersRow {
			grows, unread = grows || c.To != "", unread || c.To == ""
		}
	}
	kamajiMove, movesKamaji := row("kamaji")
	switch etcd := moves("kamaji-etcd") || grows; {
	case (etcd || moves(etcdCPU)) && in.Spec.etcdMembers() == 1:
		oneMember = true
		clusters.Interrupts = true
		clusters.What = "The API of every cluster stops for about 10 to 16 seconds while etcd restarts, and that of some for minutes: this platform keeps one member of etcd. " +
			"Nodes and workloads keep running."
	case etcd:
		clusters.What = "No interruption expected, with one control plane replica or three. The API servers are replaced once, and the new ones answer before the old ones stop: on a test " +
			"cluster no request on a new connection failed. A connection that stays open, such as a watch, is closed once and must be made again. In a cluster with one node, webhooks, " +
			"kubectl logs and kubectl exec fail for some seconds. Nodes and workloads keep running."
	case unread && in.Spec.etcdMembers() == etcdThree:
		clusters.What = "No interruption expected. Whether the API servers are replaced is not known, because the platform cluster could not be read: they are, once each, when etcd still has to grow to three members. " +
			"Then a connection that stays open is closed once and must be made again. Read the plan again. Nodes and workloads keep running."
	case movesKamaji && kamajiKeepsTenantPods(kamajiMove.From, kamajiMove.To):
		clusters.What += " Konnectivity agents are not replaced either. Cluster creation, changes, scaling and deletion pause while the Kamaji controller is replaced once."
	case movesKamaji:
		clusters.What = "No interruption of the API expected. In a cluster with one node, webhooks, kubectl logs and kubectl exec fail for some seconds. Nodes and workloads keep running."
	}
	databases := Effect{Service: "Databases", What: "No interruption expected, with one instance or several: no database restarts."}
	if moves("cnpg") {
		databases.What += " On a test cluster no write failed. A backup or a restore that runs meanwhile can fail and must be started again."
	}
	if moves("barman-cloud") {
		databases.Interrupts = true
		databases.What = "Every PostgreSQL and FerretDB database with backups restarts. With one instance it is away until its pod is back; with several it takes no writes for some seconds."
	}
	out := []Effect{clusters, databases, {Service: "Load balancers and servers", What: "Not touched, those of customer clusters included."}}
	if slices.ContainsFunc(changes, func(c PlanChange) bool { return c.Name == "announcers" }) { // the settings change machines in the same run
		out = append(out, Effect{Service: "Addresses of clusters and databases", Interrupts: true, What: "A platform machine that joins during this run, because the settings change or a group autoscales, can answer for " +
			"these addresses: all of them can then fail for some seconds, and an open connection can be cut, with several replicas too."})
	}
	gateway, ok := row(servicesGateway)
	if rolls := ok && rollsGateway(gateway); rolls || moves(storeTmpRow) || moves(storeCountRow) {
		what := "The stores keep running."
		switch {
		case moves(storeTmpRow):
			what = storeRestart
		case moves(storeCountRow):
			what = tenantStoreRestart
		}
		if rolls {
			what += " The two pods of the gateway are replaced one after the other: an upload or a " +
				"download that is still open " + gatewayDrain(gateway.From) + " later is cut and must be repeated, and new requests can fail for some seconds: 1.8 to 17 seconds in upgrades on test sites."
		}
		out = append(out, Effect{Service: "Object storage", Interrupts: true, What: what})
	}
	if registry, ok := row(FeatureRegistry); ok {
		out = append(out, Effect{Service: "Container registry", Interrupts: true, What: registry.Impact})
	}
	if moves(FeatureVault) {
		what := "Applications cannot log in through the workload edge until the voters run the new chart, which the operator starts after the upgrade. "
		if in.Spec.Vault.threeVoters() {
			what += "The voters then restart one at a time, and Vault does not answer for a few seconds."
		} else {
			what += "The one voter then restarts, and Vault does not answer for about a minute."
		}
		out = append(out, Effect{Service: "Vault", Interrupts: true, What: what})
	}
	if st := in.Status.Sandbox; st != nil && in.Spec.sandboxMode() == st.Placement {
		e := Effect{Service: "Sandboxes and functions", What: "Running sandboxes stay."}
		if c, ok := row("sandbox"); ok && rollsSandboxProxy(c) {
			e.Interrupts = true
			e.What += " A connection to a sandbox or a function that is still open two minutes after its proxy was replaced is cut once."
		}
		if moves("cilium") && st.Placement == SandboxShared {
			e.Interrupts = true
			e.What += " DNS lookups fail on a machine while its network agent restarts."
		}
		if oneMember && st.Placement == SandboxSeparate {
			e.Interrupts = true
			e.What += " While etcd restarts none can be started or stopped, and access to them can fail."
		}
		if e.Interrupts {
			out = append(out, e)
		}
	}
	if slices.ContainsFunc(changes, startsControlPlaneCPU) {
		out = append(out, Effect{Service: "Kubernetes clusters, afterwards", What: "Press Bump all on the Kubernetes provider's page soon after the upgrade, at a quiet hour, and tell the owners first: it is each cluster's platform update. " +
			"New clusters request CPU. A cluster that requests none yet can lose its API whenever an API server that requests CPU starts beside it, on test sites for up to 79 seconds. Its platform update gives it the request. " +
			"In a cluster with block volumes it also replaces a storage driver that can format a disk with data."})
	}
	return out
}

// gatewayDrain is how long a pod of the services gateway finishes what it holds when it is replaced. The chart that is
// left decides it: its pods are the ones that stop.
func gatewayDrain(from string) string {
	if versionAtLeast(from, "0.3.3") {
		return "295 seconds"
	}
	return "30 seconds"
}

// startsControlPlaneCPU reports the row of a tenant chart whose control planes request CPU, from one whose do not.
func startsControlPlaneCPU(c PlanChange) bool {
	version := func(chart string) string { // "<repo>/<name>:<version>@<digest>", as Classify writes it
		chart, _, _ = strings.Cut(chart, "@")
		return chart[strings.LastIndex(chart, ":")+1:]
	}
	return c.Name == "tenantCharts.kubernetes" && !kamaji.ChartHasControlPlaneCPU(version(c.From)) && kamaji.ChartHasControlPlaneCPU(version(c.To))
}
