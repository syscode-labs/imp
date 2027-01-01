package sandboxgateway

import (
	"path/filepath"
	"strings"
)

// Socket paths are constructed only for simulated guests in tests.
func newTestGuestServer(dir string) (*Server, error) {
	s, err := NewServer(Options{HMACKey: []byte(testKey)})
	if err != nil {
		return nil, err
	}
	s.resolve = func(_, ns, name, _ string) (string, bool) { return VSOCKPath(dir, ns, name), true }
	return s, nil
}

const SocketDirDefault = "/run/imp/sockets"

func VSOCKPath(socketDir, namespace, vmName string) string {
	base := namespace + "-" + vmName + ".sock"
	vsock := strings.TrimSuffix(base, ".sock") + ".vsock"
	return filepath.Join(socketDir, vsock)
}
