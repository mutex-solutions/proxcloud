package project

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/images"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

// Salted commitments that ship with a release. A site's own operator approves
// its record in PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE instead. The site
// details always stay in a local operator-owned file.
//
//go:embed runner-site-evidence-v1.json
var runnerSiteEvidence []byte

type runnerEvidenceDoc struct {
	Schema int
	Sites  []runnerSiteProof
}

type runnerApprovalsDoc struct {
	Schema      int      `json:"schema"`
	ImageDigest string   `json:"imageDigest"`
	Commitments []string `json:"commitments"`
}

const maxRunnerFile = 512 << 10

type runnerSiteProof struct {
	Nonce                                               string // independent 256-bit random salt; never commit it
	Service, ProviderGeneration, Cluster, NetworkDigest string
	PoolLimit, SiteLimit, MaxCreating                   int
	AllowedOrganizations                                []string
	Network                                             RunnerNetworkSettings
	Nodes                                               []runnerNodeProof
}

type runnerNodeProof struct {
	Node, ManagerVersion, Store, StorageKind           string
	Manifest, Version, SmokeConfigDigest, ConfigDigest string
	Template                                           int
	Gates                                              []runnerGateProof
}

type runnerGateProof struct {
	ID, Result, ReviewRef  string
	MeasuredAt, ValidUntil time.Time
}

// S1 needs the complete measured set, not the partial historical A/B trial.
// The review must match every case to this exact site/runner tuple. The
// proof ids are documentary evidence; no code considers a bare bool "pass".
// "trial" says that a case is not measured yet, for at most 14 days: S1(k),
// S1(l), S2 and S4 need runner VMs that the product itself makes.
var requiredRunnerGateCases = []string{"S0", "S1(a)", "S1(b)", "S1(c)", "S1(d)", "S1(e)", "S1(f)", "S1(g)", "S1(h)", "S1(i)", "S1(j)", "S1(k)", "S1(l)", "S2", "S3", "S4"}

var (
	runnerHexDigest    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	runnerPVEDigest    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	runnerManifest     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	runnerProofName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	runnerProofRef     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@#-]{2,191}$`)
	runnerProofVersion = regexp.MustCompile(`^[0-9]{12}$`)
)

// readRunnerEvidence admits the record's sites. approved holds the commitments; true = this site may be on trial.
func readRunnerEvidence(raw []byte, approved map[string]bool, pin func(string) bool, now time.Time) (runnerEvidenceDoc, error) {
	var doc runnerEvidenceDoc
	if pin == nil || len(raw) > maxRunnerFile {
		return doc, runners.ErrBlocked
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&doc) != nil || d.Decode(new(any)) != io.EOF || doc.Schema != 1 || doc.Sites == nil || len(doc.Sites) > 64 {
		return runnerEvidenceDoc{}, fmt.Errorf("%w: the site file is not the expected JSON", runners.ErrBlocked)
	}
	services := map[string]bool{}
	clusters := map[string]bool{} // avoids two allocations/caps on the same physical cluster
	for i, site := range doc.Sites {
		commitment := runnerSiteCommitment(site)
		mayTry, ok := approved[commitment]
		switch {
		case !ok:
			return runnerEvidenceDoc{}, fmt.Errorf("%w: site record %d is not approved, its commitment is %s", runners.ErrBlocked, i+1, commitment)
		case !site.trialUntil().IsZero() && !mayTry:
			return runnerEvidenceDoc{}, fmt.Errorf("%w: site record %d has trial results, which only the operator's approvals file admits", runners.ErrBlocked, i+1)
		case services[site.Service] || clusters[site.Cluster]:
			return runnerEvidenceDoc{}, fmt.Errorf("%w: site record %d repeats a provider or cluster", runners.ErrBlocked, i+1)
		case !site.valid(pin, now):
			return runnerEvidenceDoc{}, fmt.Errorf("%w: site record %d is incomplete, expired or names another image", runners.ErrBlocked, i+1)
		}
		services[site.Service], clusters[site.Cluster] = true, true
	}
	return doc, nil
}

func runnerSiteCommitment(site runnerSiteProof) string {
	b, err := json.Marshal(site)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(append([]byte("proxcloud/runner-site-evidence/v1\x00"), b...))
	return "sha256:" + hex.EncodeToString(h[:])
}

// trialUntil is when the first unmeasured case ends, zero for a fully measured site.
func (s runnerSiteProof) trialUntil() time.Time { return s.firstEnd(true) }

// openUntil is when the first case of any kind ends, and with it new work on the site.
func (s runnerSiteProof) openUntil() time.Time { return s.firstEnd(false) }

func (s runnerSiteProof) firstEnd(trialOnly bool) time.Time {
	var until time.Time
	for _, n := range s.Nodes {
		for _, g := range n.Gates {
			if (!trialOnly || g.Result == "trial") && (until.IsZero() || g.ValidUntil.Before(until)) {
				until = g.ValidUntil
			}
		}
	}
	return until
}

func (s runnerSiteProof) valid(pin func(string) bool, now time.Time) bool {
	if !runnerHexDigest.MatchString(s.Nonce) || strings.Count(s.Nonce, string(s.Nonce[0])) == len(s.Nonce) || !runnerProofName.MatchString(s.Service) || !runnerHexDigest.MatchString(s.ProviderGeneration) || !runnerHexDigest.MatchString(s.Cluster) || !runnerHexDigest.MatchString(s.NetworkDigest) ||
		s.PoolLimit < 1 || s.PoolLimit > 1000 || s.SiteLimit < s.PoolLimit || s.SiteLimit > 1000 || s.MaxCreating < 1 || s.MaxCreating > 2 ||
		len(s.Nodes) < 1 || len(s.Nodes) > 64 || len(s.AllowedOrganizations) < 1 || len(s.AllowedOrganizations) > 100 {
		return false
	}
	cap, ok := reviewedRunnerAddressCapacity(s.Network)
	if !ok || cap < s.SiteLimit {
		return false
	}
	seenOrg := map[string]bool{}
	for _, name := range s.AllowedOrganizations {
		fold := strings.ToLower(name)
		if !runnerProofName.MatchString(name) || len(name) > 39 || strings.ContainsAny(name, "_.") || strings.HasSuffix(name, "-") || seenOrg[fold] {
			return false
		}
		seenOrg[fold] = true
	}
	seenNode := map[string]bool{}
	seenVM := map[int]bool{}
	for _, node := range s.Nodes {
		if seenNode[node.Node] || seenVM[node.Template] || !node.valid(pin, now) {
			return false
		}
		seenNode[node.Node], seenVM[node.Template] = true, true
	}
	return true
}

// slots is how many runner VMs one pool may start on the site now. One expired case on any node ends new work on all of
// them, as it does for a replica that loads the record then. Zero still lets events and removals go on.
func (s runnerSiteProof) slots(max int, pin func(string) bool, now time.Time) int {
	if !s.valid(pin, now) {
		return 0
	}
	return min(max, s.SiteLimit)
}

func (n runnerNodeProof) valid(pin func(string) bool, now time.Time) bool {
	if !runnerProofName.MatchString(n.Node) || !runnerProofName.MatchString(n.Store) || !runnerProofRef.MatchString(n.ManagerVersion) ||
		n.Template < 100 || n.Template > 999999999 || n.Template == pve.CSIControllerVMID || (n.StorageKind != "lvmthin" && n.StorageKind != "zfspool") ||
		!runnerManifest.MatchString(n.Manifest) || !pin(n.Manifest) || !runnerProofVersion.MatchString(n.Version) ||
		!runnerPVEDigest.MatchString(n.SmokeConfigDigest) || !runnerPVEDigest.MatchString(n.ConfigDigest) || len(n.Gates) != len(requiredRunnerGateCases) {
		return false
	}
	seen := map[string]bool{}
	for _, g := range n.Gates {
		longest := 90 * 24 * time.Hour
		if g.Result == "trial" {
			longest = 14 * 24 * time.Hour
		}
		if seen[g.ID] || !slices.Contains(requiredRunnerGateCases, g.ID) || (g.Result != "pass" && g.Result != "trial") || !runnerProofRef.MatchString(g.ReviewRef) ||
			g.MeasuredAt.IsZero() || g.MeasuredAt.After(now) || !g.ValidUntil.After(now) || g.ValidUntil.Sub(g.MeasuredAt) > longest {
			return false
		}
		seen[g.ID] = true
	}
	return true
}

func reviewedRunnerAddressCapacity(n RunnerNetworkSettings) (int, bool) {
	p, pe := netip.ParsePrefix(n.CIDR)
	g, ge := netip.ParseAddr(n.Gateway)
	if pe != nil || ge != nil || !g.Is4() || !p.Addr().Is4() || !p.Addr().IsPrivate() || p != p.Masked() || p.Bits() < 16 || p.Bits() > 30 || g == p.Addr() || !p.Contains(g.Next()) {
		return 0, false
	}
	ip := p.Addr().Next()
	if ip == g {
		ip = ip.Next()
	}
	a := pve.RunnerAttachment{Slot: "review", Cluster: "review", UUID: "review", Lease: "review", IP: ip.String(), CIDR: n.CIDR, Gateway: n.Gateway, Resolver: n.Resolver, Deny: n.Deny, MAC: "02:00:00:00:00:01"}
	if !a.Valid("review", "review", "review") {
		return 0, false
	}
	return (1 << (32 - p.Bits())) - 3, true
}

// RunnerApprovals is what may run on this installation: the lists embedded in the release and, when there is one, the
// operator's own approvals file. The zero value approves only the release's embedded image, if it has one.
type RunnerApprovals struct {
	ImageDigest string          // of the operator's file; "" without one
	Commitments []string        // of the operator's file
	sites       map[string]bool // approved commitment -> from the operator's file, which alone may admit a trial
}

// ImageApproved is the one image check of the import, the publication and the site gate.
func (a RunnerApprovals) ImageApproved(digest string) bool {
	return digest != "" && digest == a.ImageDigest || images.ReviewedRunnerArtifact(digest)
}

// LoadRunnerApprovals reads PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE once at startup. "" means no file. With an unusable
// file only the embedded lists count.
func LoadRunnerApprovals(path string) (RunnerApprovals, error) {
	return loadRunnerApprovals(runnerSiteEvidence, path)
}

func loadRunnerApprovals(embedded []byte, path string) (RunnerApprovals, error) {
	release, err := readRunnerApprovals(embedded)
	if err != nil {
		return RunnerApprovals{}, fmt.Errorf("embedded list: %w", err)
	}
	out := RunnerApprovals{sites: map[string]bool{}}
	for _, c := range release.Commitments {
		out.sites[c] = false
	}
	if path == "" {
		return out, nil
	}
	b, err := readRunnerFile(path)
	if err != nil {
		return out, err
	}
	own, err := readRunnerApprovals(b)
	if err != nil {
		return out, err
	}
	out.ImageDigest, out.Commitments = own.ImageDigest, own.Commitments
	for _, c := range own.Commitments {
		out.sites[c] = true
	}
	return out, nil
}

func readRunnerApprovals(b []byte) (runnerApprovalsDoc, error) {
	var doc runnerApprovalsDoc
	if err := jsonv2.Unmarshal(b, &doc, jsonv2.RejectUnknownMembers(true)); err != nil {
		return doc, fmt.Errorf("%w: not the expected JSON (schema, imageDigest, commitments)", runners.ErrBlocked)
	}
	if doc.Schema != 1 || len(doc.Commitments) > 64 {
		return doc, fmt.Errorf("%w: schema 1 with at most 64 commitments expected", runners.ErrBlocked)
	}
	if doc.ImageDigest != "" && !runnerManifest.MatchString(doc.ImageDigest) {
		return doc, fmt.Errorf("%w: imageDigest is not a full sha256: digest", runners.ErrBlocked)
	}
	for i, c := range doc.Commitments {
		if !runnerManifest.MatchString(c) || slices.Contains(doc.Commitments[:i], c) {
			return doc, fmt.Errorf("%w: commitment %d is malformed or listed twice", runners.ErrBlocked, i+1)
		}
	}
	return doc, nil
}

// loadRunnerSiteConfig does no I/O while nothing is approved. An approved image is enough to read the file: the refusal
// names the commitment that the operator approves next.
func loadRunnerSiteConfig(a RunnerApprovals, path string, now time.Time) (runnerEvidenceDoc, error) {
	if path == "" || len(a.sites) == 0 && a.ImageDigest == "" && images.ReviewedRunnerArtifactDigest() == "" {
		return runnerEvidenceDoc{Schema: 1, Sites: []runnerSiteProof{}}, nil
	}
	b, err := readRunnerFile(path)
	if err != nil {
		return runnerEvidenceDoc{}, err
	}
	return readRunnerEvidence(b, a.sites, a.ImageApproved, now)
}

// readRunnerFile reads a small file of the operator. A Kubernetes Secret or ConfigMap key is a symlink to a file of
// root that everyone in the container may read, so links and read bits are fine; a file that others may write is not.
func readRunnerFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: the file path is not absolute", runners.ErrBlocked)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a named pipe must not hold the start
	if err != nil {
		return nil, fmt.Errorf("%w: the file cannot be opened", runners.ErrBlocked)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", runners.ErrBlocked)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%w: the file is writable by its group or by everyone", runners.ErrBlocked)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxRunnerFile+1))
	if err != nil || len(b) == 0 || len(b) > maxRunnerFile {
		return nil, fmt.Errorf("%w: the file is empty, unreadable or larger than 512 KiB", runners.ErrBlocked)
	}
	return b, nil
}

func runnerStorageHeadroom(total int64, pct float64) (int64, bool) {
	if total <= 0 || math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 1 || pct >= 100 {
		return 0, false
	}
	return int64(math.Ceil(float64(total) * pct / 100)), true
}
