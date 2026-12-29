package project

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

// An empty document is off. A mirror has its own policy, never a repository pattern.
type registryLifecycle struct {
	Policies []lifecyclePolicy          `json:"policies,omitempty"`
	Mirrors  map[string]lifecyclePolicy `json:"mirrors,omitempty"`
}

type lifecyclePolicy struct {
	Repositories string          `json:"repositories,omitempty"`
	Protect      []string        `json:"protect,omitempty"`
	Rules        []lifecycleRule `json:"rules,omitempty"`
}

type lifecycleRule struct {
	Tags          string `json:"tags"`
	OlderThanDays *int   `json:"olderThanDays,omitempty"`
	NotPulledDays *int   `json:"notPulledDays,omitempty"`
	KeepNewest    *int   `json:"keepNewest,omitempty"`
}

// Dropping a misspelt limit or protect list could take more tags than requested.
func (d *registryLifecycle) UnmarshalJSON(b []byte) error {
	type document registryLifecycle
	var doc document
	// A limit may be omitted, but an explicit null must not disable it.
	limits := json.UnmarshalFunc(func(raw []byte, limit **int) error {
		if err := json.Unmarshal(raw, limit); err != nil || *limit == nil {
			return fmt.Errorf("a limit must be an integer")
		}
		return nil
	})
	if err := json.Unmarshal(b, &doc, json.RejectUnknownMembers(true), json.WithUnmarshalers(limits)); err != nil {
		return err
	}
	*d = registryLifecycle(doc)
	return nil
}

// A star can be empty at the name length limit, or need a letter between
// separators. Four stars give at most 16 names to check against the registry grammar.
func validLifecyclePattern(pattern string, valid func(string) bool) bool {
	if strings.Count(pattern, "*") > 4 {
		return false
	}
	first, rest, star := strings.Cut(pattern, "*")
	if !star {
		return valid(pattern)
	}
	return validLifecyclePattern(first+"a"+rest, valid) || validLifecyclePattern(first+rest, valid)
}

func (d registryLifecycle) validate(projectID string) error {
	if len(d.Policies) > 20 {
		return fmt.Errorf("at most 20 repository policies are allowed")
	}
	inProject := func(name string) bool { return registry.InProject(projectID, projectID+"/"+name) }
	for i, p := range d.Policies {
		if !validLifecyclePattern(p.Repositories, inProject) {
			return fmt.Errorf("policy %d: use a repository name with at most four stars", i+1)
		}
		if err := p.validate(); err != nil {
			return fmt.Errorf("policy %d: %w", i+1, err)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(d.Mirrors)) {
		p := d.Mirrors[id]
		if !registry.ValidTag(id) || p.Repositories != "" {
			return fmt.Errorf("a mirror policy needs a mirror ID and no repository pattern")
		}
		if err := p.validate(); err != nil {
			return fmt.Errorf("mirror %s: %w", id, err)
		}
	}
	return nil
}

func (p lifecyclePolicy) validate() error {
	if len(p.Protect) > 20 || len(p.Rules) > 10 {
		return fmt.Errorf("a policy takes at most 20 protected patterns and 10 rules")
	}
	for _, pattern := range p.Protect {
		if !validLifecyclePattern(pattern, registry.ValidTag) {
			return fmt.Errorf("use a tag name with at most four stars for each protected pattern")
		}
	}
	for i, r := range p.Rules {
		switch {
		case !validLifecyclePattern(r.Tags, registry.ValidTag):
			return fmt.Errorf("rule %d: use a tag name with at most four stars", i+1)
		case r.OlderThanDays == nil && r.NotPulledDays == nil && r.KeepNewest == nil:
			return fmt.Errorf("rule %d: set at least one limit", i+1)
		case r.OlderThanDays != nil && (*r.OlderThanDays < 1 || *r.OlderThanDays > 3650),
			r.NotPulledDays != nil && (*r.NotPulledDays < 1 || *r.NotPulledDays > 3650):
			return fmt.Errorf("rule %d: days must be between 1 and 3650", i+1)
		case r.KeepNewest != nil && (*r.KeepNewest < 1 || *r.KeepNewest > 10000):
			return fmt.Errorf("rule %d: keepNewest must be between 1 and 10000", i+1)
		}
	}
	return nil
}

// Only * is special. Match the ends literally and consume each middle part once, even across '/'.
func lifecycleMatch(pattern, name string) bool {
	prefix, rest, star := strings.Cut(pattern, "*")
	if !star {
		return name == pattern
	}
	name, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	for {
		part, tail, more := strings.Cut(rest, "*")
		if !more {
			return strings.HasSuffix(name, part)
		}
		if _, name, ok = strings.Cut(name, part); !ok {
			return false
		}
		rest = tail
	}
}

type lifecycleSnapshot struct {
	project           *Project
	now, historySince time.Time                      // database times; historySince moves forward after a gap
	repositories      map[string]lifecycleRepository // full names, as in registryNeed
	needs             []registryNeed
}

type lifecycleRepository struct {
	tags        []lifecycleTag
	images      map[string]registryImage // by digest, including the parts of each index
	pulls       map[string]time.Time     // by digest; missing key means never pulled, nil map means unknown
	mirrorID    string
	mirrorReady bool // the mirror can fetch another copy
}

type lifecycleTag struct {
	registryTag
	pushedAt, firstSeenAt time.Time
}

func (t lifecycleTag) date() time.Time {
	if t.pushedAt.IsZero() {
		return t.firstSeenAt
	}
	return t.pushedAt
}

type lifecyclePlan struct {
	remove     []lifecycleRemoval
	kept, held map[string]int // counts by reason for the preview
}

type lifecycleRemoval struct {
	lifecycleTag
	repository, mirrorID string
	policy, rule         int // one-based; a mirror uses its ID instead of a policy number
	lastPulledAt         time.Time
	subject              string // a signature follows the last tag of this digest
}

func (d registryLifecycle) policy(name, mirrorID string) (lifecyclePolicy, int) {
	if mirrorID != "" {
		return d.Mirrors[mirrorID], 0
	}
	for i, p := range d.Policies {
		if lifecycleMatch(p.Repositories, name) {
			return p, i + 1
		}
	}
	return lifecyclePolicy{}, 0
}

// A pull of any part counts for the index. Never infer inactivity from an incomplete index or missing notes.
func (r lifecycleRepository) lastPull(im registryImage) (time.Time, bool) {
	if r.pulls == nil || im.partial {
		return time.Time{}, false
	}
	var last time.Time
	for _, digest := range im.digests {
		at, seen := r.pulls[digest]
		if seen && at.IsZero() {
			return time.Time{}, false
		}
		if at.After(last) {
			last = at
		}
	}
	return last, true
}

// decide is shared by a preview and a run. Count newest once, before applying the time limits. Neither the
// input order nor a tie at the cutoff may decide which tag goes. No manifest or layer is a candidate.
func (d registryLifecycle) decide(s lifecycleSnapshot) (lifecyclePlan, error) {
	if s.project == nil || !s.project.IsEnabled() || s.now.IsZero() {
		return lifecyclePlan{}, nil
	}
	if err := d.validate(s.project.ID); err != nil {
		return lifecyclePlan{}, err
	}
	plan := lifecyclePlan{kept: map[string]int{}, held: map[string]int{}}
	for _, repo := range slices.Sorted(maps.Keys(s.repositories)) {
		r := s.repositories[repo]
		name := strings.TrimPrefix(repo, s.project.ID+"/")
		switch {
		case !registry.InProject(s.project.ID, repo), strings.HasPrefix(name+"/", registry.FunctionsPath):
			plan.held["platform repository"] += len(r.tags)
			continue
		case r.mirrorID != "" && !r.mirrorReady:
			plan.held["mirror paused"] += len(r.tags)
			continue
		}
		p, policy := d.policy(name, r.mirrorID)
		tags := slices.Clone(r.tags)
		slices.SortFunc(tags, func(a, b lifecycleTag) int {
			if order := b.date().Compare(a.date()); order != 0 {
				return order
			}
			return strings.Compare(a.name, b.name)
		})
		seen := make(map[string]bool, len(tags))
		remaining := map[string]int{}
		for _, t := range tags {
			if seen[t.name] {
				return lifecyclePlan{}, fmt.Errorf("the registry snapshot lists %s:%s twice", repo, t.name)
			}
			seen[t.name] = true
			remaining[t.digest]++
		}
		lastRule := map[string]int{}
		var signatures []lifecycleRemoval
		unresolvedDigest := false
		newest := make([]struct {
			count  int
			cutoff time.Time
		}, len(p.Rules))
		for _, t := range tags {
			im := r.images[t.digest]
			if len(im.digests) == 0 || im.digests[0] != t.digest {
				im.partial = true
			}
			switch {
			case !registryDigestRe.MatchString(t.digest):
				// This tag could still name any signature's subject in this repository.
				unresolvedDigest = true
				fallthrough
			case !registry.ValidTag(t.name):
				plan.held["invalid tag or digest"]++
				continue
			case strings.HasPrefix(t.name, registry.PinPrefix):
				plan.held["platform tag"]++
				continue
			case slices.ContainsFunc(s.needs, func(n registryNeed) bool {
				return n.importAttempt != "" && (n.of(repo, t.registryTag, im) || n.repository == repo && im.partial)
			}):
				plan.held["sandbox import"]++
				continue
			case slices.ContainsFunc(s.needs, func(n registryNeed) bool {
				return n.of(repo, t.registryTag, im) || n.repository == repo && n.digest != "" && im.partial
			}):
				plan.held["function"]++
				continue
			case len(p.Rules) == 0:
				plan.kept["no rules"]++
				continue
			case slices.ContainsFunc(p.Protect, func(pattern string) bool { return lifecycleMatch(pattern, t.name) }):
				plan.kept["protected"]++
				continue
			case t.date().IsZero(), t.date().After(s.now):
				plan.held["push date unknown"]++
				continue
			}
			last, known := r.lastPull(im)
			line := lifecycleRemoval{lifecycleTag: t, repository: repo, mirrorID: r.mirrorID, policy: policy, lastPulledAt: last}
			if line.subject = registry.SignatureSubject(t.name); line.subject != "" {
				signatures = append(signatures, line)
				continue
			}
			i := slices.IndexFunc(p.Rules, func(rule lifecycleRule) bool { return lifecycleMatch(rule.Tags, t.name) })
			if i < 0 {
				plan.kept["no matching rule"]++
				continue
			}
			rule := p.Rules[i]
			if n := rule.KeepNewest; n != nil {
				group := &newest[i]
				group.count++
				if group.count == *n {
					group.cutoff = t.date()
				}
				if group.count <= *n || t.date().Equal(group.cutoff) {
					plan.kept["newest"]++
					continue
				}
			}
			age := s.now.Sub(t.date())
			if days := rule.OlderThanDays; days != nil && age < time.Duration(*days)*24*time.Hour {
				plan.kept["recent push"]++
				continue
			}
			if days := rule.NotPulledDays; days != nil {
				limit := time.Duration(*days) * 24 * time.Hour
				if !known || s.historySince.IsZero() || r.mirrorID == "" && s.now.Sub(s.historySince) < limit {
					plan.held["pull history incomplete"]++
					continue
				}
				if age < limit || !last.IsZero() && s.now.Sub(last) < limit {
					plan.kept["recent push or pull"]++
					continue
				}
			}
			line.rule = i + 1
			plan.remove = append(plan.remove, line)
			remaining[t.digest]--
			if remaining[t.digest] == 0 {
				lastRule[t.digest] = line.rule
			}
		}
		for _, sig := range signatures {
			sig.rule = lastRule[sig.subject]
			if unresolvedDigest || sig.rule == 0 {
				plan.held["signature"]++
				continue
			}
			plan.remove = append(plan.remove, sig)
		}
	}
	return plan, nil
}
