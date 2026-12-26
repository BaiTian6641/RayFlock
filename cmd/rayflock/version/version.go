// SPDX-License-Identifier: Apache-2.0
package version

// Build-time metadata injected via Makefile LDFLAGS:
// -X github.com/BaiTian6641/RayFlock/cmd/rayflock/version.Version=$(VERSION)
var (
	Version   = "dev"
	Commit    = "none"
	BuildDate = "unknown"
)
