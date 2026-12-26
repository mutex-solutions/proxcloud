// Package images holds the scripts that the API runs in a guest to add the NVIDIA driver to an image
// (internal/templateupdates/nvidia.go). They are the files Packer and image-builder run: go:embed cannot reach a parent
// directory, so they are embedded here, where they are.
package images

import _ "embed"

// The driver, the Container Toolkit and proxcloud-gpu; Docker and the hold, on a server; the clean state of a template; the
// network and cloud state of a Kubernetes node.
var (
	//go:embed packer/scripts/nvidia.sh
	Nvidia string
	//go:embed packer/scripts/nvidia-server.sh
	NvidiaServer string
	//go:embed packer/scripts/cleanup.sh
	Cleanup string
	//go:embed k8s-node-cleanup.sh
	NodeCleanup string
)
