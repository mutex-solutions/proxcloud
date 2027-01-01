package admin

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// user_repo.go holds the domain finders the user admin surface needs that the generic crud.go helpers
// don't cover: typed User decoding (so the User domain MarshalJSON — consent/customInfo always
// present + computed `language` — applies on the wire) and project lookup.

// userByID loads a user by id: a typed User, or (nil,nil) when absent. The
// caller maps nil → the 404 "User with id %s not found ".
func (r *Repo) userByID(ctx context.Context, id string) (*user.User, error) {
	var u user.User
	found, err := r.c("users").Get(ctx, id, &u)
	if err != nil || !found {
		return nil, err
	}
	return &u, nil
}

// userBySub loads the newest user by sub: the newest User with
// that sub, or (nil,nil) when none (the caller returns a missing user as an empty {}).
func (r *Repo) userBySub(ctx context.Context, sub string) (*user.User, error) {
	if sub == "" {
		return nil, nil
	}
	var u user.User
	found, err := r.c("users").FindOne(ctx, pgdoc.M{"sub": sub}, &u,
		pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime)))
	if err != nil || !found {
		return nil, err
	}
	return &u, nil
}

// accountEnded says whether the delete of a user began or is done. An account that never signed in has not ended. The record
// of the deleted is read after the row: a delete writes it in the transaction that removes the row.
func (r *Repo) accountEnded(ctx context.Context, sub string) (bool, error) {
	u, err := r.userBySub(ctx, sub)
	if err != nil || u != nil {
		return u != nil && u.DeletingAt != nil, err
	}
	return r.c("deletedUsers").Exists(ctx, pgdoc.M{"_id": sub})
}

// userByEmail loads the first user by email: the first User with that email, or
// (nil,nil) when none (the caller maps non-nil → 400 "User with this email already exists").
func (r *Repo) userByEmail(ctx context.Context, email string) (*user.User, error) {
	if email == "" {
		return nil, nil
	}
	var u user.User
	found, err := r.c("users").FindOne(ctx, pgdoc.M{"email": email}, &u)
	if err != nil || !found {
		return nil, err
	}
	return &u, nil
}

// projectByID loads a project by id: the raw project
// doc, or (nil,nil) when absent (the caller maps nil → the
// 404 "The project with id %s was not found. ").
func (r *Repo) projectByID(ctx context.Context, id string) (pgdoc.M, error) {
	return r.FindDoc(ctx, "project", id)
}
