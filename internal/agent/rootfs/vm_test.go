package rootfs

import (
	"errors"
	"os"

	"testing"
)

func TestVMDisks(t *testing.T) {
	b := newBuilder(t)
	if _, err := b.BuildVM(t.Context(), "", "unused", nil, false); err == nil {
		t.Fatal("accepted anonymous writable disk")
	}
	if err := b.RemoveVM(""); err == nil {
		t.Fatal("removed an unscoped cache")
	}
	if !hasMke2fs() {
		t.Skip("requires mke2fs")
	}
	_, addr := startRegistry(t)
	img := makeImage(t, []string{"/bin/app"}, map[string]string{"/bin/app": "#!/bin/sh"})
	ref := pushImage(t, addr, img)
	shared, err := b.Build(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	first, err := b.BuildVM(ctx, "a", ref, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if first == shared {
		t.Fatal("adopted the old writable cache")
	}
	if err := os.WriteFile(first, []byte("first guest marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := b.BuildVM(ctx, "b", ref, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(second)
	if err != nil || info.Size() < 1024 {
		t.Fatal("second VM inherited first guest marker")
	}
	disk, err := os.Open(second)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	// The ext4 superblock starts at 1024, with the magic at offset 56.
	var magic [2]byte
	if _, err := disk.ReadAt(magic[:], 1024+56); err != nil || magic != [2]byte{0x53, 0xef} {
		t.Fatalf("expected a fresh ext4 superblock %v", err)
	}
	if recovered, err := b.BuildVM(ctx, "a", ref, nil, true); err != nil || recovered != first {
		t.Fatalf("lost owner disk %v", err)
	}
	if _, err := b.BuildVM(ctx, "b", ref, nil, true, WithDiskSizeGiB(2)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("changed build matched old disk %v", err)
	}
	if err := b.RemoveVM("a"); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveVM("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.BuildVM(ctx, "a", ref, nil, true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rebuilt on resume %v", err)
	}
	for _, p := range []string{second, shared} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("cleanup touched another disk %v", err)
		}
	}
}
