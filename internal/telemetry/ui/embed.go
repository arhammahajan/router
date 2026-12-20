// Package ui embeds the compiled dot-matrix telemetry SPA into the routerd binary.
package ui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var distFS embed.FS

// Assets returns the embedded SPA root filesystem.
func Assets() (fs.FS, error) {
	return fs.Sub(distFS, "dist")
}
