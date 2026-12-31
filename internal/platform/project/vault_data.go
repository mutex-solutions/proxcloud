package project

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// The data plane never receives a root client, raw URL or caller headers.
type vaultData interface {
	vaultItemMetadata
	SetDeleted(context.Context, string, string, uint64, bool) error
	Destroy(context.Context, string, string, uint64, string, time.Time) error
	Read(context.Context, string, string, uint64) (vault.Secret, error)
	Write(context.Context, string, string, uint64, map[string]string) (uint64, error)
	Restore(context.Context, string, string, uint64, uint64) (uint64, error)
	CreateKey(context.Context, string, string) (vault.Key, error)
	RotateKey(context.Context, string, string, uint64) (vault.Key, error)
	SetMinDecryption(context.Context, string, string, uint64, uint64) (vault.Key, error)
	DeleteKey(context.Context, string, string, string, uint64) error
	Encrypt(context.Context, string, string, []byte) (vault.Ciphertext, error)
	Decrypt(context.Context, string, string, string) (vault.Plaintext, error)
}

// A current-version read (version zero) can only identify the version after Bao replies.
func (a *vaultAudit) readSecret(ctx context.Context, ns vaultData, token, path string, version uint64) (vault.Secret, error) {
	s, err := ns.Read(ctx, token, path, version)
	if err == nil {
		a.version = s.Version
	}
	return s, err
}

func (l *vaultQuota) execute(ctx context.Context, ns vaultData, child, service string, q vaultRequest, a *vaultAudit) (vaultAnswer, error) {
	if q.action == vaultRelease {
		return l.release(ctx, ns, service, q, a)
	}
	if q.action == vaultDestroy {
		// Do not repair or adopt an item on an irreversible request.
		slot, ok := l.Secrets[q.path]
		if !ok {
			return nil, vault.ErrNotFound
		}
		if slot.Pending || slot.ID != q.itemID || slot.CreatedAt.IsZero() {
			return nil, vault.ErrConflict
		}
	} else if err := l.repairSlot(ctx, ns, service, q, time.Now().UTC()); err != nil {
		return nil, err
	}
	// An ordinary stale UI must not leave an otherwise usable key pending.
	// Each operation also checks again immediately before the mutation.
	if q.action == vaultRotate || q.action == vaultKeyConfig || q.action == vaultKeyDelete {
		if s, found := l.Keys[q.key]; found && !s.Pending {
			k, err := ns.Key(ctx, child, q.key)
			if err != nil {
				return nil, err
			}
			if k.Latest != q.version {
				return nil, vault.ErrConflict
			}
		}
	}
	slot, err := l.admit(ctx, q, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	a.item = slot.ID
	var version uint64
	var key vault.Key
	switch q.action {
	case vaultKeys:
		keys := make([]vault.Key, 0, len(l.Keys))
		for _, name := range vaultNames(l.Keys) {
			k, err := ns.Key(ctx, child, name)
			if err != nil {
				return nil, err
			}
			keys = append(keys, k)
		}
		return func() any {
			return map[string]any{"keys": keys, "quarantined": append([]string{}, l.QuarantinedKeys...)}
		}, nil
	case vaultVersions:
		history, err := ns.History(ctx, child, q.path)
		view := struct {
			vault.History
			Item string `json:"itemId,omitempty"`
		}{History: history}
		if history.MatchesItem(slot.ID, slot.CreatedAt) {
			view.Item = slot.ID
		}
		return func() any { return view }, err
	case vaultReveal:
		s, err := a.readSecret(ctx, ns, child, q.path, q.version)
		return func() any { return map[string]any{"version": s.Version, "fields": s.Reveal()} }, err
	case vaultDelete, vaultUndo:
		version = q.version
		err = ns.SetDeleted(ctx, child, q.path, q.version, q.action == vaultDelete)
	case vaultDestroy:
		version = q.version
		err = ns.Destroy(ctx, child, q.path, version, slot.ID, slot.CreatedAt)
	case vaultWrite:
		version, err = ns.Write(ctx, child, q.path, q.cas, q.fields)
	case vaultRestore:
		version, err = ns.Restore(ctx, child, q.path, q.version, q.cas)
	case vaultCreate:
		key, err = ns.CreateKey(ctx, child, q.key)
	case vaultRotate:
		key, err = ns.RotateKey(ctx, child, q.key, q.version)
	case vaultKeyConfig:
		key, err = ns.SetMinDecryption(ctx, child, q.key, q.version, q.minimum)
	case vaultKeyDelete:
		if err := ns.DeleteKey(ctx, child, q.key, q.confirm, q.version); err != nil {
			return nil, err
		}
		if err := l.saveSlot(ctx, l.Keys, q.key, vaultSlot{}); err != nil {
			return nil, err
		}
		return func() any { return map[string]any{"name": q.key, "deleted": true} }, nil
	case vaultEncrypt:
		ciphertext, err := ns.Encrypt(ctx, child, q.key, q.plaintext)
		return func() any { return map[string]string{"ciphertext": ciphertext.Value()} }, err
	case vaultDecrypt:
		plaintext, err := ns.Decrypt(ctx, child, q.key, q.ciphertext)
		return func() any { return map[string][]byte{"plaintext": plaintext.Reveal()} }, err
	default:
		return nil, vault.ErrDenied
	}
	if err != nil {
		return nil, err
	}
	saved := slot
	switch {
	case q.key != "":
		slot.Version = key.Latest
	case q.action == vaultWrite || q.action == vaultRestore:
		slot.Version = version
	}
	if q.action == vaultWrite && slot.Pending {
		h, err := ns.History(ctx, service, q.path)
		if err != nil {
			return nil, err
		}
		if err := l.settleSecret(ctx, ns, service, q, slot, h); err != nil {
			return nil, err
		}
	} else if slot.Pending {
		if err := l.complete(ctx, q, slot); err != nil {
			return nil, err
		}
	} else if slot != saved {
		if err := l.saveSlot(ctx, l.Secrets, q.path, slot); err != nil {
			return nil, err
		}
	}
	if q.key != "" {
		a.version = key.Latest
		return func() any { return key }, nil
	}
	a.version = version
	return func() any { return map[string]uint64{"version": version} }, nil
}
