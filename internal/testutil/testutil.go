// SPDX-License-Identifier: Apache-2.0
package testutil

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// FakeClock provides a thread-safe deterministic clock for unit, concurrency, and chaos tests.
type FakeClock struct {
	mu  sync.RWMutex
	now time.Time
}

// NewFakeClock initializes a FakeClock at a fixed UTC instant.
func NewFakeClock(start time.Time) *FakeClock {
	if start.IsZero() {
		start = time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	}
	return &FakeClock{now: start.UTC()}
}

func (c *FakeClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *FakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func (c *FakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC()
}

// SHA256Hex computes lowercase hex SHA-256 of bytes.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DeterministicPNG generates a small deterministic RGBA PNG fixture for tests.
func DeterministicPNG(t testing.TB, w, h int, seed byte) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: byte((x*7 + int(seed)*13) % 256),
				G: byte((y*11 + int(seed)*17) % 256),
				B: byte(((x + y) * 5) % 256),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// DeterministicEXRPayload returns a valid-header deterministic synthetic EXR fixture payload for L1/L2 tests.
func DeterministicEXRPayload(seed string, size int) []byte {
	// OpenEXR magic bytes: 0x76 0x2f 0x31 0x01 + version 2
	if size < 64 {
		size = 64
	}
	buf := make([]byte, size)
	copy(buf[:8], []byte{0x76, 0x2f, 0x31, 0x01, 0x02, 0x00, 0x00, 0x00})
	copy(buf[8:], []byte("RAYFLOCK_SYNTH_EXR:"+seed))
	return buf
}

// WriteTempFile writes bytes into a temp file inside dir and returns path + SHA256.
func WriteTempFile(t testing.TB, dir, rel string, data []byte) (string, string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full, SHA256Hex(data)
}

// SampleManifest builds a valid 2-entry test manifest and returns the manifest + backing blob bytes map.
func SampleManifest(t testing.TB) (protocol.Manifest, map[string][]byte) {
	t.Helper()
	blendBytes := []byte("BLENDER-v503RAYFLOCK_TEST_SCENE_MAIN")
	texBytes := DeterministicPNG(t, 16, 16, 3)
	shaBlend := SHA256Hex(blendBytes)
	shaTex := SHA256Hex(texBytes)
	m := protocol.Manifest{
		SchemaVersion:  1,
		MainBlendPath:  "main.blend",
		BlenderVersion: "5.3.1",
		Entries: []protocol.ManifestEntry{
			{VirtualPath: "main.blend", SHA256: shaBlend, SizeBytes: int64(len(blendBytes)), Category: "blend"},
			{VirtualPath: "cas/tex/albedo.png", SHA256: shaTex, SizeBytes: int64(len(texBytes)), Category: "image"},
		},
	}
	return m, map[string][]byte{
		shaBlend: blendBytes,
		shaTex:   texBytes,
	}
}
