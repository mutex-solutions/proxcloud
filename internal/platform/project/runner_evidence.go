package project

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/images"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

// Public source contains only independently reviewed salted commitments. The
// accompanying private site details stay in a local operator-owned file.
//
//go:embed runner-site-evidence-v1.json
var runnerSiteEvidence []byte

type runnerEvidenceDoc struct {
	Schema int
	Sites  []runnerSiteProof
}

type runnerCommitments struct {
	Schema      int
	Commitments []string
}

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
// Source review must match every case to this exact site/runner tuple. The
// proof ids are documentary evidence; no code considers a bare bool "pass".
var requiredRunnerGateCases = []string{"S0", "S1(a)", "S1(b)", "S1(c)", "S1(d)", "S1(e)", "S1(f)", "S1(g)", "S1(h)", "S1(i)", "S1(j)", "S1(k)", "S1(l)", "S2", "S3", "S4"}

var (
	runnerHexDigest    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	runnerPVEDigest    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	runnerManifest     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	runnerProofName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	runnerProofRef     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@#-]{2,191}$`)
	runnerProofVersion = regexp.MustCompile(`^[0-9]{12}$`)
)

func readRunnerEvidence(raw []byte, approved map[string]bool, pin func(string) bool, now time.Time) (runnerEvidenceDoc, error) {
	var doc runnerEvidenceDoc
	if pin == nil || len(raw) > 512<<10 {
		return doc, runners.ErrBlocked
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&doc) != nil || d.Decode(new(any)) != io.EOF || doc.Schema != 1 || doc.Sites == nil || len(doc.Sites) > 64 {
		return runnerEvidenceDoc{}, runners.ErrBlocked
	}
	services := map[string]bool{}
	clusters := map[string]bool{} // avoids two allocations/caps on the same physical cluster
	for _, site := range doc.Sites {
		if !approved[runnerSiteCommitment(site)] || services[site.Service] || clusters[site.Cluster] || !site.valid(pin, now) {
			return runnerEvidenceDoc{}, runners.ErrBlocked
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

func (n runnerNodeProof) valid(pin func(string) bool, now time.Time) bool {
	if !runnerProofName.MatchString(n.Node) || !runnerProofName.MatchString(n.Store) || !runnerProofRef.MatchString(n.ManagerVersion) ||
		n.Template < 100 || n.Template > 999999999 || n.Template == pve.CSIControllerVMID || (n.StorageKind != "lvmthin" && n.StorageKind != "zfspool") ||
		!runnerManifest.MatchString(n.Manifest) || !pin(n.Manifest) || !runnerProofVersion.MatchString(n.Version) ||
		!runnerPVEDigest.MatchString(n.SmokeConfigDigest) || !runnerPVEDigest.MatchString(n.ConfigDigest) || len(n.Gates) != len(requiredRunnerGateCases) {
		return false
	}
	seen := map[string]bool{}
	for _, g := range n.Gates {
		if seen[g.ID] || !slices.Contains(requiredRunnerGateCases, g.ID) || g.Result != "pass" || !runnerProofRef.MatchString(g.ReviewRef) ||
			g.MeasuredAt.IsZero() || g.MeasuredAt.After(now) || !g.ValidUntil.After(now) || g.ValidUntil.Sub(g.MeasuredAt) > 90*24*time.Hour {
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

func reviewedRunnerSiteConfig(path string, now time.Time) (runnerEvidenceDoc, error) {
	return loadRunnerSiteConfig(runnerSiteEvidence, path, images.ReviewedRunnerArtifact, now)
}

func loadRunnerSiteConfig(raw []byte, path string, pin func(string) bool, now time.Time) (runnerEvidenceDoc, error) {
	var review runnerCommitments
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&review) != nil || d.Decode(new(any)) != io.EOF || review.Schema != 1 || review.Commitments == nil || len(review.Commitments) > 64 {
		return runnerEvidenceDoc{}, runners.ErrBlocked
	}
	if len(review.Commitments) == 0 || path == "" {
		return runnerEvidenceDoc{Schema: 1, Sites: []runnerSiteProof{}}, nil
	}
	approved := map[string]bool{}
	for _, commitment := range review.Commitments {
		if !runnerManifest.MatchString(commitment) || approved[commitment] {
			return runnerEvidenceDoc{}, runners.ErrBlocked
		}
		approved[commitment] = true
	}
	if !filepath.IsAbs(path) {
		return runnerEvidenceDoc{}, runners.ErrBlocked
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() <= 0 || info.Size() > 512<<10 {
		return runnerEvidenceDoc{}, runners.ErrBlocked
	}
	f, err := os.Open(path)
	if err != nil {
		return runnerEvidenceDoc{}, runners.ErrBlocked
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode() != info.Mode() || opened.Size() != info.Size() {
		return runnerEvidenceDoc{}, runners.ErrBlocked
	}
	b, err := io.ReadAll(io.LimitReader(f, (512<<10)+1))
	if err != nil || int64(len(b)) != opened.Size() {
		return runnerEvidenceDoc{}, runners.ErrBlocked
	}
	return readRunnerEvidence(b, approved, pin, now)
}

func runnerStorageHeadroom(total int64, pct float64) (int64, bool) {
	if total <= 0 || math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 1 || pct >= 100 {
		return 0, false
	}
	return int64(math.Ceil(float64(total) * pct / 100)), true
}
