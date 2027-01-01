package rootfs

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
)

// BuildVM keeps each VM's writable disks separate, even when the image and
// build options match. The value receiver scopes a copy of the shared builder.
func (b Builder) BuildVM(ctx context.Context, uid, image string, layers []string, restore bool, opts ...BuildOption) (string, error) {
	dir, err := b.vmDir(uid)
	if err != nil {
		return "", err
	}
	b.CacheDir = dir
	b.privateDisk = true
	b.existingOnly = restore
	return b.BuildComposite(ctx, image, layers, opts...)
}

func (b *Builder) vmDir(uid string) (string, error) {
	if uid == "" || b.CacheDir == "" {
		return "", fmt.Errorf("VM disk requires a UID and cache directory")
	}
	return filepath.Join(b.CacheDir, "vms", fmt.Sprintf("%x", sha256.Sum256([]byte(uid)))), nil
}

// RemoveVM is for terminal deletion only. Never remove another UID's files
// or the legacy, unowned image cache.
func (b *Builder) RemoveVM(uid string) error {
	dir, err := b.vmDir(uid)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}
