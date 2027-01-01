package agent

import (
	"fmt"
	"os"
	"path/filepath"
)

// Firecracker reopens the absolute drive path embedded in vm.state. Compare
// the original path with the one independently selected for this UID and
// build. Never use sidecar contents as an input path.
func checkSnapshotDisk(state, path string) error {
	if filepath.Base(state) != "vm.state" || path == "" {
		return fmt.Errorf("snapshot requires a private root disk")
	}
	dir, err := os.OpenRoot(filepath.Dir(state))
	if err != nil {
		return fmt.Errorf("open snapshot directory: %w", err)
	}
	defer func() { _ = dir.Close() }()
	original, err := dir.ReadFile("vm.state.rootfs")
	if err != nil {
		return fmt.Errorf("read snapshot disk binding: %w", err)
	}
	if string(original) != path {
		return fmt.Errorf("snapshot belongs to a different root disk")
	}
	return nil
}

func saveSnapshotDisk(state, path string) error {
	if filepath.Base(state) != "vm.state" || path == "" {
		return fmt.Errorf("cannot snapshot an unowned root disk")
	}
	dir, err := os.OpenRoot(filepath.Dir(state))
	if err != nil {
		return fmt.Errorf("open snapshot directory: %w", err)
	}
	defer func() { _ = dir.Close() }()
	if err := dir.WriteFile("vm.state.rootfs", []byte(path), 0o600); err != nil {
		return fmt.Errorf("save snapshot disk binding: %w", err)
	}
	return nil
}
