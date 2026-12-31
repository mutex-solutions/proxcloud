package pve

import (
	"context"
	"math"
	"slices"
	"strings"
)

const (
	MediaBIOS       = "bios"
	MediaUEFI       = "uefi"
	MediaWindows    = "windows11"
	mediaUEFITag    = "pc-ovmf"
	mediaWindowsTag = "pc-win11"
)

// A provider preference can only narrow the physical qualification matrix.
// S4 is independent of S6; neither a known firmware nor a provider setting
// qualifies a hardware combination. Add cells only after physical validation.
type MediaHardware struct {
	Profile    string `json:"profile"`
	Compatible bool   `json:"compatible"`
}

var mediaQualifiedHardware = map[MediaBuild]map[MediaHardware]bool{
	{Version: "9.3.1", Release: "9.3", RepoID: "4cbab754a7da645d"}: {
		{Profile: MediaBIOS, Compatible: false}: true,
		{Profile: MediaBIOS, Compatible: true}:  true,
		{Profile: MediaUEFI, Compatible: false}: true,
		{Profile: MediaUEFI, Compatible: true}:  true,
	},
}

// Every pair a build can qualify, the default device set of a profile first.
var mediaHardwareAll = []MediaHardware{{MediaBIOS, false}, {MediaBIOS, true}, {MediaUEFI, false}, {MediaUEFI, true}, {MediaWindows, true}, {MediaWindows, false}}

type MediaProfiles struct{ BIOS, UEFI, Windows bool }

// Qualified lists the S4-qualified pairs of the build that the operator's
// settings permit. It says nothing about S6 or about storage on a node.
func (p MediaProfiles) Qualified(b MediaBuild) (out []MediaHardware) {
	for _, h := range mediaHardwareAll {
		if p.permits(h) && mediaQualifiedHardware[b][h] {
			out = append(out, h)
		}
	}
	return out
}

func (p MediaProfiles) permits(h MediaHardware) bool {
	switch h.Profile {
	case MediaBIOS:
		return p.BIOS
	case MediaUEFI:
		return p.UEFI
	case MediaWindows:
		return p.Windows
	}
	return false
}

func (s *Service) supportsMedia(n MediaNodeCheck, h MediaHardware) bool {
	return n.Node != "" && n.Problem == "" && s.MediaProfiles.permits(h) && mediaQualifiedHardware[n.Build][h]
}

// InstallHardware returns exact pairs, not independent lists that the client
// might combine into a configuration no node can run.
func (s *Service) InstallHardware(nodes []MediaNodeCheck, bootNodes map[string]bool) []MediaHardware {
	out := []MediaHardware{}
	for _, h := range mediaHardwareAll {
		if slices.ContainsFunc(nodes, func(n MediaNodeCheck) bool { return bootNodes[n.Node] && s.supportsMedia(n, h) }) {
			out = append(out, h)
		}
	}
	return out
}

func (m *MediaInstall) hardware() MediaHardware { return MediaHardware{m.Profile, m.Compatible} }

func (m *MediaInstall) profileTag() string {
	if m.Profile == MediaWindows {
		return mediaWindowsTag
	}
	if m.Profile == MediaUEFI {
		return mediaUEFITag
	}
	return ""
}

func mediaHardwareOf(tags string) MediaHardware {
	h := MediaHardware{Profile: MediaBIOS, Compatible: HasTag(tags, mediaCompatibleTag)}
	if HasTag(tags, mediaUEFITag) {
		h.Profile = MediaUEFI
	}
	if HasTag(tags, mediaWindowsTag) {
		h.Profile = MediaWindows
	}
	return h
}

// State volumes are not detachable VOLUMEs. Reserve one whole GiB per
// allocation, including storage rounding, without inflating the root disk.
func MediaStateGiB(profile string) int {
	switch profile {
	case MediaUEFI:
		return 1
	case MediaWindows:
		return 2
	}
	return 0
}

func (m *MediaInstall) DiskDemand(root int) (int, error) {
	if m == nil {
		return root, nil
	}
	extra := MediaStateGiB(m.Profile)
	if root <= 0 || int64(root) > (math.MaxInt64>>30)-int64(extra) {
		return 0, conflictf("The requested boot and firmware disks are too large")
	}
	return root + extra, nil
}

func mediaStateOf(cfg VMConfig) int {
	if MediaServerID(cfg.Str("tags")) == "" {
		return 0
	}
	return MediaStateGiB(mediaHardwareOf(cfg.Str("tags")).Profile)
}

func sameInstallFirmware(a, b VMConfig) bool {
	for _, key := range []string{"bios", "efidisk0", "tpmstate0", "ostype"} {
		if a.Str(key) != b.Str(key) {
			return false
		}
	}
	return true
}

func (m *MediaInstall) firmware(params map[string]string, store string) {
	if m.Profile == MediaBIOS {
		return
	}
	keys := "0"
	if m.Profile == MediaWindows {
		keys = "1"
		params["ostype"] = "win11"
		params["tpmstate0"] = store + ":0,version=v2.0"
	}
	params["bios"] = "ovmf"
	params["efidisk0"] = store + ":0,efitype=4m,pre-enrolled-keys=" + keys
}

// Validate the exact non-detachable disks PVE allocated. A size, filename or
// VMID alone is not ownership. In particular an EFI disk is never a CD or a
// substitute for the root. Validate options without accepting duplicate keys.
func mediaStateVolumes(cfg VMConfig, h MediaHardware, store string) (map[string]int64, error) {
	bad := conflictf("The server's firmware disks do not match its ISO hardware profile")
	if h.Profile == MediaBIOS {
		if cfg.Str("bios") != "" && cfg.Str("bios") != "seabios" || cfg.Str("efidisk0") != "" || cfg.Str("tpmstate0") != "" {
			return nil, bad
		}
		return nil, nil
	}
	win := h.Profile == MediaWindows
	if !win && h.Profile != MediaUEFI || cfg.Str("bios") != "ovmf" || store == "" || win != (cfg.Str("tpmstate0") != "") || win && cfg.Str("ostype") != "win11" {
		return nil, bad
	}
	state := map[string]int64{}
	for _, slot := range []string{"efidisk0", "tpmstate0"} {
		if slot == "tpmstate0" && !win {
			continue
		}
		raw := cfg.Str(slot)
		vol := diskVol(raw)
		n, ok := diskSizeBytes(raw)
		if !ok || n > efiTargetBytes || slotStorage(vol) != store || !validStagingVolume(vol) || state[vol] != 0 || configHasVolume(cfg, vol) {
			return nil, bad
		}
		opts := map[string]string{}
		for _, field := range strings.Split(raw, ",")[1:] {
			key, val, ok := strings.Cut(field, "=")
			if !ok || val == "" || key == "" || opts[key] != "" || key == "file" || key == "media" || key == "backup" && val != "1" {
				return nil, bad
			}
			opts[key] = val
		}
		if slot == "efidisk0" {
			keys := opts["pre-enrolled-keys"]
			if opts["efitype"] != "4m" || win && keys != "1" || !win && keys != "" && keys != "0" {
				return nil, bad
			}
		} else if opts["version"] != "v2.0" {
			return nil, bad
		}
		state[vol] = n
	}
	return state, nil
}

func (s *Service) verifyMediaState(ctx context.Context, node string, id int, cfg VMConfig, h MediaHardware, store string) error {
	state, err := mediaStateVolumes(cfg, h, store)
	if err != nil || len(state) == 0 {
		return err
	}
	rows, err := s.C.StorageContents(ctx, node, store, "images", id)
	if err != nil {
		return err
	}
	for vol, size := range state {
		found := false
		for _, r := range rows {
			if r.VolID != vol {
				continue
			}
			if found || r.VMID != id || r.Size != size || r.Content != "images" || r.Parent != "" {
				return conflictf("The firmware disk ownership or size changed")
			}
			found = true
		}
		if !found {
			return conflictf("The firmware disk could not be verified on its storage")
		}
	}
	return nil
}

func (s *Service) verifyInstalledState(ctx context.Context, node string, id int, cfg VMConfig) error {
	if mediaStateOf(cfg) == 0 {
		return nil
	}
	return s.verifyMediaState(ctx, node, id, cfg, mediaHardwareOf(cfg.Str("tags")), slotStorage(diskVol(cfg.Str("efidisk0"))))
}

// Recovery cannot change an installed VM's firmware, compatibility mode or
// claim owner. A failed restore can leave only a cut-down config, in which
// case the archive itself still has to describe a consistent profile.
func mediaRestoreConflict(cur, target VMConfig) string {
	if mediaStateOf(cur) == 0 && mediaStateOf(target) == 0 {
		return ""
	}
	old, next := cur.Str("tags"), target.Str("tags")
	if !restoreCutDown(cur) && (MediaServerID(old) != MediaServerID(next) || mediaHardwareOf(old) != mediaHardwareOf(next)) {
		return "The recovery point belongs to a different ISO hardware profile"
	}
	if _, err := mediaStateVolumes(target, mediaHardwareOf(next), slotStorage(diskVol(target.Str("efidisk0")))); err != nil {
		return "The recovery point does not contain the required firmware disks"
	}
	return ""
}
