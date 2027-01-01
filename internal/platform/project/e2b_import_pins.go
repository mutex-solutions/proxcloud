package project

// Import participation is a new, partial writer integration, not registry-wide
// coverage. Both physical manifest-delete paths remain unconditional HOLD.
import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
	"github.com/mutex-solutions/proxcloud/internal/sandboximport"
)

type importRegistryOperation struct {
	RegistryID string                          `json:"registryId,omitempty"`
	Operation  registrypins.Operation          `json:"operation"`
	State      string                          `json:"state"`
	SourceHold *importSourceHold               `json:"sourceHold,omitempty"`
	Pins       []registrypins.Pin              `json:"pins,omitempty"`
	Pod        *registrypins.ImportPodEvidence `json:"pod,omitempty"`
}

func importPinActive(b templateBuild) bool {
	return b.Import != nil && b.Import.Registry != nil && b.Import.Registry.State != buildPinFinished && b.Import.Registry.State != buildPinFailed
}

func (h *Handler) importOperationWrite(ctx context.Context, t *sandboxTemplateDoc, b *templateBuild, expect string, apply func(*sandboxTemplateDoc, *templateBuild) error) error {
	op := b.Import.Registry.Operation
	var saved *sandboxTemplateDoc
	err := h.sbTemplates.DB().WithTx(ctx, func(tc context.Context) error {
		var cur sandboxTemplateDoc
		found, err := h.sbTemplates.GetForUpdate(tc, t.ID, &cur)
		if err != nil {
			return err
		}
		if !found || cur.ProjectID != t.ProjectID || cur.Deleting {
			return errBuildPinState
		}
		cb := cur.build(b.BuildID)
		if cb == nil || cb.Import == nil || cb.Import.Registry == nil || cb.Import.Registry.Operation != op || cb.Import.Registry.State != expect {
			return errBuildPinState
		}
		if err := apply(&cur, cb); err != nil {
			return err
		}
		_, err = h.sbTemplates.Replace(tc, cur.ID, &cur)
		if err == nil {
			saved = &cur
		}
		return err
	})
	if err == nil {
		adoptBuild(t, b, saved)
	}
	return err
}

// acquireImportDispatch runs outside every inherited project/rotation transaction.
// The owner nonce was reserved before this call; BeginPins commits before any
// source resolution or worker use, then owner attachment and authorization CAS.
func (h *Handler) acquireImportDispatch(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc, b *templateBuild) (*registrypins.Store, *registrypins.ImportProof, error) {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return nil, nil, err
	}
	store, err := h.buildPinStore(c.ss.Config())
	if err != nil {
		return nil, nil, err
	}
	if store == nil {
		return nil, nil, errBuildPinState
	}
	op := b.Import.Registry
	host, _, _ := strings.Cut(c.ss.Config().TemplateRegistry, "/")
	refs := []string{b.Import.Destination}
	if c.ss.Config().Import.Managed {
		inPlace, err := c.ss.Config().ImportPolicy().Source(b.Import.Source, t.ProjectID)
		hold := op.SourceHold
		if err != nil || !inPlace && (hold == nil || !hold.Confirmed || hold.RegistryID != c.ss.Config().Import.RegistryID || hold.Host+"/"+hold.Repository+"@"+hold.Digest != b.Import.Source) {
			return nil, nil, errBuildPinState
		}
	}
	if ref, err := registrypins.ParseRef(host, b.Import.Source); err == nil {
		if ref.Project != t.ProjectID {
			return nil, nil, registrypins.ErrScope
		}
		refs = []string{ref.String()} // managed metadata-only verification
	}
	pins, err := store.BeginPins(ctx, op.Operation, refs)
	if err != nil {
		h.markImportUnknown(ctx, store, t, b, false)
		return nil, nil, err
	}
	err = h.importOperationWrite(ctx, t, b, buildPreparing, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
		cb.Import.Registry.Pins, cb.Import.Registry.State = pins, buildPinned
		return nil
	})
	if err != nil {
		h.markImportUnknown(ctx, store, t, b, false)
		return nil, nil, err
	}
	proof, err := store.AuthorizeImportDispatch(ctx, op.Operation, b.Import.Source, b.Import.Destination)
	if err != nil {
		h.markImportUnknown(ctx, store, t, b, false)
		return nil, nil, err
	}
	err = h.importOperationWrite(ctx, t, b, buildPinned, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
		cb.Import.Registry.State, cb.Status = buildDispatching, sandbox.BuildBuilding
		now := time.Now().UTC()
		cb.LaunchStartedAt = &now
		return nil
	})
	if err != nil {
		// The owner write could have committed. Invalidating the exact unused
		// proof is the only pre-dispatch compensation, never a new claim.
		h.compensateImportLaunch(ctx, store, proof, t, b)
		return nil, nil, err
	}
	return store, proof, nil
}

// settleImportWorker closes the worker slot of an import past the longest life of a worker. The image holds stay.
// A managed worker still there by then is stopped first; no node may ever have taken it.
func (h *Handler) settleImportWorker(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc, b *templateBuild) {
	op, since := b.Import.Registry, b.LaunchStartedAt
	if since == nil {
		since = b.CreatedAt
	}
	if !importPinActive(*b) || op.State == buildTerminalObserved || since == nil || time.Since(*since) < sandbox.BuildTimeout+buildLaunchGrace {
		return
	}
	st, err := c.ss.ImportPodState(ctx, t.ProjectID, b.BuildID)
	if err != nil {
		return // a failed read is no proof
	}
	if st != nil && st.Pod.Phase != "Succeeded" && st.Pod.Phase != "Failed" {
		if t.ManagedImport && st.Pod.Operation == op.Operation.ID && st.Pod.Nonce == op.Operation.Generation {
			if _, err := c.ss.StopBuild(ctx, t.ProjectID, b.BuildID, registrypins.BuildPodEvidence{UID: st.Pod.UID, Phase: st.Pod.Phase}); err != nil {
				slog.WarnContext(ctx, "build sync: an import worker past its deadline could not be stopped", "build", b.BuildID, "err", err)
			}
		}
		return
	}
	if b.WorkerGone || st != nil && op.State != buildPinUnknown {
		return // a terminal worker still has its result to settle
	}
	if store, err := h.buildPinStore(c.ss.Config()); err == nil && store != nil {
		h.markImportUnknown(ctx, store, t, b, true)
	}
}

func (h *Handler) markImportUnknown(ctx context.Context, store *registrypins.Store, t *sandboxTemplateDoc, b *templateBuild, workerGone bool) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), buildCompensationTimeout)
	defer cancel()
	op := b.Import.Registry
	if op == nil || op.State == buildPinFinished || op.State == buildTerminalObserved {
		return
	}
	known, err := store.ImportTerminalKnown(cleanup, op.Operation)
	if err != nil || known && !workerGone {
		return
	}
	pins, err := store.PinsForOperation(cleanup, op.Operation)
	if err != nil {
		return
	}
	err = h.sbTemplates.DB().WithTx(cleanup, func(tc context.Context) error {
		host, _, _ := strings.Cut(b.Import.Source, "/")
		if len(pins) > 0 {
			host, _, _ = strings.Cut(pins[0].RequestedRef, "/")
		}
		if err := h.sbTemplates.DB().LockXact(tc, "registry-ref:"+host); err != nil {
			return err
		}
		tx, err := h.sbTemplates.DB().Tx(tc)
		if err != nil {
			return err
		}
		var terminal bool
		if err := tx.QueryRow(tc, `SELECT EXISTS(SELECT 1 FROM registry_import_dispatch WHERE operation=$1 AND project_id=$2 AND owner=$3 AND generation=$4 AND host=$5 AND state IN ('terminal','known_no_effect'))`, op.Operation.ID, op.Operation.ProjectID, op.Operation.Owner, op.Operation.Generation, host).Scan(&terminal); err != nil {
			return err
		}
		if terminal && !workerGone {
			return errBuildPinState
		}
		if workerGone && t.ManagedImport { // only a managed attempt has logins of its own
			if err := h.RevokeRegistryTokens(tc, t.ProjectID, b.BuildID); err != nil {
				return err
			}
		}
		return h.importOperationWrite(tc, t, b, op.State, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
			cb.Import.Registry.State, cb.Import.Registry.Pins = buildPinUnknown, pins
			cb.WorkerGone = workerGone
			cb.Status, cb.Reason = sandbox.BuildError, "The outcome of the import is not known yet."
			if workerGone {
				cb.Reason = "The import worker disappeared before its outcome could be confirmed. Delete this template and import the image again."
			}
			return nil
		})
	})
	if err != nil {
		return
	}
	for _, p := range pins {
		if p.State == registrypins.Pending || p.State == registrypins.Bound {
			_, _ = store.MarkUnknown(cleanup, p)
		}
	}
}

func (h *Handler) compensateImportLaunch(ctx context.Context, store *registrypins.Store, proof *registrypins.ImportProof, t *sandboxTemplateDoc, b *templateBuild) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), buildCompensationTimeout)
	defer cancel()
	op := b.Import.Registry
	if err := store.CancelUnusedImportDispatch(cleanup, proof, op.Operation); err != nil {
		h.markImportUnknown(cleanup, store, t, b, false)
		return
	}
	if err := h.importOperationWrite(cleanup, t, b, op.State, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
		cb.Import.Registry.State, cb.Status, cb.Reason = buildPinFailed, sandbox.BuildError, "import refused before worker dispatch"
		now := time.Now().UTC()
		cb.FinishedAt = &now
		return nil
	}); err != nil {
		return
	}
	pins, err := store.PinsForOperation(cleanup, op.Operation)
	if err != nil {
		return
	}
	for _, p := range pins {
		if p.State == registrypins.Pending && p.BindingUID == "" {
			_, _ = store.ReleaseKnownNoEffect(cleanup, p)
		}
	}
}

// finishImportPins publishes usable success only after positive exact worker
// terminal evidence and the immutable output identity are durable. UNKNOWN is
// deliberately not reopened, even if a pod appears later.
func (h *Handler) finishImportPins(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc, b *templateBuild, status string, result *sandboximport.Result, reason string) error {
	store, err := h.buildPinStore(c.ss.Config())
	if err != nil || store == nil {
		return errBuildPinState
	}
	op := b.Import.Registry
	if op == nil {
		return errBuildPinState
	}
	if op.State == buildPinFinished {
		return nil
	}
	if op.State != buildDispatching && op.State != buildTerminalObserved {
		return errBuildPinState
	}
	var evidence registrypins.ImportPodEvidence
	if op.State == buildDispatching {
		state, err := c.ss.ImportPodState(ctx, t.ProjectID, b.BuildID)
		if err != nil || state == nil {
			return errBuildPinState
		}
		evidence = state.Pod
		if err != nil {
			return err
		}
		if evidence.UID == "" || evidence.Operation != op.Operation.ID || evidence.Nonce != op.Operation.Generation || evidence.Source != b.Import.Source || evidence.Destination != b.Import.Destination || (evidence.Phase != "Succeeded" && evidence.Phase != "Failed") {
			return errBuildPinState
		}
		record := store.RecordImportPod
		if t.ManagedImport {
			record = store.RecordManagedImportTerminal
		}
		if err := record(ctx, op.Operation, evidence); err != nil {
			return err
		}
		pins, err := store.PinsForOperation(ctx, op.Operation)
		if err != nil {
			return err
		}
		for _, p := range pins {
			if p.State != registrypins.Pending {
				return errBuildPinState
			}
			if p.BindingUID == "" {
				if _, err := store.ObserveImportPod(ctx, p, evidence); err != nil {
					return err
				}
			} else if p.BindingUID != evidence.UID || p.BindingGeneration != evidence.Nonce {
				return errBuildPinState
			}
		}
		if status == sandbox.BuildReady && (result == nil || evidence.Phase != "Succeeded" || sandboximport.ValidateResult(*result, b.Import.Source, b.Import.Destination) != nil) {
			return errBuildPinState
		}
		err = h.importOperationWrite(ctx, t, b, buildDispatching, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
			cb.Import.Registry.State, cb.Import.Registry.Pod = buildTerminalObserved, &evidence
			cb.Status, cb.Reason, cb.Import.Result = status, sandbox.RedactBuildText(reason), result
			if status == sandbox.BuildReady {
				cb.Image = result.Image
				if cb.User == "" {
					cb.User = result.User
				}
				if cb.Workdir == "" {
					cb.Workdir = result.Workdir
				}
			}
			now := time.Now().UTC()
			cb.FinishedAt = &now
			return nil
		})
		if err != nil {
			return err
		}
	} else {
		if op.Pod == nil {
			return errBuildPinState
		}
		evidence = *op.Pod
	}
	pins, err := store.PinsForOperation(ctx, op.Operation)
	if err != nil {
		return err
	}
	for _, p := range pins {
		if p.State == registrypins.Bound {
			if p.Ref != b.Image || p.BindingUID != "template:"+t.ID+":"+b.BuildID || p.BindingGeneration != op.Operation.Generation {
				return errBuildPinState
			}
			continue
		}
		if p.State == registrypins.Released && b.Status == sandbox.BuildError {
			continue
		}
		if p.State != registrypins.Pending {
			return errBuildPinState
		}
		if b.Status == sandbox.BuildReady {
			_, err = store.ObserveBinding(ctx, p, registrypins.BindingEvidence{UID: "template:" + t.ID + ":" + b.BuildID, Generation: op.Operation.Generation, DigestRef: b.Image})
		} else {
			_, err = store.ReleaseImportTerminal(ctx, p, evidence)
		}
		if err != nil {
			return err
		}
	}
	return h.importOperationWrite(ctx, t, b, buildTerminalObserved, func(cur *sandboxTemplateDoc, cb *templateBuild) error {
		cb.Import.Registry.State = buildPinFinished
		if cb.Status == sandbox.BuildReady {
			if cur.Tags == nil {
				cur.Tags = map[string]string{}
			}
			for _, tag := range cb.Tags {
				cur.Tags[tag] = cb.BuildID
			}
		}
		return nil
	})
}

func (h *Handler) retireImportPins(ctx context.Context, ss *sandbox.Service, t *sandboxTemplateDoc) error {
	store, err := h.buildPinStore(ss.Config())
	if err != nil {
		return err
	}
	for _, b := range t.Builds {
		if b.Import == nil {
			continue
		}
		if buildUnsettled(b) || b.Import.Registry == nil || store == nil {
			return errBuildPinState
		}
		if importPinActive(b) {
			continue // no worker is left, but its outcome is unknown: the pins outlive the record
		}
		pins, err := store.PinsForOperation(ctx, b.Import.Registry.Operation)
		if err != nil {
			return err
		}
		for _, p := range pins {
			if p.State == registrypins.Released {
				continue
			}
			if p.State != registrypins.Bound {
				return errBuildPinState
			}
			// Each managed alias has its own bound receipt, and physical template deletion is held.
			if !t.ManagedImport {
				if held, err := h.retainedBuildReference(ctx, ss.Config(), t.ID, b.BuildID, p.Ref); err != nil || held {
					return errors.Join(errBuildPinState, err)
				}
			}
			if _, err := store.ReleaseBinding(ctx, p, registrypins.BindingEvidence{UID: p.BindingUID, Generation: p.BindingGeneration, DigestRef: p.Ref}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Freeze deletion under the same project/name lock as aliases and new imports.
// Physical I/O and pin release occur only after this tombstone is committed.
func (h *Handler) freezeTemplateDeletion(ctx context.Context, t *sandboxTemplateDoc) error {
	return h.sbTemplates.DB().WithTx(ctx, func(tc context.Context) error {
		if err := h.sbTemplates.DB().LockXact(tc, projectTemplateLock(t.ProjectID)); err != nil {
			return err
		}
		var cur sandboxTemplateDoc
		found, err := h.sbTemplates.GetForUpdate(tc, t.ID, &cur)
		if err != nil {
			return err
		}
		if !found || cur.ProjectID != t.ProjectID {
			return sandbox.ErrNotFound
		}
		for _, b := range cur.Builds {
			if t.Kind == "snapshot" && snapshotCapturing(&b) {
				return errSnapshotCapturing // its upload would store the layer after the record of it is gone
			}
			if b.Import != nil && b.Import.Registry != nil && b.Import.Registry.SourceHold != nil || buildUnsettled(b) || b.Status == sandbox.BuildBuilding && t.Kind != "snapshot" || b.CancelRequested {
				return errBuildPinState
			}
		}
		cur.Deleting = true
		_, err = h.sbTemplates.Replace(tc, cur.ID, &cur)
		if err == nil {
			*t = cur
		}
		return err
	})
}
