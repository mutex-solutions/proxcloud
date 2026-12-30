package org

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Implement the two JSONB membership operations on one in-memory project. A
// query on the historical owner is supported too, so it fails the handover case.
type deleteProjectFixture struct {
	creator string
	members []pgdoc.M
}

func (p *deleteProjectFixture) Exists(_ context.Context, filter pgdoc.M) (bool, error) {
	if owner, ok := filter["owner"]; ok {
		return owner == p.creator, nil
	}
	match := filter["memberships"].(pgdoc.M)["$contains"].(pgdoc.M)
	return slices.ContainsFunc(p.members, func(m pgdoc.M) bool { return includesFields(m, match) }), nil
}

func includesFields(member, match pgdoc.M) bool {
	for key, value := range match {
		if member[key] != value {
			return false
		}
	}
	return true
}

func (p *deleteProjectFixture) PullFromArray(ctx context.Context, filter pgdoc.M, field string, match pgdoc.M) (int64, error) {
	if field != "memberships" {
		return 0, errors.New("unexpected project field")
	}
	if found, err := p.Exists(ctx, filter); !found || err != nil {
		return 0, err
	}
	p.members = slices.DeleteFunc(p.members, func(m pgdoc.M) bool { return includesFields(m, match) })
	return 1, nil
}

func TestUserDeleteProjectOwners(t *testing.T) {
	p := &deleteProjectFixture{creator: "former", members: []pgdoc.M{
		{"sub": "successor", "role": "OWNER"}, {"sub": "co-owner", "role": "OWNER"}, {"sub": "member", "role": "MEMBER"},
	}}
	for _, tc := range []struct {
		sub  string
		want bool
	}{{"former", false}, {"successor", true}, {"co-owner", true}, {"member", false}, {"", false}} {
		if got, err := ownsAnyProject(t.Context(), p, tc.sub); err != nil || got != tc.want {
			t.Errorf("ownsAnyProject(%q) = %v, %v; want %v", tc.sub, got, err, tc.want)
		}
	}
	p.creator = "member"
	if got, err := ownsAnyProject(t.Context(), p, "member"); got || err != nil {
		t.Errorf("demoted creator blocked: %v, %v", got, err)
	}
}

func TestUserDeleteProjectCleanup(t *testing.T) {
	other := pgdoc.M{"sub": "other", "role": "OWNER"}
	for _, tc := range []struct {
		name, role string
		guard      bool
		wantErr    error
	}{
		{"console removes former owner's regular membership", "MEMBER", true, nil},
		{"console refuses promotion during identity provider call", "OWNER", true, ErrProjectOwner},
		{"admin API retains existing cleanup contract", "OWNER", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &deleteProjectFixture{creator: "former", members: []pgdoc.M{other, {"sub": "former", "role": tc.role}}}
			want := slices.Clone(p.members)
			if tc.wantErr == nil {
				want = want[:1]
			}
			if err := removeUserProjectMemberships(t.Context(), p, "former", tc.guard); !errors.Is(err, tc.wantErr) {
				t.Errorf("cleanup error = %v, want %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(p.members, want) || p.creator != "former" {
				t.Errorf("project after cleanup: %+v, want original creator and memberships %v", p, want)
			}
		})
	}
}
