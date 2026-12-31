package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// MetalSite is the operator's description of the one Metal location of this installation (docs/metal-a.md, "Site
// file"). Wire is all that operator-attached machines need. Engine is the install engine and Rental what self-service
// installs use; each is optional and complete when present. The file names secrets by path, it holds none.
type MetalSite struct {
	Site      string       `json:"site"`      // region, as in a machine's identity
	ServiceID string       `json:"serviceId"` // the Proxmox provider
	Wire      MetalWire    `json:"wire"`
	Engine    *MetalEngine `json:"engine,omitempty"`
	Rental    *MetalRental `json:"rental,omitempty"`
}

type MetalWire struct {
	Bridge       string `json:"bridge"`
	MTU          int    `json:"mtu"`
	PortTemplate string `json:"portTemplate"` // image slug a port VM is cloned from
	PortStorage  string `json:"portStorage"`
}

type MetalEngine struct {
	URL          string `json:"url"`
	CAFile       string `json:"caFile,omitempty"`
	Username     string `json:"username,omitempty"`
	PasswordFile string `json:"passwordFile,omitempty"`
}

type MetalRental struct {
	Service    MetalServiceNetwork `json:"service"`
	DNS        []string            `json:"dns"`
	Images     []MetalImage        `json:"images"`
	Classes    []MetalClass        `json:"classes"`
	ISOBaseURL string              `json:"isoBaseURL"` // optional: where the engine and the BMCs reach this API, for a customer's ISO
}

// MetalServiceNetwork is the install and cleaning network, never a customer's.
type MetalServiceNetwork struct {
	Bridge        string   `json:"bridge"`
	CIDR          string   `json:"cidr"`
	Gateway       string   `json:"gateway"`
	AgentFirst    string   `json:"agentFirst"` // addresses the install agent may take
	AgentLast     string   `json:"agentLast"`
	Allow         []string `json:"allow"` // agent API and install media, ip:port
	ConductorCIDR string   `json:"conductorCidr"`
}

type MetalImage struct {
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	Source string `json:"source"`
	SHA256 string `json:"sha256"`
	Format string `json:"format"`
	GPU    bool   `json:"gpu"` // approved for machines with GPU cards
}

type MetalClass struct {
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	VCPUs  int    `json:"vcpus"`
	RAMMB  int    `json:"ramMb"`
	DiskGB int    `json:"diskGb"`
	// Optional: the GPUs of each machine, and the recorded profile that its cards must match.
	GPUModel          string `json:"gpuModel"`
	GPUCount          int    `json:"gpuCount"`
	GPUProfile        string `json:"gpuProfile"`
	GPUProfileVersion int    `json:"gpuProfileVersion"`
}

const metalImageRoot = "file:///artifacts/os-images/" // what the engine package may read

var (
	metalID     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	metalBridge = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{1,14}$`)
	metalSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func loadMetalSite(file string) (*MetalSite, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields() // a mistyped field must not read as an absent one
	var s MetalSite
	if err := d.Decode(&s); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errors.New("more than one JSON document")
	}
	return &s, s.validate()
}

func (s *MetalSite) validate() error {
	var bad error
	check := func(ok bool, field, want string) {
		if !ok && bad == nil {
			bad = fmt.Errorf("%s must be %s", field, want)
		}
	}
	id := func(v, field string) { check(metalID.MatchString(v), field, "an identifier") }
	id(s.Site, "site")
	id(s.ServiceID, "serviceId")
	check(metalBridge.MatchString(s.Wire.Bridge), "wire.bridge", "a bridge name")
	check(s.Wire.MTU >= 1280 && s.Wire.MTU <= 9216, "wire.mtu", "between 1280 and 9216")
	id(s.Wire.PortTemplate, "wire.portTemplate")
	id(s.Wire.PortStorage, "wire.portStorage")
	if e := s.Engine; e != nil {
		u, err := url.Parse(e.URL)
		check(err == nil && u.Scheme == "https" && u.Host != "", "engine.url", "an https origin")
		check(filepath.IsAbs(e.CAFile), "engine.caFile", "an absolute path")
		check(e.Username != "", "engine.username", "set")
		check(filepath.IsAbs(e.PasswordFile), "engine.passwordFile", "an absolute path")
	}
	if r := s.Rental; r != nil {
		check(s.Engine != nil, "engine", "set: rental needs it")
		n := r.Service
		check(metalBridge.MatchString(n.Bridge) && n.Bridge != s.Wire.Bridge, "rental.service.bridge", "a bridge name other than wire.bridge")
		cidr, err := netip.ParsePrefix(n.CIDR)
		check(err == nil && cidr.Addr().Is4() && cidr == cidr.Masked(), "rental.service.cidr", "an IPv4 network")
		inside := func(v, field string) netip.Addr {
			a, err := netip.ParseAddr(v)
			check(err == nil && cidr.IsValid() && cidr.Contains(a), field, "an address of rental.service.cidr")
			return a
		}
		gateway := inside(n.Gateway, "rental.service.gateway")
		first, last := inside(n.AgentFirst, "rental.service.agentFirst"), inside(n.AgentLast, "rental.service.agentLast")
		check(!last.Less(first), "rental.service.agentLast", "agentFirst or after it")
		check(gateway.Less(first) || last.Less(gateway), "rental.service.gateway", "outside agentFirst to agentLast")
		check(len(n.Allow) > 0, "rental.service.allow", "the agent API and media addresses as ip:port")
		for _, v := range n.Allow {
			a, err := netip.ParseAddrPort(v)
			check(err == nil && a.Port() != 0, "rental.service.allow", "the agent API and media addresses as ip:port")
		}
		conductor, err := netip.ParsePrefix(n.ConductorCIDR)
		check(err == nil && conductor.Bits() > 0, "rental.service.conductorCidr", "the network the engine calls agents from")
		check(len(r.DNS) > 0, "rental.dns", "a list of resolver addresses")
		for _, v := range r.DNS {
			_, err := netip.ParseAddr(v)
			check(err == nil, "rental.dns", "a list of resolver addresses")
		}
		check(len(r.Images) > 0, "rental.images", "a list of images")
		seen := map[string]bool{}
		for i, m := range r.Images {
			at := fmt.Sprintf("rental.images[%d].", i)
			id(m.Slug, at+"slug")
			check(!seen[m.Slug] && m.Slug != "iso", at+"slug", "unique, and not iso")
			seen[m.Slug] = true
			check(m.Name != "", at+"name", "set")
			name := strings.TrimPrefix(m.Source, metalImageRoot)
			check(name != m.Source && name != "" && path.Clean("/"+name) == "/"+name, at+"source", "a file below "+metalImageRoot)
			check(metalSHA256.MatchString(m.SHA256), at+"sha256", "64 lowercase hexadecimal digits")
			check(m.Format == "qcow2" || m.Format == "raw", at+"format", "qcow2 or raw")
		}
		if r.ISOBaseURL != "" {
			u, err := url.Parse(r.ISOBaseURL)
			check(err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && r.ISOBaseURL == u.Scheme+"://"+u.Host, "rental.isoBaseURL", "an http or https origin")
		}
		check(len(r.Classes) > 0, "rental.classes", "a list of machine classes")
		clear(seen)
		for i, c := range r.Classes {
			at := fmt.Sprintf("rental.classes[%d].", i)
			id(c.Slug, at+"slug")
			check(!seen[c.Slug], at+"slug", "unique")
			seen[c.Slug] = true
			check(c.Name != "", at+"name", "set")
			check(c.VCPUs > 0, at+"vcpus", "above 0")
			check(c.RAMMB > 0, at+"ramMb", "above 0")
			check(c.DiskGB > 0, at+"diskGb", "above 0")
			check(c.GPUCount >= 0 && c.GPUCount <= 64 && (c.GPUCount > 0) == (c.GPUModel != ""), at+"gpuCount", "1 to 64 with a gpuModel, absent without one")
			if c.GPUModel != "" {
				id(c.GPUModel, at+"gpuModel")
			}
			if c.GPUProfile != "" {
				id(c.GPUProfile, at+"gpuProfile")
				check(c.GPUCount > 0, at+"gpuProfile", "absent without a gpuModel")
			}
			check(c.GPUProfileVersion >= 0 && (c.GPUProfileVersion > 0) == (c.GPUProfile != ""), at+"gpuProfileVersion", "above 0 with a gpuProfile, absent without one")
		}
	}
	return bad
}
