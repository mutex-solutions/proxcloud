package main

import (
	"context"
	"errors"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

func wireMetalMachines(cfg *config.Config, runner *metal.Maintainer, api *adminapi.Handler, projects *project.Handler,
	cloudRows *cloud.Repo, services *externalservice.Service, pveFor func(*externalservice.ExternalService) (*pve.Service, error),
	holdSDN func(context.Context) (context.Context, func(), bool, error)) error {
	site := cfg.MetalSite
	if site == nil || site.Hosts == nil && site.Rental == nil {
		return nil
	}
	if runner.Engine == nil {
		return errors.New("PROXCLOUD_METAL_SITE_FILE: machine jobs need an install engine")
	}
	if site.Hosts != nil {
		hosts := &metal.HostService{Runner: runner, ReadOnly: cfg.Jobs.MaintenanceOff}
		if !hosts.ReadOnly {
			runner.Hosts = (*metal.HostSite)(site.Hosts)
			media, err := metal.NewHostMedia(*runner.Hosts, cfg.Encryption.DefaultKey)
			if err != nil {
				return err
			}
			runner.HostMedia, runner.Fleet = media, metal.Fleet{Services: services}
			wireHostProbe(hosts, services, pveFor, holdSDN, site.Hosts.TestTarget)
			projects.SetMetalHosts(runner)
		}
		api.SetMetalHosts(hosts)
	}
	if rental := site.Rental; rental != nil && !cfg.Jobs.MaintenanceOff {
		net := metalServiceNetwork(rental.Service)
		classes := metalClasses(rental.Classes)
		runner.Network, runner.Qualified = net, projects.CheckMetalMachine
		runner.Rows = metal.CloudRows{Cloud: cloudRows, Classes: classes}
		runner.Port = func(ctx context.Context, m metal.Machine, work metal.Maintenance, off func(context.Context) error) (metal.ServicePort, error) {
			return projects.MetalMaintenancePort(ctx, net, m, work, off)
		}
		runner.Customer = func(ctx context.Context, _ metal.Machine, b metal.NetworkBinding, off func(context.Context) error) (metal.CustomerPort, error) {
			return projects.MetalRentalPort(ctx, b, off)
		}
		runner.Renew, runner.Images, runner.DNS = projects.RenewMetalPort, metalImages(rental.Images), rental.DNS
		if rental.ISOBaseURL != "" {
			iso, err := metal.NewISO(rental.ISOBaseURL, cfg.Self.APIBaseURL, cfg.Encryption.DefaultKey, projects.OpenInstallISO)
			if err != nil {
				return err
			}
			runner.ISO = iso
		}
		api.SetMetalMaintenance(runner)
		api.SetMetalBIOS(runner)
		rentals := project.MetalRentals{Runner: runner, Classes: classes, Orders: cfg.MetalOrderEnabled}
		for _, i := range rental.Images {
			rentals.Images = append(rentals.Images, project.MetalImage{ID: i.Slug, Name: i.Name, GPU: i.GPU})
		}
		projects.SetMetalRentals(rentals)
	}
	return nil
}

func wireHostProbe(hosts *metal.HostService, services *externalservice.Service,
	pveFor func(*externalservice.ExternalService) (*pve.Service, error), holdSDN func(context.Context) (context.Context, func(), bool, error), target string) {
	provider := func(ctx context.Context, id string) (*externalservice.ExternalService, *pve.Service, error) {
		es, err := services.Get(ctx, id)
		if err != nil || !es.IsProxmox() {
			return nil, nil, errors.New("could not read the Proxmox provider")
		}
		portal, err := pveFor(es)
		if err != nil {
			return nil, nil, err
		}
		// Preserve the SDN apply guard of the regular service. Only the host workflow bypasses the placement gate.
		cfg := es.PVEConfig()
		cfg.ClosedNodes = nil
		portal.C, err = pve.New(cfg)
		return es, portal, err
	}
	hosts.Provider = func(ctx context.Context, id string) (*externalservice.ExternalService, *pve.Client, error) {
		es, portal, err := provider(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		return es, portal.C, nil
	}
	hosts.RunTest = func(ctx context.Context, host metal.Host, save func(metal.HostTest) error) {
		es, portal, err := provider(ctx, host.ServiceID)
		if err != nil {
			_ = save(metal.HostTest{State: platformlife.ProbeError, Message: "Could not connect to the Proxmox provider for the test"})
			return
		}
		platformlife.RunHostProbe(ctx, platformlife.HostProbe{
			Machine: host.ID, Node: host.Node, Address: host.Address, Target: target, Provider: es, Portal: portal, SDNLock: holdSDN,
			Save: func(_ context.Context, p *platformlife.TenantProbe) error {
				return save(metal.HostTest{State: p.State, Step: p.Step, Message: p.Message, Left: p.Left})
			},
		})
	}
}
