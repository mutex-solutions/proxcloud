package metal_test

import (
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// The two are one: this does not compile when a field is missing in either.
var _ = metal.HostSite(config.MetalHosts{})
