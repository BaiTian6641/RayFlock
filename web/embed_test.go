// SPDX-License-Identifier: Apache-2.0
package web

import (
	"io/fs"
	"strings"
	"testing"
)

func TestDistFSEmbedsOfflineSPA(t *testing.T) {
	sub, err := Assets()
	if err != nil {
		t.Fatalf("Assets(): %v", err)
	}
	indexBytes, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	html := string(indexBytes)
	if !strings.Contains(html, `<div id="root"></div>`) {
		t.Fatalf("embedded index.html missing #root mount point")
	}
	// Verify zero external CDN runtime links in the embedded SPA entry
	// (ignore XML SVG namespace URI inside inline data:image/svg+xml favicon).
	scrubbed := strings.ReplaceAll(html, "xmlns='http://www.w3.org/2000/svg'", "")
	scrubbed = strings.ReplaceAll(scrubbed, `xmlns="http://www.w3.org/2000/svg"`, "")
	for _, forbidden := range []string{"https://", "http://", "fonts.googleapis.com", "unpkg.com", "jsdelivr.net", "cdnjs.cloudflare.com"} {
		if strings.Contains(scrubbed, forbidden) {
			t.Fatalf("embedded index.html must not contain external URL %q", forbidden)
		}
	}
}
