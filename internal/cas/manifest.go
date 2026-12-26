// SPDX-License-Identifier: Apache-2.0
package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// ResolveManifest verifies the original identity bytes before decoding. The
// returned pin set includes the manifest itself, in first-occurrence order.
func ResolveManifest(ctx context.Context, blobs contracts.BlobStore, hash string, inline *protocol.Manifest) (*protocol.Manifest, []string, error) {
	if !protocol.IsValidSHA256Hex(hash) {
		return nil, nil, protocol.ErrInvalidRequest
	}
	rc, _, _, err := blobs.OpenStream(ctx, hash, false)
	if err != nil {
		return nil, nil, err
	}
	// Match the Manager's manifest read budget, rejecting truncated JSON.
	const maxManifestBytes = 32 << 20
	raw, err := io.ReadAll(io.LimitReader(&ctxReader{ctx: ctx, r: rc}, maxManifestBytes+1))
	if err = errors.Join(err, rc.Close()); err != nil {
		return nil, nil, err
	}
	if len(raw) > maxManifestBytes {
		return nil, nil, protocol.ErrQuotaExceeded
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != hash {
		return nil, nil, fmt.Errorf("%w: manifest %s", protocol.ErrChecksumMismatch, hash)
	}
	var m protocol.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, fmt.Errorf("%w: decode manifest: %v", protocol.ErrInvalidRequest, err)
	}
	if err := protocol.ValidateManifest(m); err != nil {
		return nil, nil, err
	}
	if inline != nil {
		want, err := json.Marshal(m)
		if err != nil {
			return nil, nil, err
		}
		got, err := json.Marshal(inline)
		if err != nil || !bytes.Equal(got, want) {
			return nil, nil, fmt.Errorf("%w: inline manifest differs from CAS", protocol.ErrInvalidRequest)
		}
	}
	pins := []string{hash}
	seen := map[string]bool{hash: true}
	for _, entry := range m.Entries {
		if !seen[entry.SHA256] {
			seen[entry.SHA256] = true
			pins = append(pins, entry.SHA256)
		}
	}
	missing, _, err := blobs.CheckMissing(ctx, pins[1:])
	if err != nil {
		return nil, nil, err
	}
	if len(missing) != 0 {
		return nil, nil, fmt.Errorf("%w: missing manifest dependency %s", protocol.ErrNotFound, missing[0])
	}
	return &m, pins, nil
}
