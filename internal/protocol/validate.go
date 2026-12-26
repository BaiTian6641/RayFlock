// SPDX-License-Identifier: Apache-2.0
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

// IsValidSHA256Hex validates a lowercase 64-char hex SHA-256 digest.
func IsValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// IsSafeArtifactName enforces a single portable filename with no path separators.
func IsSafeArtifactName(name string) bool {
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	clean, err := SanitizeVirtualPath(name)
	return err == nil && clean == name
}

// SanitizeVirtualPath normalizes and strictly validates a sandbox-relative POSIX path.
// Rejects path traversal (..), absolute paths, Windows drive letters, UNC paths,
// backslashes, control characters, NUL bytes, and reserved Windows device names.
func SanitizeVirtualPath(raw string) (string, error) {
	if raw == "" || !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: empty or invalid UTF-8", ErrInvalidPath)
	}
	if len(raw) > 1024 {
		return "", fmt.Errorf("%w: path exceeds 1024 bytes", ErrInvalidPath)
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b < 0x20 || b == 0x7f || b == '\\' {
			return "", fmt.Errorf("%w: illegal character 0x%02x", ErrInvalidPath, b)
		}
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "~") {
		return "", fmt.Errorf("%w: absolute or tilde path forbidden", ErrInvalidPath)
	}
	// Reject Windows drive prefix like C:...
	if len(raw) >= 2 && raw[1] == ':' {
		return "", fmt.Errorf("%w: drive-qualified path forbidden", ErrInvalidPath)
	}
	if strings.Contains(raw, ":") {
		return "", fmt.Errorf("%w: colon forbidden in virtual path", ErrInvalidPath)
	}

	parts := strings.Split(raw, "/")
	cleaned := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." {
			return "", fmt.Errorf("%w: empty or dot segment in %q", ErrInvalidPath, raw)
		}
		if seg == ".." {
			return "", fmt.Errorf("%w: parent traversal in %q", ErrInvalidPath, raw)
		}
		if strings.HasSuffix(seg, " ") || strings.HasSuffix(seg, ".") {
			return "", fmt.Errorf("%w: trailing space or dot in segment %q", ErrInvalidPath, seg)
		}
		if isWindowsReservedName(seg) {
			return "", fmt.Errorf("%w: reserved device name %q", ErrInvalidPath, seg)
		}
		cleaned = append(cleaned, seg)
	}
	out := path.Clean(strings.Join(cleaned, "/"))
	if out == "." || out == ".." || strings.HasPrefix(out, "../") || strings.HasPrefix(out, "/") {
		return "", fmt.Errorf("%w: normalized path escapes sandbox", ErrInvalidPath)
	}
	return out, nil
}

func isWindowsReservedName(seg string) bool {
	base := seg
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

// ValidateManifest validates a RayFlock CAS asset manifest, checking all paths,
// SHA-256 digests, and cross-OS case-insensitive path collisions.
func ValidateManifest(m Manifest) error {
	if m.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported manifest schema_version %d", ErrInvalidRequest, m.SchemaVersion)
	}
	mainPath, err := SanitizeVirtualPath(m.MainBlendPath)
	if err != nil {
		return fmt.Errorf("main_blend_path: %w", err)
	}
	if !strings.HasSuffix(strings.ToLower(mainPath), ".blend") {
		return fmt.Errorf("%w: main_blend_path must end in .blend", ErrInvalidRequest)
	}
	if len(m.Entries) == 0 {
		return fmt.Errorf("%w: manifest entries cannot be empty", ErrInvalidRequest)
	}
	if len(m.Entries) > 100000 {
		return fmt.Errorf("%w: manifest entry count exceeds limit", ErrInvalidRequest)
	}

	seenLower := make(map[string]string, len(m.Entries))
	mainFound := false
	for i, e := range m.Entries {
		vp, err := SanitizeVirtualPath(e.VirtualPath)
		if err != nil {
			return fmt.Errorf("entries[%d].virtual_path: %w", i, err)
		}
		if !IsValidSHA256Hex(e.SHA256) {
			return fmt.Errorf("%w: entries[%d].sha256 invalid", ErrInvalidRequest, i)
		}
		if e.SizeBytes < 0 {
			return fmt.Errorf("%w: entries[%d].size_bytes negative", ErrInvalidRequest, i)
		}
		low := strings.ToLower(vp)
		if prev, exists := seenLower[low]; exists {
			return fmt.Errorf("%w: %q collides with %q", ErrPathCaseCollision, vp, prev)
		}
		seenLower[low] = vp
		if vp == mainPath {
			mainFound = true
		}
	}
	if !mainFound {
		return fmt.Errorf("%w: main_blend_path %q missing from manifest entries", ErrInvalidRequest, mainPath)
	}
	for _, note := range m.PreFlightNotes {
		trimmed := strings.TrimSpace(note)
		if strings.HasPrefix(strings.ToUpper(trimmed), "MISSING:") {
			return fmt.Errorf("%w: incomplete asset closure (%s)", ErrInvalidRequest, trimmed)
		}
	}
	return nil
}

// ManifestsEqual compares two manifests after normalizing optional empty vs nil slices.
func ManifestsEqual(a, b Manifest) bool {
	if len(a.PreFlightNotes) == 0 {
		a.PreFlightNotes = nil
	}
	if len(b.PreFlightNotes) == 0 {
		b.PreFlightNotes = nil
	}
	if len(a.Entries) == 0 {
		a.Entries = nil
	}
	if len(b.Entries) == 0 {
		b.Entries = nil
	}
	ab, aerr := json.Marshal(a)
	bb, berr := json.Marshal(b)
	return aerr == nil && berr == nil && bytes.Equal(ab, bb)
}

// NormalizeFrameCodecName validates and canonicalizes a live-session RFVF codec name.
func NormalizeFrameCodecName(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", "WEBP_SDR8":
		return "WEBP_SDR8", true
	case "RGBA8_RAW":
		return "RGBA8_RAW", true
	case "RGBA16F_ZSTD":
		return "RGBA16F_ZSTD", true
	case "PNG_SDR8":
		return "PNG_SDR8", true
	default:
		return "", false
	}
}
