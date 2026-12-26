// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package cas

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func TestDarwinAPFSClonefileCoW(t *testing.T) {
	ctx := context.Background()
	db := newMemStore()
	root := t.TempDir()

	store, err := New(Config{RootDir: root}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	vdbData := bytes.Repeat([]byte("APFS_CLONEFILE_VDB_PAYLOAD_"), 512)
	vdbSHA := testutil.SHA256Hex(vdbData)
	blendData := []byte("BLENDER-v503_APFS_COW_TEST")
	blendSHA := testutil.SHA256Hex(blendData)

	if _, err := store.PutStream(ctx, blendSHA, int64(len(blendData)), protocol.CodecIdentity, bytes.NewReader(blendData)); err != nil {
		t.Fatalf("PutStream blend: %v", err)
	}
	if _, err := store.PutStream(ctx, vdbSHA, int64(len(vdbData)), protocol.CodecIdentity, bytes.NewReader(vdbData)); err != nil {
		t.Fatalf("PutStream vdb: %v", err)
	}

	manifest := protocol.Manifest{
		SchemaVersion:  1,
		MainBlendPath:  "main.blend",
		BlenderVersion: "5.3.1",
		Entries: []protocol.ManifestEntry{
			{VirtualPath: "main.blend", SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
			{VirtualPath: "cas/vdb/sim.vdb", SHA256: vdbSHA, SizeBytes: int64(len(vdbData)), Category: "vdb"},
		},
	}

	sandboxDir := filepath.Join(root, "sandbox")
	if _, err := store.MaterializeSandbox(ctx, manifest, sandboxDir, nil); err != nil {
		t.Fatalf("MaterializeSandbox: %v", err)
	}

	srcCache := store.cachePath(vdbSHA)
	cowDst := filepath.Join(sandboxDir, "cow_probe.vdb")
	method, err := cloneOrLinkFile(srcCache, cowDst)
	if err != nil {
		t.Fatalf("cloneOrLinkFile: %v", err)
	}
	if method != CopyMethodClonefile {
		t.Fatalf("expected CopyMethodClonefile on macOS APFS, got %q", method)
	}

	srcFI, err := os.Stat(srcCache)
	if err != nil {
		t.Fatalf("stat srcCache: %v", err)
	}
	dstFI, err := os.Stat(cowDst)
	if err != nil {
		t.Fatalf("stat cowDst: %v", err)
	}
	srcSys, ok1 := srcFI.Sys().(*syscall.Stat_t)
	dstSys, ok2 := dstFI.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		t.Fatalf("expected *syscall.Stat_t")
	}
	if srcSys.Ino == dstSys.Ino {
		t.Fatalf("expected APFS Clonefile distinct inode, both had ino=%d", srcSys.Ino)
	}

	// Mutating the CoW clone must NOT alter the cached source file.
	if err := os.WriteFile(cowDst, []byte("MUTATED_SANDBOX_COPY"), 0o644); err != nil {
		t.Fatalf("mutate cowDst: %v", err)
	}
	origAfter, err := os.ReadFile(srcCache)
	if err != nil {
		t.Fatalf("read srcCache after dst mutation: %v", err)
	}
	if testutil.SHA256Hex(origAfter) != vdbSHA {
		t.Fatalf("CoW isolation violated: mutating dst altered srcCache")
	}
}
