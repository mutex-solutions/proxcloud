package dbaas

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	mariaDBPluginImage = "docker.io/library/mariadb:11.8.10@sha256:2b25eed044d8a905fc485627cd479a424b44561ae5f5a39b63cc3e89edbb20d8"
	// CRI runtimes can report the index, the platform manifest or the image config as imageID.
	mariaDBPluginAMD64Manifest = "sha256:8ae188b3e7aef0a748fdaa35dbb6274e3c5ebbc0b21a33aca97077f8d52143a5"
	mariaDBPluginAMD64Config   = "sha256:d62ac7fc00f251800b5db06b14e87357495302561e45ab2b8f737484900a4550"
	mariaDBPluginCheck         = "plugin-check"
	nodeArchLabel              = "kubernetes.io/arch"
)

var (
	_, mariaDBPluginIndex, _ = strings.Cut(mariaDBPluginImage, "@")
	mariaDBPluginChoices     = []string{"locales", "metadata_lock_info", "query_response_time"}
)

func supportsMariaDBPlugins(engine, version, chart string) bool {
	return engine == EngineMariaDB && version == "11.8" && chartAtLeast(chart, []int{0, 8, 0})
}

// MariaDBPluginChoices lists profiles a new database at this location can use.
func (c Config) MariaDBPluginChoices(engine, version string) []string {
	if !supportsMariaDBPlugins(engine, version, c.ChartVersion) {
		return nil
	}
	for _, selector := range []map[string]string{c.NodeSelector, c.NamespacePlacement.NodeSelector} {
		if arch, set := selector[nodeArchLabel]; set && arch != "amd64" {
			return nil
		}
	}
	return slices.Clone(mariaDBPluginChoices)
}

func canonicalMariaDBPlugins(names []string) ([]string, error) {
	out := append([]string{}, names...)
	slices.Sort(out)
	for i, name := range out {
		if !slices.Contains(mariaDBPluginChoices, name) || i > 0 && out[i-1] == name {
			return nil, httpx.BadRequest("plugins must contain distinct supported MariaDB plugin profile names")
		}
	}
	return out, nil
}

// Nil is unconfigured, distinct from the explicit empty profile (verify removal).
func mariaDBPlugins(values map[string]any) ([]string, error) {
	var names []string
	switch raw := dig(values, "mariadb", "plugins").(type) {
	case nil:
	case []string:
		names = append([]string{}, raw...)
	case []any:
		names = []string{}
		for _, item := range raw {
			name, ok := item.(string)
			if !ok {
				return nil, errors.New("invalid stored MariaDB plugin profile")
			}
			names = append(names, name)
		}
	default:
		return nil, errors.New("invalid stored MariaDB plugin profile")
	}
	if dig(values, "mariadb", "localesPlugin") == true && !slices.Contains(names, "locales") {
		names = append(names, "locales")
	}
	if names == nil {
		return nil, nil
	}
	return canonicalMariaDBPlugins(names)
}

var mariaDBParameterName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func mariaDBPluginParameterConflict(values map[string]any) bool {
	params := paramValues(values, EngineMariaDB)
	for name, value := range params {
		if !mariaDBParameterName.MatchString(name) || strings.ContainsAny(fmt.Sprint(value), "\r\n") {
			return true
		}
		option := strings.ReplaceAll(strings.ToLower(name), "_", "-")
		for {
			prefix, rest, _ := strings.Cut(option, "-")
			if !slices.Contains([]string{"loose", "skip", "disable", "enable"}, prefix) || rest == "" {
				break
			}
			option = rest
		}
		if option == "locales" || option == "metadata-lock-info" || option == "query-response-time" ||
			strings.HasPrefix(option, "query-response-time-") || strings.HasPrefix(option, "plugin-") {
			return true
		}
	}
	return false
}

var errMariaDBPluginsUnchanged = errors.New("MariaDB plugin profile unchanged")

// SetMariaDBPlugins replaces the entire all-instance startup profile. It never runs plugin DDL.
func (s *Service) SetMariaDBPlugins(ctx context.Context, projectID, dbID string, names []string) (changed bool, err error) {
	want, err := canonicalMariaDBPlugins(names)
	if err != nil {
		return false, err
	}
	_, release, err := s.imageChange(ctx, dbID)
	if err != nil {
		return false, err
	}
	defer release()
	err = s.PatchDatabaseApp(ctx, dbID, func(app map[string]any) error {
		if !s.ownsDatabaseApp(app, projectID, dbID) {
			return httpx.NotFound("Database not found")
		}
		values := appValues(app)
		if !supportsMariaDBPlugins(digStr(values, "engine"), digStr(values, "engineVersion"), chartOf(app)) {
			return conflict("MariaDB plugins require the pinned MariaDB 11.8.10 amd64 image and database chart 0.8.0 or later")
		}
		have, err := mariaDBPlugins(values)
		if err != nil {
			return conflict("The stored MariaDB plugin profile is invalid")
		}
		if slices.Equal(have, want) {
			return errMariaDBPluginsUnchanged
		}
		if mariaDBPluginParameterConflict(values) {
			return conflict("The MariaDB parameters conflict with managed plugin startup settings")
		}
		pods, err := s.api.ListPods(ctx, NamespaceFor(projectID), "")
		if err != nil {
			return err
		}
		n := intAt(values, "instances")
		if n < 1 {
			return conflict("MariaDB instance count is unknown")
		}
		verified := have != nil && s.verifiedMariaDBPluginInstances(ctx, app, pods, have) == n
		// A profile that never came up can itself keep the database from being whole. So taking plugins out of one that is
		// not verified waits only for a replica whose repair is about to begin (holdForRepair).
		back := have != nil && !verified && !slices.ContainsFunc(want, func(name string) bool { return !slices.Contains(have, name) })
		if mariaDBHeld(app) || !back && !changeApplied(app) {
			return conflict("MariaDB plugin changes restart all instances; wait until the current database changes are applied")
		}
		if !back {
			if err := s.mariaDBNotWhole(ctx, app); err != nil {
				return err
			}
		}
		selector, _ := dig(values, "scheduling", "nodeSelector").(map[string]any)
		if arch, set := selector[nodeArchLabel]; set && arch != "amd64" {
			return conflict("MariaDB plugins need amd64 database nodes")
		}
		if arch, set := s.cfg.NamespacePlacement.NodeSelector[nodeArchLabel]; set && arch != "amd64" {
			return conflict("MariaDB plugins need a namespace that allows amd64 database nodes")
		}
		if have == nil {
			for i := range n {
				if !s.readyMariaDBPluginPod(ctx, podNamed(pods, fmt.Sprintf("%s-%d", dbID, i))) {
					return conflict("All MariaDB instances must be ready and verified to be running the pinned 11.8.10 amd64 image before changing plugins. If they are ready, ask your platform operator to check that the Database provider may read Nodes")
				}
			}
		} else if !verified && !back {
			return conflict("Wait for the current MariaDB plugin profile to be verified on all instances before adding to it. Plugins can be taken out now")
		}
		setMariaDBPlugins(values, want)
		return nil
	})
	if errors.Is(err, errMariaDBPluginsUnchanged) {
		return false, nil
	}
	return err == nil, err
}

func (s *Service) ownsDatabaseApp(app map[string]any, projectID, dbID string) bool {
	return projectID != "" && s.serviceID != "" && managedBy(app) && dig(app, "metadata", "deletionTimestamp") == nil &&
		digStr(app, "metadata", "name") == dbID && digStr(app, "metadata", "labels", LabelProject) == projectID &&
		digStr(app, "metadata", "labels", LabelService) == s.serviceID && digStr(app, "spec", "destination", "namespace") == NamespaceFor(projectID)
}

func containerNamed(raw any, name string) map[string]any {
	list, _ := raw.([]any)
	for _, item := range list {
		if c, ok := item.(map[string]any); ok && c["name"] == name {
			return c
		}
	}
	return nil
}

func (s *Service) readyMariaDBPluginPod(ctx context.Context, pod map[string]any) bool {
	if dig(pod, "metadata", "deletionTimestamp") != nil || digStr(readyCondition(pod), "status") != "True" {
		return false
	}
	container := containerNamed(dig(pod, "spec", "containers"), "mariadb")
	status := containerNamed(dig(pod, "status", "containerStatuses"), "mariadb")
	if digStr(container, "image") != mariaDBPluginImage || status["ready"] != true {
		return false
	}
	imageID := digStr(status, "imageID")
	switch imageID[strings.LastIndexAny(imageID, "@/")+1:] {
	case mariaDBPluginAMD64Manifest, mariaDBPluginAMD64Config:
		return true
	case mariaDBPluginIndex:
		// The index is shared across architectures. Read the assigned node's reported architecture,
		// including for pods from before the profile added a node selector.
		name := digStr(pod, "spec", "nodeName")
		if name != "" {
			node, err := s.api.GetCore(ctx, "nodes", "", name)
			return err == nil && digStr(node, "status", "nodeInfo", "architecture") == "amd64"
		}
	}
	return false
}

// Take one fresh, bounded sample of each current instance's local SQL check. An old pod, a
// missed sample or a writer-only rollout must not advance the requested profile to verified.
func (s *Service) verifiedMariaDBPluginInstances(ctx context.Context, app map[string]any, pods []map[string]any, profile []string) int {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	id, ns := digStr(app, "metadata", "name"), digStr(app, "spec", "destination", "namespace")
	verified, key := 0, strings.Join(profile, ",")
	for i, n := 0, intAt(appValues(app), "instances"); i < n && ctx.Err() == nil; i++ {
		name := fmt.Sprintf("%s-%d", id, i)
		pod := podNamed(pods, name)
		check := containerNamed(dig(pod, "spec", "containers"), mariaDBPluginCheck)
		args, _ := check["args"].([]any)
		status := containerNamed(dig(pod, "status", "containerStatuses"), mariaDBPluginCheck)
		if len(args) != 4 || args[1] != mariaDBPluginCheck || args[2] != key || status["ready"] != true ||
			!s.readyMariaDBPluginPod(ctx, pod) {
			continue
		}
		text, err := s.api.PodLogs(ctx, ns, name, mariaDBPluginCheck, 1)
		stamp, result, _ := strings.Cut(strings.TrimSpace(text), " ")
		at, parseErr := time.Parse(time.RFC3339Nano, stamp)
		started, startErr := time.Parse(time.RFC3339Nano, digStr(status, "state", "running", "startedAt"))
		if age := time.Since(at); err == nil && parseErr == nil && startErr == nil && !at.Before(started) &&
			result == "verified:"+key && age >= -5*time.Second && age <= 30*time.Second {
			verified++
		}
	}
	return verified
}
