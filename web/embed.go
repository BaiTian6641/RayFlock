// SPDX-License-Identifier: Apache-2.0
package web

import (
	"embed"
	"io/fs"
)

// DistFS embeds the compiled RayFlock Monitor SPA assets from web/dist.
// Run `make web` (or `cd web && npm run build`) before building the Go binary.
//
//go:embed dist
var DistFS embed.FS

// Assets returns the embedded web/dist subtree rooted at the SPA root (index.html).
func Assets() (fs.FS, error) {
	return fs.Sub(DistFS, "dist")
}
