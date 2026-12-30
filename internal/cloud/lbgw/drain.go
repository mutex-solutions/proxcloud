package lbgw

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

const DrainPath = "/lb/v1/drain"

// DrainIdentity binds the owner reference of the ProxmoxMachine to a deleting Machine
// from the management API. A recycled name alone is not an identity.
type DrainIdentity struct {
	Namespace      string `json:"namespace"`
	Machine        string `json:"machine"`
	MachineUID     string `json:"machineUID"`
	Infrastructure string `json:"infrastructure"`
	ProviderID     string `json:"providerID"`
}

type DrainTarget struct {
	DrainIdentity
	Address string `json:"address"`
}

type drainReader interface {
	LBDrainWait(context.Context, *Credential, DrainIdentity) bool
}

func (h *Handler) serveDrain(w http.ResponseWriter, r *http.Request, cred *Credential) {
	var id DrainIdentity
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err != nil || r.Method != http.MethodPost || r.URL.RawQuery != "" || d.Decode(&id) != nil || d.Decode(new(any)) != io.EOF ||
		id.Namespace != "pc-"+cred.ProjectID || !uidRe.MatchString(id.MachineUID) || !nameRe.MatchString(id.Machine) || !nameRe.MatchString(id.Infrastructure) || id.ProviderID == "" {
		http.Error(w, "invalid drain identity", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	h.mu.Lock()
	if h.drainWaits == nil {
		h.drainWaits = make(map[string]bool)
	}
	if h.drainWaits[cred.ID] || len(h.drainWaits) >= 8 {
		h.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		return
	}
	h.drainWaits[cred.ID] = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.drainWaits, cred.ID)
		h.mu.Unlock()
	}()
	reader, ok := h.Portal.(drainReader)
	if ok && reader.LBDrainWait(ctx, cred, id) && ctx.Err() == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusAccepted) // not confirmed; never a veto
}
