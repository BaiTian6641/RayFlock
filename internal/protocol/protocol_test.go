// SPDX-License-Identifier: Apache-2.0
package protocol

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestBinaryFrameRoundTrip(t *testing.T) {
	hdr := BinaryFrameHeader{
		Version:       RFVFVersion,
		Codec:         FrameCodecWebPSDR8,
		Flags:         FrameFlagFinal | FrameFlagDenoised | FrameFlagDisplayReferred,
		Epoch:         7,
		Rev:           42,
		SamplesDone:   32,
		SamplesTarget: 128,
		Width:         1920,
		Height:        1080,
		ElapsedMS:     412,
	}
	payload := []byte("RIFFxxxxWEBPVP8 fake-webp-payload")
	raw, err := EncodeBinaryFrame(hdr, payload)
	if err != nil {
		t.Fatalf("EncodeBinaryFrame: %v", err)
	}
	if len(raw) != RFVFHeaderSize+len(payload) {
		t.Fatalf("unexpected encoded size %d", len(raw))
	}
	epoch, rev, err := PeekFrameRevision(raw)
	if err != nil || epoch != 7 || rev != 42 {
		t.Fatalf("PeekFrameRevision = (%d,%d,%v), want (7,42,nil)", epoch, rev, err)
	}
	dec, err := DecodeBinaryFrame(raw)
	if err != nil {
		t.Fatalf("DecodeBinaryFrame: %v", err)
	}
	if dec.Header != hdr {
		t.Fatalf("header mismatch: got %+v want %+v", dec.Header, hdr)
	}
	if !bytes.Equal(dec.Payload, payload) {
		t.Fatalf("payload mismatch")
	}
}

func TestBinaryFrameRejectsInvalid(t *testing.T) {
	cases := [][]byte{
		nil,
		[]byte("RFVF"),
		append([]byte("XXXX\x01\x01"), make([]byte, 30)...),
		append([]byte("RFVF\x02\x01"), make([]byte, 30)...),
		append([]byte("RFVF\x01\x99"), make([]byte, 30)...),
	}
	for i, raw := range cases {
		if _, err := DecodeBinaryFrame(raw); !errors.Is(err, ErrInvalidFrame) {
			t.Errorf("case %d: expected ErrInvalidFrame, got %v", i, err)
		}
	}
}

func TestSanitizeVirtualPath(t *testing.T) {
	valid := []string{
		"main.blend",
		"cas/textures/albedo.1001.png",
		"cas/libs/hero_asset.blend",
		"ocio/config.ocio",
	}
	for _, p := range valid {
		got, err := SanitizeVirtualPath(p)
		if err != nil || got != p {
			t.Errorf("SanitizeVirtualPath(%q) = (%q, %v), want (%q, nil)", p, got, err, p)
		}
	}
	invalid := []string{
		"",
		"/etc/passwd",
		"../secret.blend",
		"a/../../b",
		`cas\tex.png`,
		"C:/Windows/win.ini",
		"cas/./main.blend",
		"cas//double.blend",
		"cas/CON.png",
		"cas/aux/a.png",
		"cas/bad\x00name.png",
		"cas/trailing ",
		"cas/trailing.",
		"~/home.blend",
	}
	for _, p := range invalid {
		if got, err := SanitizeVirtualPath(p); err == nil {
			t.Errorf("SanitizeVirtualPath(%q) unexpectedly succeeded with %q", p, got)
		}
	}
}

func TestValidateManifest(t *testing.T) {
	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)
	good := Manifest{
		SchemaVersion:  1,
		MainBlendPath:  "scene/main.blend",
		BlenderVersion: "5.3.1",
		Entries: []ManifestEntry{
			{VirtualPath: "scene/main.blend", SHA256: shaA, SizeBytes: 1024, Category: "blend"},
			{VirtualPath: "cas/tex/Albedo.png", SHA256: shaB, SizeBytes: 512, Category: "image"},
		},
	}
	if err := ValidateManifest(good); err != nil {
		t.Fatalf("expected valid manifest, got %v", err)
	}

	// Case-insensitive collision must be rejected for Windows/macOS cross-OS safety.
	collision := good
	collision.Entries = append(append([]ManifestEntry(nil), good.Entries...), ManifestEntry{
		VirtualPath: "cas/tex/albedo.png",
		SHA256:      shaB,
		SizeBytes:   512,
		Category:    "image",
	})
	if err := ValidateManifest(collision); !errors.Is(err, ErrPathCaseCollision) {
		t.Fatalf("expected ErrPathCaseCollision, got %v", err)
	}

	incomplete := good
	incomplete.PreFlightNotes = []string{"MISSING: //textures/missing.png"}
	if err := ValidateManifest(incomplete); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for MISSING preflight note, got %v", err)
	}

	a := good
	a.PreFlightNotes = nil
	b := good
	b.PreFlightNotes = []string{}
	if !ManifestsEqual(a, b) {
		t.Fatal("ManifestsEqual should treat nil and empty PreFlightNotes identically")
	}

	if got, ok := NormalizeFrameCodecName("rgba16f_zstd"); !ok || got != "RGBA16F_ZSTD" {
		t.Fatalf("NormalizeFrameCodecName HDR failed: %q %v", got, ok)
	}
	if _, ok := NormalizeFrameCodecName("INVALID_CODEC"); ok {
		t.Fatal("NormalizeFrameCodecName accepted invalid codec")
	}
}
