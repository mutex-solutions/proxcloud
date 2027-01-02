package project

import (
	"context"
	"errors"

	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	codingFlows  = "github_agents_flows"
	codingGrants = "github_agents_links"
)

func (h *Handler) ConfigureCodingLinks(ctx context.Context, db *pgdoc.DB, enc *textcrypt.Encryptor, keys *textcrypt.BlobKeys, console, allow string) error {
	return configureLinks(ctx, &h.codingLinks, db, enc, keys, console, allow, codingFlows, codingGrants, githubapp.Agents)
}

var errCodingNoGrant = errors.New("coding repository not connected")

type codingRepo struct {
	client                 *githubapp.Client
	installation, linkerID int64
	repo                   githubapp.Repository
	stamp                  string // of the grant: a reconnect gives a new one
}

func (h *Handler) codingGrant(ctx context.Context, projectID string) (ghStep, githubapp.Selection, error) {
	var step ghStep
	var sel githubapp.Selection
	err := h.codingLinks.withApp(ctx, githubapp.Agents, projectID, "", func(ctx context.Context, s ghStep) error {
		var err error
		sel, err = s.grant(ctx, h.policy)
		step = s
		return err
	})
	if errors.Is(err, ghOff) {
		err = nil // an unavailable registration or project has no grant
	}
	return step, sel, err
}

// codingSource reads the project's current grant without using a customer session.
func (h *Handler) codingSource(ctx context.Context, projectID string, repositoryID int64) (codingRepo, error) {
	step, sel, err := h.codingGrant(ctx, projectID)
	if err != nil {
		return codingRepo{}, err
	}
	for _, inst := range sel.Installations {
		for _, repo := range inst.Repositories {
			if repo.ID == repositoryID {
				return codingRepo{step.client, inst.ID, sel.UserID, repo, step.grantStamp}, nil
			}
		}
	}
	return codingRepo{}, errCodingNoGrant
}

func (h *Handler) codingRepositories(ctx context.Context, projectID string) ([]githubapp.Repository, error) {
	_, sel, err := h.codingGrant(ctx, projectID)
	if err != nil {
		return nil, err
	}
	repos := []githubapp.Repository{}
	for _, inst := range sel.Installations {
		repos = append(repos, inst.Repositories...)
	}
	return repos, nil
}

func (h *Handler) deleteCoding(ctx context.Context, projectID string) error {
	db := h.cloud.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		for _, table := range append([]string{codingFlows, codingGrants}, coding.Tables...) {
			// A site that has never enabled coding tasks has no tables to clean up.
			var exists bool
			if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil {
				return err
			}
			if exists {
				of := pgdoc.M{"projectId": projectID}
				if table == codingFlows || table == codingGrants {
					of = pgdoc.M{"_id": projectID}
				}
				if _, err := db.C(table).DeleteMany(ctx, of); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
