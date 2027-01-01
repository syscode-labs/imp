//go:build linux

// Command gateway-mounts-probe is a static read-only probe for the gateway
// container in an isolated Kind fixture. It asserts the container identity
// and mount contract with no connections and no state changes, prints one
// line on success, a single failing reason plus nonzero exit on failure.
package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+format+"\n", args...)
	os.Exit(1)
}

// soleEntry requires dir to contain exactly one entry named want.
func soleEntry(dir, want string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		fail("read %s: %v", dir, err)
	}
	if len(entries) != 1 || entries[0].Name() != want {
		fail("%s must contain only %s, found %d entries", dir, want, len(entries))
	}
}

// mustNotExist requires Lstat to report ENOENT for path.
func mustNotExist(path string) {
	if _, err := os.Lstat(path); !errors.Is(err, unix.ENOENT) {
		fail("%s must not exist, lstat returned %v", path, err)
	}
}

func main() {
	if os.Geteuid() != 65532 || os.Getegid() != 65532 {
		fail("effective uid/gid must be 65532, found %d/%d", os.Geteuid(), os.Getegid())
	}

	soleEntry("/run/imp", "sandbox-broker")
	soleEntry("/run/imp/sandbox-broker", "guest.sock")

	var broker unix.Statfs_t
	if err := unix.Statfs("/run/imp/sandbox-broker", &broker); err != nil {
		fail("statfs /run/imp/sandbox-broker: %v", err)
	}
	if broker.Flags&unix.ST_RDONLY == 0 {
		fail("/run/imp/sandbox-broker is not mounted read-only")
	}
	const sock = "/run/imp/sandbox-broker/guest.sock"
	info, err := os.Lstat(sock)
	if err != nil {
		fail("lstat %s: %v", sock, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		fail("%s is not a unix socket", sock)
	}

	for _, p := range []string{
		"/run/imp/runtime.sock",
		"/run/imp/sockets",
		"/run/imp/sockets/default-gateway-guest.sock",
		"/run/imp/sockets/default-gateway-guest.vsock",
	} {
		mustNotExist(p)
	}

	fmt.Println("gateway mounts verified")
}
