package project

import (
	"cmp"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/ssh"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// MetalRentals are the physical servers that customers rent themselves, at the site of SetMetalSite.
type MetalRentals struct {
	Runner  *metal.Maintainer
	Classes []metal.Class
	Images  []MetalImage
	Orders  bool          // without it nothing new is offered; what is rented can still be seen, switched and returned
	OpenURL media.OpenURL // of an ISO, for tests
}

type MetalImage struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	GPU  bool   `json:"gpu,omitempty"` // approved for a class with GPUs, which takes no other image
}

func (h *Handler) SetMetalRentals(m MetalRentals) { h.metalRentals = &m }

func (h *Handler) bareMetalRoutes(r chi.Router) {
	const base = "/project/{id}/baremetal"
	read, write := rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceManage
	r.Get(base+"/offers", h.bareMetal(read, h.bareMetalOffers))
	r.Get(base, h.bareMetal(read, h.bareMetalList))
	r.Post(base, h.bareMetal(write, h.bareMetalOrder))
	r.Get(base+"/{server}", h.bareMetal(read, h.bareMetalGet))
	r.Post(base+"/{server}/power", h.bareMetal(write, h.bareMetalPower))
	r.Delete(base+"/{server}", h.bareMetal(write, h.bareMetalReturn))
	h.metalISORoutes(r, base)
}

type bareMetalRoute func(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project) error

func (h *Handler) bareMetal(perm string, serve bareMetalRoute) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := h.principal(w, r)
		if !ok {
			return
		}
		proj, ok := h.project(w, r, u, perm)
		if !ok {
			return
		}
		err := error(httpx.NotFound("Physical servers are not offered here"))
		if h.metalRentals != nil && h.metalSite != nil && h.metalNetwork != nil {
			err = serve(w, r, u, proj)
		}
		if err != nil {
			h.fail(w, bareMetalErr(proj, err))
		}
	}
}

// bareMetalErr says in the customer's words why the ledger refused. Its own words are for the operator.
func bareMetalErr(proj *Project, err error) error {
	for _, m := range []struct {
		is  error
		say error
	}{
		{metal.ErrNotApproved, httpx.Forbidden("This project is not approved for physical servers. Ask your platform operator")},
		{metal.ErrLimit, conflict("This project rents as many physical servers as it may. Return one, or ask your platform operator for more")},
		{metal.ErrNoStock, conflict("No server of this class is free now")},
		{metal.ErrSiteBusy, conflict("This location is preparing as many servers as it can at one time. Try again later").WithRetryAfter(600)},
		{metal.ErrOnHold, conflict("New work on physical servers is on hold at this location. Try again later")},
		{metal.ErrAddressTaken, conflict("Another server got the address first. Try again")},
		{metal.ErrNotRunning, conflict("Only a delivered server without a fault can be switched")},
		{metal.ErrBusy, conflict("Other work on this server is not finished. Try again in a moment").WithRetryAfter(30)},
		{metal.ErrSuspended, errProjectDisabled(proj)},
		{metal.ErrNotFound, httpx.NotFound("The physical server was not found")},
		{metal.ErrInvalid, httpx.BadRequest("The request for a physical server is not valid")},
		{metal.ErrConflict, conflict("The project or the server changed meanwhile. Reload and try again")},
	} {
		if errors.Is(err, m.is) {
			return m.say
		}
	}
	return err
}

// --- offers ---

type BareMetalClass struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	VCPUs     int           `json:"vcpus"`
	RAMMB     int           `json:"ramMb"`
	DiskGB    int           `json:"diskGb"`
	GPUModel  string        `json:"gpuModel,omitempty"`
	GPUCount  int           `json:"gpuCount,omitempty"`
	Available bool          `json:"available"`
	Currency  string        `json:"currency,omitempty"`
	Monthly   jsonv1.Number `json:"monthlyPrice,omitempty"` // as in the price preview; absent when nothing has a price here
}

type BareMetalNetwork struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	CIDR string `json:"cidr,omitempty"`
}

type BareMetalOffers struct {
	Classes  []BareMetalClass   `json:"classes"`
	Images   []MetalImage       `json:"images"`
	Networks []BareMetalNetwork `json:"networks"`
	Limit    int32              `json:"limit"`
	Used     int                `json:"used"`
}

// bareMetalAdmit is what an order needs whatever it asks for.
func (h *Handler) bareMetalAdmit(ctx context.Context, proj *Project) (int32, *externalservice.ExternalService, error) {
	if !h.metalRentals.Orders {
		return 0, nil, httpx.NotFound("Physical servers cannot be ordered here now")
	}
	limit, err := h.metalNetwork.ProjectLimit(ctx, proj.ID)
	if err != nil {
		return 0, nil, err
	}
	es, err := h.esSvc.Get(ctx, h.metalSite.ServiceID)
	if err != nil && !errors.Is(err, externalservice.ErrNotFound) {
		return 0, nil, err
	}
	if err != nil || !proj.HasService(es.ID) || h.pveRegion(proj, es) != h.metalSite.Site {
		return 0, nil, conflict("This project does not use the location of the physical servers")
	}
	return limit, es, nil
}

func (h *Handler) bareMetalOffers(w http.ResponseWriter, r *http.Request, _ *user.User, proj *Project) error {
	ctx := r.Context()
	limit, es, err := h.bareMetalAdmit(ctx, proj)
	if err != nil {
		return err
	}
	rented, err := h.metalNetwork.Rentals(ctx, proj.ID)
	if err != nil {
		return err
	}
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeNetwork)
	if err != nil {
		return err
	}
	images, err := h.bareMetalImages(ctx, proj, es)
	if err != nil {
		return err
	}
	out := BareMetalOffers{Classes: []BareMetalClass{}, Images: images, Networks: []BareMetalNetwork{}, Limit: limit, Used: len(rented)}
	for _, c := range h.metalRentals.Classes {
		price, priced, err := h.bareMetalPrice(ctx, proj, c)
		if err != nil {
			return err
		}
		if priced {
			free, err := h.metalNetwork.StockNodes(ctx, h.metalSite.Site, c.Slug)
			if err != nil {
				return err
			}
			offer := BareMetalClass{ID: c.Slug, Name: c.Name, VCPUs: c.VCPUs, RAMMB: c.RAMMB, DiskGB: c.DiskGB,
				GPUModel: cloud.NormalizeGPUAlias(c.GPUModel), GPUCount: c.GPUCount, Available: len(free) > 0, Currency: price.Currency}
			for _, month := range price.BillingCycles {
				offer.Monthly = month.Value
			}
			out.Classes = append(out.Classes, offer)
		}
	}
	cfg := es.PVENetworkConfig()
	for i := range rows {
		n, _ := rows[i].Data["network"].(map[string]any)
		cidr := strAny(n["cidr"])
		if metalNetworkRowOK(&rows[i], proj.ID, h.metalSite.Site) && metalSubnetEligible(cfg, metal.NetworkRequest{VNet: rows[i].ExternalID, CIDR: cidr}) {
			out.Networks = append(out.Networks, BareMetalNetwork{ID: rows[i].ExternalID, Name: cmp.Or(strAny(n["name"]), rows[i].ExternalID), CIDR: cidr})
		}
	}
	httpx.OK(w, out)
	return nil
}

// bareMetalPrice rates a class as its delivered server will be. A project that is billed gets no class without a price:
// it would run for nothing. Where nobody is billed, nothing has a price.
func (h *Handler) bareMetalPrice(ctx context.Context, proj *Project, c metal.Class) (price pricingResourceDTO, priced bool, err error) {
	if h.billing == nil {
		return price, true, nil
	}
	profile, err := h.pricingProfile(ctx, proj)
	if err != nil || profile == nil {
		return price, err == nil, err
	}
	values := instanceValuesFromServer(&cloud.CloudResource{Type: cloud.TypeBaremetalServer, Data: c.ServerData()})
	price, err = h.priceResource(ctx, proj.ID, h.metalSite.ServiceID, h.metalSite.Site, profile, pricingResourceReq{ResourceType: "instance", Values: values})
	return price, price.rated, err
}

// --- order ---

type bareMetalRequest struct {
	Name         string `json:"name"`
	Class        string `json:"class"`
	Image        string `json:"image"`
	NetworkID    string `json:"networkId"`
	KeyName      string `json:"keyName"`
	SSHPublicKey string `json:"sshPublicKey"`
}

func (h *Handler) bareMetalOrder(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project) error {
	ctx := r.Context()
	key := r.Header.Get(IdempotencyKeyHeader)
	if len(r.Header.Values(IdempotencyKeyHeader)) != 1 || !validIdempotencyKey(key) {
		return httpx.BadRequest("An order needs an Idempotency-Key of 1 to 255 printable ASCII characters without spaces. Send the same one with a retry")
	}
	var in bareMetalRequest
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 32<<10), &in, json.RejectUnknownMembers(true)) != nil {
		return httpx.BadRequest("invalid request body")
	}
	in.SSHPublicKey = strings.TrimSpace(in.SSHPublicKey)
	if in.KeyName != "" && !allowsUnscopedAccess(ctx) {
		return httpx.Forbidden("SSH keys belong to the account. Send sshPublicKey.")
	}
	order := metal.RentalSelection{Site: h.metalSite.Site, Class: in.Class, Name: in.Name, Image: in.Image, Network: in.NetworkID, KeyName: in.KeyName, SSHKey: in.SSHPublicKey}
	requestID := idempotencyID(proj.ID, httpx.RC(ctx), key)
	// A repeat gets the first answer whatever changed since: the stock, the limit, the price or the key pair.
	prior, err := h.metalNetwork.RentalByRequest(ctx, proj.ID, requestID)
	if errors.Is(err, metal.ErrNotFound) {
		placed, refused := h.placeBareMetal(ctx, u, proj, order, requestID)
		if refused == nil {
			h.writeBareMetal(ctx, w, http.StatusAccepted, placed)
			return nil
		}
		// A repeat that ran beside its first request must not be refused for what that one just took: the last machine, the
		// project's limit or its cards.
		if prior, err = h.metalNetwork.RentalByRequest(ctx, proj.ID, requestID); errors.Is(err, metal.ErrNotFound) {
			return refused
		}
	}
	if err != nil {
		return err
	}
	was := prior.Order
	if was.KeyName != "" {
		was.SSHKey = ""
	}
	if was != order {
		return httpx.NewError(http.StatusUnprocessableEntity, http.StatusUnprocessableEntity, "This Idempotency-Key was used with a different request")
	}
	w.Header().Set(IdempotencyReplayedHeader, "true")
	h.writeBareMetal(ctx, w, http.StatusAccepted, prior)
	return nil
}

// placeBareMetal takes machine, address and installation in one transaction. The live checks come before it, under the
// lock that keeps the networks as they are; none of them runs inside it.
func (h *Handler) placeBareMetal(ctx context.Context, u *user.User, proj *Project, order metal.RentalSelection, requestID string) (none metal.RentalView, err error) {
	if err := refuseNewUsage(proj); err != nil {
		return none, err
	}
	limit, es, err := h.bareMetalAdmit(ctx, proj)
	if err != nil {
		return none, err
	}
	if err := requireOffer(es, ""); err != nil {
		return none, err
	}
	images, err := h.bareMetalImages(ctx, proj, es)
	if err != nil {
		return none, err
	}
	rented, err := h.metalNetwork.Rentals(ctx, proj.ID)
	if err != nil {
		return none, err
	}
	if len(rented) >= int(limit) { // before the stock: the reason that the customer can change
		return none, metal.ErrLimit
	}
	class := slices.IndexFunc(h.metalRentals.Classes, func(c metal.Class) bool { return c.Slug == order.Class })
	image := slices.IndexFunc(images, func(i MetalImage) bool { return i.ID == order.Image })
	switch {
	case !metal.ValidHostName(order.Name):
		return none, httpx.BadRequest("The name must be a host name: 1 to 63 lowercase letters, digits and hyphens, with no hyphen at either end")
	case class < 0:
		return none, httpx.BadRequest("Unknown server class")
	case image < 0:
		return none, httpx.BadRequest("Unknown image")
	case order.Image == metal.ImageISO:
		if order.KeyName != "" || order.SSHKey != "" {
			return none, httpx.BadRequest("An installation from your own ISO takes no SSH key. Put it into the answer file of the installer")
		}
		if h.metalRentals.Classes[class].GPUCount > 0 { // its cards are checked before the delivery, which needs an approved image
			return none, httpx.BadRequest("A server with GPUs cannot be installed from your own ISO. Choose another image, or a class without GPUs")
		}
	case h.metalRentals.Classes[class].GPUCount > 0 && !images[image].GPU:
		return none, httpx.BadRequest("This image is not approved for servers with GPUs. Choose another image, or a class without GPUs")
	case (order.KeyName == "") == (order.SSHKey == ""):
		return none, httpx.BadRequest("Send either keyName or sshPublicKey: it is the only way to log in")
	}
	if order.KeyName != "" {
		if _, order.SSHKey, err = h.pveKeypair(ctx, h.metalSite.ServiceID, cmp.Or(u.ID, u.Sub), order.KeyName); err != nil {
			return none, err
		}
		if order.SSHKey == "" {
			return none, httpx.BadRequest("Keypair not found")
		}
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(order.SSHKey)); err != nil && order.Image != metal.ImageISO {
		return none, httpx.BadRequest("The SSH key is not a public key in the authorized_keys format")
	}
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, h.metalSite.ServiceID, order.Network)
	if err != nil {
		return none, err
	}
	if !metalNetworkRowOK(row, proj.ID, h.metalSite.Site) {
		return none, httpx.BadRequest("The network was not found in this project at the location of the physical servers")
	}
	if _, priced, err := h.bareMetalPrice(ctx, proj, h.metalRentals.Classes[class]); err != nil {
		return none, err
	} else if !priced {
		return none, conflict("This server class has no price yet, so it cannot be ordered. Ask your platform operator")
	}
	if h.publicIPs == nil || h.pveFor == nil {
		return none, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "IP allocation service not configured")
	}
	// In a transaction a missing table is an error, not an empty one.
	if err := h.publicIPs.col.Ensure(ctx); err != nil {
		return none, err
	}
	client := ctx
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), SDNRequestWait+30*time.Second)
	defer cancel()
	// The lease of the order is what the next check of the quota counts, so the quota stays locked until it is written.
	c := h.metalRentals.Classes[class]
	ctx, quotaDone, herr := h.admitGPUs(ctx, proj, es, c.GPUModel, c.GPUCount)
	if herr != nil {
		return none, herr
	}
	defer quotaDone()
	ctx, unlock, err := h.lockSDN(ctx, client, SDNRequestWait)
	if err != nil {
		return none, err
	}
	defer unlock()
	free, err := h.metalNetwork.StockNodes(ctx, order.Site, order.Class)
	if err != nil {
		return none, err
	}
	refused := error(metal.ErrNoStock)
	for _, node := range free {
		pool, current, err := h.metalPool(ctx, metal.NetworkRequest{ProjectID: proj.ID, ServiceID: h.metalSite.ServiceID, VNet: order.Network}, metal.Identity{Site: order.Site, ProxmoxNode: node})
		if err != nil {
			slog.WarnContext(ctx, "a physical server cannot be ordered now", "project", proj.ID, "network", order.Network, "node", node, "err", err)
			refused = conflict("A server cannot be connected to this network now. Choose another network, or ask your platform operator")
			continue
		}
		l, err := h.commitBareMetal(ctx, u, proj, order, requestID, node, pool, current)
		if errors.Is(err, metal.ErrNoStock) {
			refused = err
			continue
		}
		if err != nil {
			return none, err
		}
		x, err := h.metalNetwork.Rental(ctx, proj.ID, l.ID)
		if err == nil {
			h.bareMetalAudit(u, proj, "CLOUD_RESOURCE_CREATE", "", x)
		}
		return x, err
	}
	return none, refused
}

func (h *Handler) commitBareMetal(ctx context.Context, u *user.User, proj *Project, order metal.RentalSelection, requestID, node string, pool externalservice.PVEPublicNetwork, current func(context.Context) error) (l metal.Lease, err error) {
	db, s := h.cloud.DB(), h.metalNetwork
	inUse, err := h.publicIPs.inUse(ctx, h.metalSite.ServiceID, pool.ID, "")
	if err != nil {
		return l, err
	}
	for range publicIPAllocAttempts {
		err = db.WithTx(ctx, func(ctx context.Context) error {
			// The order of BindNetwork and of every writer of a provider: this lock, then the project.
			if err := db.LockXact(ctx, externalservice.PVEProvidersLock); err != nil {
				return err
			}
			var created bool
			var err error
			if l, created, err = s.ReserveClass(ctx, proj.ID, order, requestID, u.Sub, node); err != nil {
				return err
			}
			if !created { // the same request beside this one placed it: bareMetalOrder answers with that order
				return metal.ErrConflict
			}
			rows, err := h.publicIPs.InNetwork(ctx, h.metalSite.ServiceID, pool.ID)
			if err != nil {
				return err
			}
			used := slices.Clone(inUse)
			for _, a := range rows {
				used = append(used, a.IP)
			}
			ip, _, herr := pickPublicIP(pool, used)
			if herr != nil {
				return conflict("The network has no free address left")
			}
			in := metal.NetworkRequest{ProjectID: proj.ID, Generation: l.Generation, Revision: l.Revision, ServiceID: h.metalSite.ServiceID, VNet: pool.ID, CIDR: pool.CIDR, IP: ip}
			if _, _, err := s.BindNetwork(ctx, l.ID, in, pool.Gateway, u.Sub, current); err != nil {
				return err
			}
			if order.Image == metal.ImageISO {
				return nil // its answer file needs the address first: bareMetalISO installs it
			}
			_, _, err = h.metalRentals.Runner.Install(ctx, l.ID, u.Sub)
			return err
		})
		if !errors.Is(err, metal.ErrAddressTaken) {
			break
		}
	}
	return l, err
}

// --- what is rented ---

type BareMetalServer struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	State       string            `json:"state"`
	Step        string            `json:"step,omitempty"`      // of an installation or a return
	Power       metal.PowerAction `json:"power,omitempty"`     // absent when it is not known
	Operation   metal.PowerAction `json:"operation,omitempty"` // the power request under way
	Fault       string            `json:"fault,omitempty"`
	Class       string            `json:"class"`
	Image       string            `json:"image"`
	NetworkID   string            `json:"networkId"`
	KeyName     string            `json:"keyName,omitempty"`
	IP          string            `json:"ip,omitempty"`
	Gateway     string            `json:"gateway,omitempty"`
	CIDR        string            `json:"cidr,omitempty"`
	CreatedAt   time.Time         `json:"createdAt"`
	DeliveredAt *time.Time        `json:"deliveredAt,omitempty"` // the charge starts
	ReturnedAt  *time.Time        `json:"returnedAt,omitempty"`  // and ends
}

// bareMetalStep names the steps of the machine job for its customer.
func bareMetalStep(step string) string {
	name := strings.TrimPrefix(step, "install_")
	switch {
	case name == "deploy":
		return "writing_image"
	case name == "iso_insert":
		return "inserting_iso"
	case name == "iso_boot" || name == "iso_run":
		return "running_installer"
	case name == "iso_end" || name == "iso_eject" || name == "iso_start" || name == "iso_first_boot" || name == "iso_adopt":
		return "starting"
	case name == step && slices.Contains([]string{"enroll", "manage", "connect", "inspect", "erase", "verify", "power_off", "disconnect", "publish"}, step):
		return "erasing" // a return goes on with the steps of a preparation
	case name == step:
		return "disconnecting"
	case slices.Contains([]string{"enroll", "manage", "connect", "inspect", "provide"}, name):
		return "checking"
	case name == "start" || name == "first_boot":
		return "starting"
	}
	return "connecting"
}

func bareMetalViewOf(x metal.RentalView, power metal.PowerAction) BareMetalServer {
	o := x.Order
	v := BareMetalServer{ID: x.ID, Name: o.Name, Class: o.Class, Image: o.Image, NetworkID: o.Network, KeyName: o.KeyName, IP: x.IP, Gateway: x.Gateway, CIDR: x.CIDR,
		CreatedAt: x.CreatedAt, DeliveredAt: x.DeliveredAt, ReturnedAt: x.ReturnedAt}
	switch x.Phase {
	case metal.Delivered:
		v.State, v.Power, v.Operation = "delivered", power, x.Switching
		switch {
		case x.PortClosed:
			v.State, v.Fault = "suspended", "The server has no network now, because the project is not active. It is connected again when the project is"
		case x.NetworkDown:
			v.State, v.Fault = "network_down", "The network connection of the server is down or cannot be checked now. The server and its disks stay as they are, and it is connected again without your help"
		case x.PowerFailed:
			v.Fault = "The last power request did not succeed. Try again, or contact your platform operator"
		}
	case metal.DeliveryReturned:
		v.State = "returned"
	case metal.ReturnHeld, metal.Isolated:
		v.State, v.Step = "returning", bareMetalStep(x.Step)
	case metal.DeliveryHeld:
		v.State, v.Fault = "failed", "The installation failed and is not charged. Return the server, then order again"
		if x.DeliveredAt != nil {
			v.Fault = "The network connection of the server was changed from outside, so it was cut off and is no longer charged. Contact your platform operator"
		}
	default:
		v.State, v.Step = "installing", "waiting_for_iso"
		if x.Step != "" {
			v.Step = bareMetalStep(x.Step)
		}
	}
	return v
}

func (h *Handler) bareMetalViews(ctx context.Context, list ...metal.RentalView) []BareMetalServer {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	power, err := h.metalRentals.Runner.PowerStates(ctx, list...)
	if err != nil { // shown as not known
		slog.WarnContext(ctx, "physical servers: the engine did not tell their power", "err", err)
	}
	out := make([]BareMetalServer, len(list))
	for i, x := range list {
		out[i] = bareMetalViewOf(x, power[x.ID])
	}
	return out
}

func (h *Handler) writeBareMetal(ctx context.Context, w http.ResponseWriter, status int, x metal.RentalView) {
	httpx.Raw(w, status, httpx.Response[BareMetalServer]{Data: &h.bareMetalViews(ctx, x)[0]})
}

func (h *Handler) bareMetalList(w http.ResponseWriter, r *http.Request, _ *user.User, proj *Project) error {
	list, err := h.metalNetwork.Rentals(r.Context(), proj.ID)
	if err == nil {
		httpx.List(w, r, h.bareMetalViews(r.Context(), list...))
	}
	return err
}

func (h *Handler) bareMetalGet(w http.ResponseWriter, r *http.Request, _ *user.User, proj *Project) error {
	x, err := h.metalNetwork.Rental(r.Context(), proj.ID, chi.URLParam(r, "server"))
	if err == nil {
		h.writeBareMetal(r.Context(), w, http.StatusOK, x)
	}
	return err
}

func (h *Handler) bareMetalPower(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project) error {
	var in struct {
		Action metal.PowerAction `json:"action"`
	}
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 1<<10), &in, json.RejectUnknownMembers(true)) != nil || !slices.Contains([]metal.PowerAction{metal.PowerOn, metal.PowerOff, metal.PowerReboot}, in.Action) {
		return httpx.BadRequest("action must be on, off or reboot")
	}
	id := chi.URLParam(r, "server")
	created, err := h.metalRentals.Runner.Power(r.Context(), id, proj.ID, in.Action, u.Sub)
	return h.answerBareMetal(w, r, u, proj, id, "CLOUD_RESOURCE_ACTION", "POWER_"+strings.ToUpper(string(in.Action)), created, err)
}

// bareMetalReturn ends the rental and its charge, and has every disk erased. The caller names the server, so that a wrong
// id returns nothing.
func (h *Handler) bareMetalReturn(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project) error {
	id := chi.URLParam(r, "server")
	x, err := h.metalNetwork.Rental(r.Context(), proj.ID, id)
	if err != nil {
		return err
	}
	if r.URL.Query().Get("name") != x.Order.Name {
		return httpx.BadRequest("Confirm the return with the name of the server in ?name=. It erases every disk and cannot be undone")
	}
	_, created, err := h.metalRentals.Runner.Return(r.Context(), id, proj.ID, "", u.Sub)
	h.wakeMetalPorts()
	return h.answerBareMetal(w, r, u, proj, id, "CLOUD_RESOURCE_DELETE", "", created, err)
}

func (h *Handler) answerBareMetal(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, id, action, verb string, created bool, err error) error {
	if err != nil {
		return err
	}
	x, err := h.metalNetwork.Rental(r.Context(), proj.ID, id)
	if created {
		x.ID = id // also when it could not be read again
		h.bareMetalAudit(u, proj, action, verb, x)
	}
	if err == nil {
		h.writeBareMetal(r.Context(), w, http.StatusAccepted, x)
	}
	return err
}

func (h *Handler) bareMetalAudit(u *user.User, proj *Project, action, verb string, x metal.RentalView) {
	h.cloudResourceAudit(u, proj, action, verb, &cloud.CloudResource{ID: x.ID, ExternalID: x.ID, Type: cloud.TypeBaremetalServer, Data: map[string]any{"name": x.Order.Name}})
}
