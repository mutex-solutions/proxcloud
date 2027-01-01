// Package appfiles holds the reviewed app directories shipped with this release.
package appfiles

import "embed"

//go:embed all:*/*
var FS embed.FS
