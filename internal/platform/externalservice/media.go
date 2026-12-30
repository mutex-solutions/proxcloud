package externalservice

import (
	"fmt"
	"regexp"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const OfferServerMedia = "server-media"

// PVEMedia is the operator's settings for customer install media. Upload and
// URL are source preferences, not proof that either is ready for customers.
type PVEMedia struct {
	Storage                           string
	Profiles                          pve.MediaProfiles
	StagingGiB, MaxGiB, MaxPerProject int
	URLMaxHours                       int
	Upload, URL                       bool
}

// PVEMediaFenceConfig uses the dedicated CAPMOX credential if the operator has
// provided it for this Check, never the portal credential under another ID.
func (e *ExternalService) PVEMediaFenceConfig() pve.Config {
	cfg := e.PVEConfig()
	cfg.TokenID = pve.CAPITokenID
	cfg.Secret = str(e.secretMap()["mediaCAPITokenSecret"])
	return cfg
}

func (e *ExternalService) PVEMediaSettings() PVEMedia {
	m, _ := e.Config["media"].(map[string]any)
	profiles := pve.MediaProfiles{BIOS: true}
	if raw, configured := m["profiles"]; configured {
		profiles = pve.MediaProfiles{}
		var names []string
		switch list := raw.(type) {
		case []string:
			names = list
		case []any:
			for _, v := range list {
				names = append(names, str(v))
			}
		}
		for _, name := range names {
			switch name {
			case pve.MediaBIOS:
				profiles.BIOS = true
			case pve.MediaUEFI:
				profiles.UEFI = true
			case pve.MediaWindows:
				profiles.Windows = m["windows11"] == true
			}
		}
	}
	positive := func(key string, fallback int) int {
		if n := intOf(m[key]); n > 0 {
			return n
		}
		return fallback
	}
	return PVEMedia{
		Profiles: profiles,
		Storage:  str(m["storage"]), StagingGiB: positive("stagingGiB", 0), MaxGiB: positive("maxGiB", 8),
		MaxPerProject: positive("maxPerProject", 10), URLMaxHours: positive("urlMaxHours", 6),
		Upload: m["upload"] != false, URL: m["url"] != false,
	}
}

var mediaStorageID = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)

// PVEMediaStore checks the isolation rules that can be enforced without talking to PVE.
func (e *ExternalService) PVEMediaStore() (string, error) {
	m := e.PVEMediaSettings()
	if !e.IsProxmox() || !mediaStorageID.MatchString(m.Storage) {
		return "", fmt.Errorf("configure a dedicated Proxmox ISO storage ID in config.media.storage")
	}
	if m.Storage == pve.DefaultBootISOStorage || m.Storage == e.PVEBootISOStorage() ||
		m.Storage == e.PVEMetadataSettings().ISOStorage || m.Storage == e.PVEImportStorage() || m.Storage == e.PVEBackupStorage() {
		return "", fmt.Errorf("customer media storage %q must be separate from local, bootstrap, seed, import and backup storage", m.Storage)
	}
	return m.Storage, nil
}
