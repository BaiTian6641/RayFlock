// SPDX-License-Identifier: Apache-2.0

package chaos_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

// Check path components before Join cleans them. Even a traversal that
// happens to end inside the sandbox (textures/../main.blend) is invalid.
func checkPath(t *testing.T, p string) {
	t.Helper()
	if !utf8.ValidString(p) || len(p) > 1024 || strings.HasPrefix(p, "/") ||
		strings.HasPrefix(p, "~") || strings.ContainsAny(p, `\:`) {
		t.Fatalf("unsafe virtual path %q", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			t.Fatalf("unsafe component %q in %q", part, p)
		}
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			t.Fatalf("control character %U in %q", r, p)
		}
	}
	const sandbox = "sandbox"
	rel, err := filepath.Rel(sandbox, filepath.Join(sandbox, p))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		t.Fatalf("path %q escapes sandbox: relative=%q err=%v", p, rel, err)
	}
}

func FuzzSanitizeVirtualPath(f *testing.F) {
	for _, seed := range []string{
		"main.blend", "cas/tex/brick.1001.png", "cas/光源/夜景.exr", ".config/ocio",
		"", ".", "..", "/absolute", "~/file", "../outside", "a/../../b", "a/../b",
		"a/./b", "dir//empty", "dir/", "C:/Windows", `C:\dir\file`, `\\server\share`,
		"file:stream", "CON", "dir/Aux.txt", "COM9.log", "lpt1", "bad. /name", "trailing.",
		"a\x00b", "a\nb", "bad\x1f", "\x7f", "\xff\xfe", "a/\xc0\xaf",
		strings.Repeat("a", 1024), strings.Repeat("界", 342),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		out, err := protocol.SanitizeVirtualPath(raw)
		if err != nil {
			return
		}
		checkPath(t, out)
		again, err := protocol.SanitizeVirtualPath(out)
		if err != nil || again != out {
			t.Fatalf("non-idempotent path %q -> %q -> %q (%v)", raw, out, again, err)
		}
	})
}

func FuzzBinaryFrameDecode(f *testing.F) {
	for _, seed := range [][]byte{
		{}, []byte("RFVF"), make([]byte, protocol.RFVFHeaderSize),
		append([]byte("RFVF\x01\x01"), make([]byte, 29)...),
		append([]byte("RFVF\x02\x01"), make([]byte, 30)...),
		append([]byte("RFVF\x01\xff"), make([]byte, 30)...),
		append([]byte("FVFR\x01\x01"), make([]byte, 30)...),
		append([]byte("RFVF\x01\x02"), make([]byte, 30)...),
	} {
		f.Add(seed)
	}
	for _, codec := range []uint8{protocol.FrameCodecWebPSDR8, protocol.FrameCodecRGBA8Raw,
		protocol.FrameCodecRGBA16FZstd, protocol.FrameCodecPNGSDR8} {
		h := protocol.BinaryFrameHeader{
			Codec: codec, Epoch: math.MaxUint32, Rev: math.MaxUint64, Flags: 0x0f,
			SamplesDone: 32, SamplesTarget: 256, Width: 1920, Height: 1080, ElapsedMS: 512,
		}
		raw, err := protocol.EncodeBinaryFrame(h, []byte{0, 1, 2, 0xff})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		frame, err := protocol.DecodeBinaryFrame(raw)
		if err != nil {
			return
		}
		again, err := protocol.EncodeBinaryFrame(frame.Header, frame.Payload)
		if err != nil || !bytes.Equal(raw, again) {
			t.Fatalf("RFVF round trip failed for %d bytes, header %+v: %v", len(raw), frame.Header, err)
		}
		epoch, rev, err := protocol.PeekFrameRevision(raw)
		if err != nil || epoch != frame.Header.Epoch || rev != frame.Header.Rev {
			t.Fatalf("peek (%d,%d,%v) disagrees with %+v", epoch, rev, err, frame.Header)
		}
	})
}

func checkManifest(t *testing.T, m protocol.Manifest) {
	t.Helper()
	if protocol.ValidateManifest(m) != nil {
		return
	}
	checkPath(t, m.MainBlendPath)
	if m.SchemaVersion != 1 || !strings.HasSuffix(strings.ToLower(m.MainBlendPath), ".blend") || len(m.Entries) > 100000 {
		t.Fatalf("invalid manifest header accepted: version=%d main=%q entries=%d", m.SchemaVersion, m.MainBlendPath, len(m.Entries))
	}
	seen := make(map[string]bool, len(m.Entries))
	found := false
	for _, e := range m.Entries {
		checkPath(t, e.VirtualPath)
		digest, err := hex.DecodeString(e.SHA256)
		if err != nil || len(digest) != 32 || hex.EncodeToString(digest) != e.SHA256 || e.SizeBytes < 0 {
			t.Fatalf("invalid blob accepted: %+v", e)
		}
		key := strings.ToLower(e.VirtualPath)
		if seen[key] {
			t.Fatalf("case-insensitive collision at %q", e.VirtualPath)
		}
		seen[key] = true
		found = found || e.VirtualPath == m.MainBlendPath
	}
	if !found {
		t.Fatalf("missing main blend %q", m.MainBlendPath)
	}
}

func FuzzManifestValidate(f *testing.F) {
	m, _ := testutil.SampleManifest(f)
	raw, err := json.Marshal(m)
	if err != nil {
		f.Fatal(err)
	}
	hash := m.Entries[1].SHA256
	f.Add(raw, "cas/tex/albedo.png", hash, int64(32))
	f.Add([]byte("{"), "../outside", hash, int64(1))
	f.Add([]byte("null"), "MAIN.BLEND", hash, int64(0))
	f.Add([]byte("{}"), "/absolute", hash, int64(-1))
	for _, path := range []string{"main.blend", "Main.Blend", "dir/../tex", `C:\tex`, "tex/雪", "bad\x00path", "\xff"} {
		f.Add(bytes.ReplaceAll(raw, []byte("cas/tex/albedo.png"), []byte(path)), path, hash, int64(1))
	}
	for _, bad := range []string{"", hash[:63], hash + "0", strings.Repeat("g", 64), strings.ToUpper(hash)} {
		f.Add(bytes.ReplaceAll(raw, []byte(hash), []byte(bad)), "tex", bad, int64(1))
	}
	f.Fuzz(func(t *testing.T, raw []byte, path, digest string, size int64) {
		var parsed protocol.Manifest
		if json.Unmarshal(raw, &parsed) == nil {
			checkManifest(t, parsed)
		}
		// Preserve a valid surrounding schema even when JSON mutations
		// cannot parse. Vary just the untrusted asset and its metadata.
		candidate := m
		candidate.Entries = []protocol.ManifestEntry{m.Entries[0], {VirtualPath: path, SHA256: digest, SizeBytes: size}}
		checkManifest(t, candidate)
	})
}
