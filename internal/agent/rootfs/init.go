// internal/agent/rootfs/init.go
package rootfs

import (
	"crypto/rand"
	"fmt"
	"os"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// writeInit writes a /sbin/init shell wrapper that execs the OCI CMD/ENTRYPOINT.
// If the image has no CMD or ENTRYPOINT, the file is not written (the rootfs
// must already contain a working /sbin/init).
func writeInit(img v1.Image, dir string) error {
	cfg, err := img.ConfigFile()
	if err != nil {
		return fmt.Errorf("config file: %w", err)
	}

	args := make([]string, 0, len(cfg.Config.Entrypoint)+len(cfg.Config.Cmd))
	args = append(args, cfg.Config.Entrypoint...)
	args = append(args, cfg.Config.Cmd...)
	if len(args) == 0 {
		return nil // no init to write
	}

	// Shell-quote each argument.
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = fmt.Sprintf("%q", a)
	}

	script := "#!/bin/sh\n[ -f /.imp/env ] && . /.imp/env\nexec " + strings.Join(quoted, " ") + " \"$@\"\n"

	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open guest root: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll("sbin", 0o755); err != nil {
		return fmt.Errorf("mkdir sbin: %w", err)
	}

	// Image init entries can link to a shared program such as BusyBox.
	// Install a new file in the guest tree without writing through that link.
	name := ".imp-init-" + rand.Text()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return fmt.Errorf("create init: %w", err)
	}
	if _, err := f.WriteString(script); err != nil {
		_ = f.Close()
		return fmt.Errorf("write init: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close init: %w", err)
	}
	if err := root.Rename(name, "sbin/init"); err != nil {
		return fmt.Errorf("install init: %w", err)
	}
	return nil
}
