package platformlife

// databases.go — spec.databases: the database engines an installation runs an operator for beyond PostgreSQL. Each
// engine is one optional component of the BOM, its operator, on the dbaas node group (databaseEngines). An engine the
// settings do not name renders nothing (BOM.For). To install an engine and to sell it are two things: the databases
// provider gets the catalog entry of each engine in `engines`, closed unless `offer` names it too (ProviderBodies).

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// GroupDBaaS is the node group of the databases and of their engines' operators.
const GroupDBaaS = "dbaas"

// DatabasesSpec is spec.databases. PostgreSQL is always there and is not named. Engines are those a run installs the operator
// of, which stays. Offer are those of them that customers may create a database of; leaving one out hurts no database.
type DatabasesSpec struct {
	Engines []string `json:"engines,omitempty"`
	Offer   []string `json:"offer,omitempty"`
}

func (d *DatabasesSpec) engines() []string {
	if d == nil {
		return nil
	}
	return d.Engines
}

func (d *DatabasesSpec) offer() []string {
	if d == nil {
		return nil
	}
	return d.Offer
}

// databaseEngine is an engine spec.databases may name: the feature that marks its operator's BOM component, the name of
// that component and of its chart, the chart's own repository, the namespace the operator must run in, and the CRD of its
// databases. The database chart's NetworkPolicy lets operators in by namespace name
// (deploy/charts/database-cluster/templates/networkpolicy.yaml).
//
// label is its name in a text. chart is the first database chart it is sold with: the ones before have defects a customer
// would meet. version and replicas are what a run writes into an empty place in the provider's catalog.
type databaseEngine struct {
	engine, feature, operator, repo, namespace, crd string

	label, chart, version string
	replicas              []any
}

// databaseEngines is the closed list. An engine needs its row here, its component in the BOM, its values in
// componentPart and its row in thirdPartyMoves (plan.go).
var databaseEngines = []databaseEngine{
	{dbaas.EngineMariaDB, "db-mariadb", "mariadb-operator", "https://helm.mariadb.com/mariadb-operator", "mariadb-operator", "mariadbs.k8s.mariadb.com",
		"MariaDB", "0.7.0", "11.8", []any{1, 3}},
}

func databaseEngineOf(name string) *databaseEngine {
	for i := range databaseEngines {
		if databaseEngines[i].engine == name {
			return &databaseEngines[i]
		}
	}
	return nil
}

// sellable: b pins a database chart that e is sold with. By the pin alone, so an engine goes on sale with the release that
// brings the chart, and BOM.Validate refuses no release that has the operator and not yet the chart.
func (e *databaseEngine) sellable(b *BOM) bool {
	return versionAtLeast(b.TenantCharts.Database.Version, e.chart)
}

// sold reports whether a run on b puts e on sale for the settings d.
func (e *databaseEngine) sold(b *BOM, d *DatabasesSpec) bool {
	return slices.Contains(d.offer(), e.engine) && e.sellable(b)
}

// databaseOperatorOf is the engine c is the operator of, or nil. By the names as well as the feature: an entry that
// leaves the feature out must not become a component every installation gets.
func databaseOperatorOf(c *Component) *databaseEngine {
	for i := range databaseEngines {
		if e := &databaseEngines[i]; c.Feature == e.feature || c.Name == e.operator || c.Chart.Name == e.operator {
			return e
		}
	}
	return nil
}

// operatorPair adds to a pod's placement values the ones that run it twice, each on a machine of its own, for a group
// that has two at any time (its count, or its minimum when it autoscales). It does not make a failover certain
// (docs/managed-dbaas.md, "When a database machine is lost: mariadb"). While the operator is away no database fails over, and while its webhook is away the API server refuses every change of one, the operator's own included; both can be
// on the machine that takes a primary along. A pod started elsewhere after that comes too late: the operator promotes only a
// replica that is ready, and none is any more some half a minute after it noticed the loss of its primary.
// name is the pods' app.kubernetes.io/name.
//
// The rule is a hard one: two pods that share a machine after a failure would stay there, and nothing would say so. A
// rollout therefore stops a pod before it starts the next, or the third pod would wait for a machine for ever. The row's
// evictAfterSeconds (evictAfter) brings the second pod back on a third machine after half a minute, not after five.
//
// The one that works holds a lease (ha.enabled turns the election on), and the other takes over 15 seconds after the last
// renewal: controller-runtime's default, which operator 26.10.2 has no flag for (cmd/controller/main.go).
func operatorPair(v map[string]any, name string) {
	v["ha"] = map[string]any{"enabled": true, "replicas": 2}
	v["strategy"] = map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxSurge": 0, "maxUnavailable": 1}}
	v["pdb"] = map[string]any{"enabled": true, "maxUnavailable": 1} // a drain waits until the other one is ready
	v["affinity"] = map[string]any{"podAntiAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
		"topologyKey": "kubernetes.io/hostname", "labelSelector": map[string]any{"matchLabels": map[string]any{"app.kubernetes.io/name": name}}}}}}
}

// StagingKey is the key of config.database on the databases provider that says how many GiB of a database machine's system
// disk one backup or restore of a MariaDB may use for its copies (dbaas.Config.MariaDBStagingGi). StagingRunKey beside it
// is the figure the last run wrote there, so that the next one can tell its own from one somebody set by hand.
const StagingKey, StagingRunKey = "mariadbStagingGi", "mariadbStagingGiByRun"

// mariaDBStaging is the figure for the installation: half of the system disk of a dbaas machine, with which the settings
// page counts too (mariadbCeiling in web/admin/src/pages/platform/model.ts). 0 for a platform that does not run MariaDB.
func mariaDBStaging(b *BOM, in RenderInput) int {
	if b.Feature(databaseEngineOf(dbaas.EngineMariaDB).feature) == nil {
		return 0
	}
	for _, g := range in.Cluster.NodeGroups {
		if g.Name == GroupDBaaS {
			return g.DiskGiB / 2
		}
	}
	return 0
}

// adoptStaging writes the body's figure on the row of the databases provider when the row has none, or the one a run wrote:
// it follows the disk of the machines. Another figure was set by hand and stays. 0 is none, as for the portal, which takes the
// chart's default then (dbaas.Config.setStaging).
func adoptStaging(row, body map[string]any) {
	gi := dig(body, "config", "database", StagingKey)
	db, _ := dig(row, "config", "database").(map[string]any)
	if gi == nil || db == nil {
		return
	}
	// The row was read from the store, where every number is a float64.
	has := db[StagingKey]
	if n, number := has.(float64); has == nil || number && n < 1 || fmt.Sprint(has) == fmt.Sprint(db[StagingRunKey]) {
		db[StagingKey], db[StagingRunKey] = gi, gi
	}
}

// catalogEntries are the entries of config.database.engines for the engines whose operator b has. closed says whether a
// customer may create a database: it stops that and nothing else, so an engine that is off sale keeps its entry
// (dbaas.EngineOffer).
func catalogEntries(b *BOM, d *DatabasesSpec) map[string]any {
	out := map[string]any{}
	for i := range databaseEngines {
		if e := &databaseEngines[i]; b.Feature(e.feature) != nil {
			out[e.engine] = map[string]any{"versions": []any{e.version}, "default": e.version, "replicas": e.replicas, "closed": !e.sold(b, d)}
		}
	}
	return out
}

// adoptCatalog writes the body's entries on the row of the databases provider: the whole entry where the row has none that
// names a version, else `closed` alone. The versions, the default and the replicas that are there stay: an operator may
// have changed them.
func adoptCatalog(row, body map[string]any) {
	has, _ := dig(row, "config", "database", "engines").(map[string]any) // there since PostgreSQL's replicas were written
	for _, e := range databaseEngines {
		entry, _ := dig(body, "config", "database", "engines", e.engine).(map[string]any)
		if has == nil || entry == nil {
			continue
		}
		if old, _ := has[e.engine].(map[string]any); len(namedVersions(old)) > 0 {
			old["closed"] = entry["closed"]
		} else {
			has[e.engine] = entry
		}
	}
}

// closeCatalog takes every engine a platform can run the operator of off sale in the config of a provider, for a Remove: the
// operators go with the cluster, whoever installed them, and the next installation may not ask for them. Its stage register
// opens what its settings sell. false: there was nothing to close.
func closeCatalog(config map[string]any) (changed bool) {
	for _, e := range databaseEngines {
		if entry, ok := dig(config, "database", "engines", e.engine).(map[string]any); ok && entry["closed"] != true {
			entry["closed"], changed = true, true
		}
	}
	return changed
}

// namedVersions are the versions of an entry of config.database.engines.
func namedVersions(entry map[string]any) []string {
	var out []string
	list, _ := entry["versions"].([]any)
	for _, v := range list {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// saleVersions are the versions customers can create a database of while e is on sale. config is that of the databases provider
// (nil: there is none yet), whose own versions a run keeps, but nobody creates a retired one, which is listed for restores.
// Empty: to put e on sale would sell nothing.
func (e *databaseEngine) saleVersions(config map[string]any) []string {
	entry, _ := dig(config, "database", "engines", e.engine).(map[string]any)
	named := namedVersions(entry)
	if len(named) == 0 {
		return []string{e.version} // the run writes the entry
	}
	return slices.DeleteFunc(named, func(v string) bool { return dbaas.VersionRetired(e.engine, v) })
}

// onSale reports whether customers can create a database of e now, by the config of the databases provider.
func (e *databaseEngine) onSale(config map[string]any) bool {
	entry, _ := dig(config, "database", "engines", e.engine).(map[string]any)
	return len(namedVersions(entry)) > 0 && entry["closed"] != true && len(e.saleVersions(config)) > 0
}

// SaleVersions are the versions of each engine that managed services can sell which customers could create a database of
// (saleVersions). An engine with none is there: its entry on the databases provider has to be corrected before a sale.
func SaleVersions(config map[string]any) map[string][]string {
	out := map[string][]string{}
	for i := range databaseEngines {
		out[databaseEngines[i].engine] = databaseEngines[i].saleVersions(config)
	}
	return out
}

// SaleOnOlderChart is why a save must not turn the config was of a platform's databases provider into next, or "": it would sell an
// engine on a database chart from before the one that engine is sold with, where the platform had set a newer one. A page
// that was opened before an upgrade sends the chart from then. A provider that is on the older chart already is not refused.
func SaleOnOlderChart(was, next map[string]any) string {
	had, sent := str(was, "argocd", "chartVersion"), str(next, "argocd", "chartVersion")
	for i := range databaseEngines {
		if e := &databaseEngines[i]; e.onSale(next) && versionAtLeast(had, e.chart) && !versionAtLeast(sent, e.chart) {
			return fmt.Sprintf("Nothing was saved: this would make new databases with database chart %q. The platform has set chart %s and sells %s, which needs %s or later. "+
				"A page that was opened before an upgrade of the platform sends the chart from then: load it again. To go back to an older chart on purpose, take %s off sale first: in the platform's settings with an apply, or with \"closed\": true where you installed its operator yourself.",
				sent, had, e.label, e.chart, e.label)
		}
	}
	return ""
}

// problems is what BOM.Validate refuses of c as e's operator.
func (e *databaseEngine) problems(c *Component) []string {
	var out []string
	if c.Feature != e.feature || c.Name != e.operator || c.Cluster != ClusterWorkload || c.Install != InstallApplication || c.Group != GroupDBaaS || c.Stateful {
		out = append(out, fmt.Sprintf("the operator of %s is the workload application %s with feature %q, in group %s and not stateful", e.engine, e.operator, e.feature, GroupDBaaS))
	}
	if c.Namespace != e.namespace {
		out = append(out, fmt.Sprintf("the operator of %s must run in namespace %s: the database chart's NetworkPolicy lets no other reach a database", e.engine, e.namespace))
	}
	if (c.Chart.Repo != mirrorRepo && c.Chart.Repo != e.repo) || c.Chart.Name != e.operator || movingZero.MatchString(c.Chart.Version) {
		out = append(out, fmt.Sprintf("feature %q requires a pinned %s chart from the chart mirror or its upstream repository", e.feature, e.operator))
	}
	return out
}

// problems is what Validate refuses of the block.
func (d *DatabasesSpec) problems() []string {
	var known []string
	for _, e := range databaseEngines {
		known = append(known, e.engine)
	}
	var out []string
	for i, name := range d.engines() {
		switch {
		case name == dbaas.EnginePostgreSQL:
			out = append(out, "spec.databases.engines: postgresql is always there, leave it out")
		case databaseEngineOf(name) == nil:
			out = append(out, fmt.Sprintf("spec.databases.engines %q is not one of %s", name, strings.Join(known, ", ")))
		case slices.Contains(d.Engines[:i], name):
			out = append(out, fmt.Sprintf("spec.databases.engines: %s is listed twice", name))
		}
	}
	for i, name := range d.offer() {
		switch {
		case name == dbaas.EnginePostgreSQL:
			out = append(out, "spec.databases.offer: postgresql is always on sale, leave it out")
		case !slices.Contains(d.Engines, name):
			out = append(out, fmt.Sprintf("spec.databases.offer: %q is not in spec.databases.engines, which installs its operator: name it there too", name))
		case slices.Contains(d.Offer[:i], name):
			out = append(out, fmt.Sprintf("spec.databases.offer: %s is listed twice", name))
		}
	}
	return out
}

// KeepDatabases makes a spec sent for an installed platform keep the stored block when it names none, as KeepSandbox
// does: a client from before the block must not drop an engine by leaving it out. A block is taken as it is sent: one
// without `offer` takes every engine off sale.
func KeepDatabases(old, next *Spec) {
	if next.Databases == nil {
		next.Databases = old.Databases
	}
}

// DatabaseProblems is why the installation's BOM cannot run or sell an engine of spec.databases, or nil: a platform an earlier
// release installed has no operator component before its upgrade, or an older database chart. The record alone cannot say it, so Validate does not:
// the save and the Check's spec row both ask here, as for SandboxProblems.
func (in *Installation) DatabaseProblems() []string {
	bom, err := bomOf(in)
	if err != nil {
		return nil
	}
	cur, err := Current()
	if err != nil {
		return nil
	}
	var out []string
	for _, name := range in.Spec.Databases.engines() {
		e := databaseEngineOf(name)
		switch {
		case e == nil:
		case bom.Feature(e.feature) == nil:
			out = append(out, fmt.Sprintf("spec.databases.engines: the platform's BOM (release %s) has no operator for %s. Upgrade the platform to release %s first, then add the engine", bom.Release, name, cur.Release))
		case slices.Contains(in.Spec.Databases.offer(), name) && !e.sellable(bom):
			why := fmt.Sprintf("spec.databases.offer: the platform's BOM (release %s) pins database chart %s, and %s is sold from chart %s on. ", bom.Release, bom.TenantCharts.Database.Version, e.label, e.chart)
			if e.sellable(cur.BOM) {
				why += "Upgrade the platform to release " + cur.Release + " first, then put it on sale"
			} else {
				why += "Leave it out of offer: this release does not sell it"
			}
			out = append(out, why)
		}
	}
	return out
}

// databasesFixed names the engines next drops and a run took on (Status.DatabaseEngines). This release removes no
// operator: its Application would stay on the seed without the settings, and deleting it with its CRDs deletes every
// database of the engine.
func databasesFixed(old, next *Installation) []string {
	var out []string
	for _, name := range old.Status.DatabaseEngines {
		if !slices.Contains(next.Spec.Databases.engines(), name) {
			out = append(out, "spec.databases.engines ("+name+": a run has started to install its operator, and this release does not remove one)")
		}
	}
	return out
}

// recorded reports whether a run finished installing c: its wave passed on an upgrade (moved), or the run did (done).
func (in *Installation) recorded(c *Component) bool {
	return slices.ContainsFunc(in.Status.Components, func(s ComponentStatus) bool { return s.Cluster == c.Cluster && s.Name == c.Name })
}

// databaseChanges are the plan rows of an installed platform for the engines its settings ask for and no finished run
// has installed.
func (in *Installation) databaseChanges() []PlanChange {
	bom, err := bomOf(in)
	if err != nil {
		return nil
	}
	var out []PlanChange
	for _, c := range bom.Components {
		e := databaseOperatorOf(&c)
		if e == nil || in.recorded(&c) {
			continue
		}
		wave := c.Wave
		row := PlanChange{Cluster: c.Cluster, Name: c.Name, To: c.Chart.Version, Class: ClassAdded, Stage: stageWorkloadPlatform, Wave: &wave,
			Impact: fmt.Sprintf("The apply installs the operator of %s with its CRDs on the node group %s, in namespace %s. No database restarts and no machine is replaced.", e.engine, GroupDBaaS, c.Namespace)}
		if !e.sold(bom, in.Spec.Databases) {
			row.Impact += " It does not put " + e.label + " on sale: spec.databases.offer does not name it."
		}
		out = append(out, row)
	}
	return out
}

// unpricedText is what the Check and the plan say of the price of e's databases, "" when a rule matches them. unpriced are, by
// engine, the versions on sale (SaleVersions) that no rule matches; nil: not checked.
func (e *databaseEngine) unpricedText(unpriced map[string][]string) string {
	switch free := unpriced[e.engine]; {
	case unpriced == nil:
		return "Whether a price rule matches " + e.label + " databases was not checked: usage that matches no rule is billed as zero. Look under Price plans."
	case len(free) > 0:
		return "No price rule of an enabled public price plan matches " + e.label + " " + strings.Join(free, " and ") + " databases, so they would be billed as zero. Add one under Price plans first, or one at 0 to give them away knowingly."
	}
	return ""
}

// retiredText says that nobody can create a database of e whatever the settings say, and what to correct.
func (e *databaseEngine) retiredText(config map[string]any) string {
	entry, _ := dig(config, "database", "engines", e.engine).(map[string]any)
	return fmt.Sprintf("Customers can create no %s database although the settings sell it: the databases provider lists only versions that are out of support (%s), which are there for restores. "+
		"An apply keeps the versions you set. Add %s to Engines on the provider's page under Cloud providers.", e.label, strings.Join(namedVersions(entry), ", "), e.version)
}

// DatabaseSale are the Check's rows for the engines the settings put on sale, none without one: database-versions where the databases
// provider with this config lists nothing that can be created, and else database-price. They warn and never fail: to give databases
// away is the operator's call. config and unpriced are as for NeedSale.
func (in *Installation) DatabaseSale(config map[string]any, unpriced map[string][]string) (out []Check) {
	var free, priced []string
	for _, name := range in.Spec.Databases.offer() {
		e := databaseEngineOf(name)
		if e == nil {
			continue
		}
		if len(e.saleVersions(config)) == 0 {
			out = append(out, Check{ID: "database-versions", Status: CheckWarn, Message: e.retiredText(config)})
		} else if text := e.unpricedText(unpriced); text != "" {
			free = append(free, text)
		} else {
			priced = append(priced, "A price rule matches "+e.label+" databases.")
		}
	}
	if len(free)+len(priced) > 0 {
		c := Check{ID: "database-price", Status: CheckOK, Message: strings.Join(append(free, priced...), "\n")}
		if len(free) > 0 {
			c.Status = CheckWarn
		}
		out = append(out, c)
	}
	return out
}

// NeedSale adds a row databases.<engine> for each engine the apply puts on sale or takes off, and for one that the settings sell and
// nobody could create. config is that of the databases provider as it is now (nil: no run has made one), so a sale that somebody
// changed by hand shows too, and a second plan has no row. unpriced is as for unpricedText.
func (p *Plan) NeedSale(in *Installation, config map[string]any, unpriced map[string][]string) {
	b, ok := Lookup(p.Target.SHA256)
	if !ok {
		return
	}
	bom := b.BOM.For(in.Spec)
	for i := range databaseEngines {
		e := &databaseEngines[i]
		now, sold := e.onSale(config), e.sold(bom, in.Spec.Databases)
		nothing := sold && len(e.saleVersions(config)) == 0
		if bom.Feature(e.feature) == nil || now == sold && !nothing {
			continue
		}
		// The run writes the provider in the middle of its stages, and nothing takes that back when a later one fails.
		const when = " That holds from the moment the apply writes the databases provider, also when a later step of it fails."
		c := PlanChange{Name: "databases." + e.engine, From: "not on sale", To: "on sale", Class: ClassRecordOnly, Stage: stageRegister,
			Impact: "Customers can then create " + e.label + " databases, in every project that has the databases provider." + when}
		if nothing {
			c.To, c.Impact = c.From, e.retiredText(config)
		} else if now {
			c.From, c.To = c.To, c.From
			c.Impact = "Customers can then create no empty " + e.label + " database any more. Those that exist go on, with their backups, and a backup can still be restored into a new one." + when
		} else if text := e.unpricedText(unpriced); text != "" {
			c.Impact += " " + text
		}
		p.Changes = append(p.Changes, c)
	}
}

// databaseOperators takes on the operators of the engines the settings ask for, before the waves apply them. An
// operator's namespace or the CRD of its databases (an operator in any namespace, or one removed with its databases left)
// that is there before a run took the engine on is not the platform's: ArgoCD would overwrite the objects of an operator
// installed by hand, and a second operator would reconcile its databases. The run stops there and touches nothing. The record is written before the first Application (Status.DatabaseEngines), so a run
// started again knows its own namespace.
func (x *acq) databaseOperators(ctx context.Context, wl *kamajik8s.Client) error {
	var added []string
	for _, c := range x.bom.Components {
		e := databaseOperatorOf(&c)
		if e == nil || slices.Contains(x.in.Status.DatabaseEngines, e.engine) {
			continue
		}
		ns, err := wl.GetNamespace(ctx, c.Namespace)
		if err != nil {
			return classify(CodeWorkloadUnreachable, err)
		}
		crd, err := wl.GetClusterScoped(ctx, crdGroup, crdVersion, crdPlural, e.crd)
		if err != nil {
			return classify(CodeWorkloadUnreachable, err)
		}
		if ns != nil || crd != nil {
			found := "Namespace " + c.Namespace
			if ns == nil {
				found = "CustomResourceDefinition " + e.crd
			}
			return permanent(CodeComponentUnhealthy, "%s is on the platform cluster already and no run made it, so the operator of %s was not installed: an operator installed by hand "+
				"may run there. Its CRDs hold its databases: move those away first, then remove that operator, its CRDs and namespace %s, and Retry; or take %s out of spec.databases.engines.",
				found, e.engine, c.Namespace, e.engine)
		}
		added = append(added, e.engine)
	}
	if len(added) == 0 {
		return nil
	}
	return x.record(ctx, func(_ *Run, in *Installation, _ *Secrets) {
		in.Status.DatabaseEngines = append(in.Status.DatabaseEngines, added...)
	})
}

// databaseKeepalive is what database chart 0.6.3 sets.
var databaseKeepalive = dbaas.Keepalive

// shortDatabaseStops makes the next planned restart of every CloudNativePG database the customers have a short one, before
// an upgrade moves the operator. An existing database keeps its chart, and an older one leaves CloudNativePG's defaults:
//   - smartShutdownTimeout 180: no new connection for that long while open ones are waited for. It gets the 5 seconds of
//     database chart 0.6.1.
//   - primaryUpdateMethod restart: the primary restarts in place although a replica could take over. A database with
//     several instances gets switchover, whatever its timeout is.
//
// The operator reads both when it stops an instance, so the patch restarts nothing, and ArgoCD does not take them back:
// the older chart names neither field. A value somebody else set stays.
//
// The same patch turns on TCP keepalive (databaseKeepalive) where the Cluster names none, and with several instances and
// backups limits the log that the primary keeps for one that does not read it (dbaas.SlotWALLimit; without backups such an
// instance could not catch up). PostgreSQL reloads both.
//
// The operator admits every write to a Cluster. With operatorDown (databaseOperatorDown) a refused patch does not hold
// the run, which may be what repairs the operator: the stage asks again after the operator's wave.
func (x *acq) shortDatabaseStops(ctx context.Context, wl *kamajik8s.Client, operatorDown bool) error {
	const group, version, plural, chartDefault, seconds = "postgresql.cnpg.io", "v1", "clusters", 180, 5
	dbs, err := wl.ListCRsAllNamespaces(ctx, group, version, plural, tenantSelector)
	if kamajik8s.NotFound(err) { // no CRD, no database
		return nil
	}
	if err != nil {
		return classify(CodeWorkloadUnreachable, err)
	}
	for _, d := range dbs {
		spec := map[string]any{}
		if v, ok := dig(d, "spec", "smartShutdownTimeout").(float64); !ok || v == chartDefault {
			spec["smartShutdownTimeout"] = seconds
		}
		if n, _ := dig(d, "spec", "instances").(float64); n > 1 && slices.Contains([]string{"", "restart"}, str(d, "spec", "primaryUpdateMethod")) {
			spec["primaryUpdateMethod"] = "switchover"
		}
		want := maps.Clone(databaseKeepalive)
		if n, _ := dig(d, "spec", "instances").(float64); n > 1 && dbaas.ArchivesWAL(d) {
			want["max_slot_wal_keep_size"] = dbaas.SlotWALLimit(str(d, "spec", "storage", "size"))
		}
		params := map[string]any{}
		for k, v := range want {
			if v != "" && dig(d, "spec", "postgresql", "parameters", k) == nil {
				params[k] = v
			}
		}
		if len(params) > 0 {
			spec["postgresql"] = map[string]any{"parameters": params}
		}
		if len(spec) == 0 {
			continue
		}
		ns, name := str(d, "metadata", "namespace"), str(d, "metadata", "name")
		_, err := wl.MergePatchCR(ctx, group, version, plural, ns, name, map[string]any{"spec": spec})
		if err == nil || kamajik8s.NotFound(err) { // deleted since the list
			continue
		}
		if operatorDown {
			x.r.Log.Warn("platform run: the database operator was down before the upgrade, so its databases are asked again after its wave", "run", x.runID, "err", err)
			return nil
		}
		return classify(CodeWorkloadUnreachable, fmt.Errorf("set the short restart and the PostgreSQL parameters on database %s/%s: %w", ns, name, err))
	}
	return nil
}

// databaseOperatorDown reports whether CloudNativePG's operator was down when the upgrade first reached the platform
// cluster.
func (x *acq) databaseOperatorDown() bool {
	i := slices.IndexFunc(x.bom.Components, func(c Component) bool { return c.Name == "cnpg" })
	down := x.in.Status.TenantsDownBefore
	return i >= 0 && down != nil && slices.ContainsFunc(*down, func(s string) bool {
		return strings.HasPrefix(s, "Operator "+x.bom.Components[i].Namespace+"/")
	})
}
