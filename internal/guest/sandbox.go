//go:build linux

// Package guest hosts the in-VM gRPC services.
package guest

import (
	"io"
	"io/fs"
	"path/filepath"

	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
)

// envSandboxControlToken names the environment variable holding the expected
// sandbox control token. When unset or empty, every SandboxControl call is
// refused and the surface stays inert — ordinary ImpVM workloads are unaffected.
const envSandboxControlToken = "IMP_SANDBOX_CONTROL_TOKEN"

// ErrSandboxDisabled is returned when the control token is not configured.
var ErrSandboxDisabled = errors.New("sandbox control sessions are not enabled")

// ErrUnknownSession is returned when a call presents an unopened session id.
var ErrUnknownSession = errors.New("unknown sandbox session")

// SandboxServer implements the SandboxControl gRPC service. Sessions exist
// only after OpenSession succeeds with the configured token, so without
// configuration the service is a no-op surface compiled into the binary.
type SandboxServer struct {
	pb.UnimplementedSandboxControlServer

	mu        sync.Mutex
	token     string
	sessions  map[string]*guestSession
	processes map[string]context.CancelCauseFunc
}

// maxFilePayload caps ReadFile/WriteFile payloads (1 MiB). Oversize reads
// return a truncated view; oversize writes are refused.
const maxFilePayload = 1 << 20

// NewSandboxServer builds a SandboxServer reading its configuration from the
// environment at construction time.
func NewSandboxServer() *SandboxServer {
	return &SandboxServer{
		token:     os.Getenv(envSandboxControlToken),
		sessions:  map[string]*guestSession{},
		processes: map[string]context.CancelCauseFunc{},
	}
}

// Enabled reports whether control sessions can be opened.
func (s *SandboxServer) Enabled() bool { return s.token != "" }

// OpenSession validates the presented token and mints a session handle.
func (s *SandboxServer) OpenSession(ctx context.Context, req *pb.OpenSessionRequest) (*pb.OpenSessionResponse, error) {
	if !s.Enabled() {
		return nil, ErrSandboxDisabled
	}
	if req.Token != s.token {
		return nil, fmt.Errorf("invalid sandbox control token")
	}

	id, err := randomSessionID()
	if err != nil {
		return nil, err
	}

	owner, _ := ctx.Value(sessionConnectionKey{}).(*sessionConnection)
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner != nil {
		if owner.ids == nil {
			return nil, context.Canceled
		}
		owner.ids[id] = struct{}{}
	}
	s.sessions[id] = &guestSession{done: make(chan struct{}), owner: owner}
	return &pb.OpenSessionResponse{SessionId: id, ExecStream: true}, nil
}

// CloseSession invalidates a session handle.
func (s *SandboxServer) CloseSession(_ context.Context, req *pb.CloseSessionRequest) (*pb.CloseSessionResponse, error) {
	s.mu.Lock()
	s.closeSessionLocked(req.SessionId)
	s.mu.Unlock()
	return &pb.CloseSessionResponse{}, nil
}

func (s *SandboxServer) closeSessionLocked(id string) {
	if session, ok := s.sessions[id]; ok {
		delete(s.sessions, id)
		if session.owner != nil {
			delete(session.owner.ids, id)
		}
		close(session.done)
	}
}

func (s *SandboxServer) verifySession(id string) error {
	_, err := s.sessionDone(id)
	return err
}

func (s *SandboxServer) sessionDone(id string) (<-chan struct{}, error) {
	if !s.Enabled() {
		return nil, ErrSandboxDisabled
	}
	s.mu.Lock()
	session, ok := s.sessions[id]
	s.mu.Unlock()
	if !ok {
		return nil, ErrUnknownSession
	}
	return session.done, nil
}

// safePath rejects absolute traversals outside a rooted working tree
// perspective: paths must stay inside the VM filesystem the session owns.
// The guest already has full filesystem access, so this is about refusing
// obviously malformed paths, not containment.
func safePath(p string) (string, error) {
	if p == "" {
		return "", status.Error(codes.InvalidArgument, "path is required")
	}
	if strings.Contains(p, "\x00") {
		return "", status.Error(codes.InvalidArgument, "path contains NUL")
	}
	clean := filepath.Clean("/" + p)
	if strings.HasPrefix(clean, "/proc/") || strings.HasPrefix(clean, "/sys/") ||
		clean == "/proc" || clean == "/sys" {
		return "", status.Error(codes.PermissionDenied, "file path is not accessible")
	}
	return clean, nil
}

// ReadFile returns up to maxFilePayload bytes of a file.
func (s *SandboxServer) ReadFile(ctx context.Context, req *pb.ReadFileRequest) (*pb.ReadFileResponse, error) {
	if err := s.verifySession(req.SessionId); err != nil {
		return nil, err
	}
	path, err := safePath(req.Path)
	if err != nil {
		return nil, err
	}

	f, err := os.OpenFile(path, os.O_RDONLY, 0) //nolint:gosec // path cleaned above
	if err != nil {
		return nil, fileError(err)
	}
	defer f.Close() //nolint:errcheck

	info, err := f.Stat()
	if err != nil {
		return nil, fileError(err)
	}
	if info.IsDir() {
		return nil, status.Error(codes.FailedPrecondition, "cannot read a directory as a file")
	}

	content := make([]byte, min64(info.Size(), maxFilePayload))
	n, err := io.ReadFull(f, content)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, fileError(err)
	}
	return &pb.ReadFileResponse{
		Content:   content[:n],
		Size:      info.Size(),
		Truncated: info.Size() > maxFilePayload,
	}, nil
}

// WriteFile writes up to maxFilePayload bytes to a file, creating it.
func (s *SandboxServer) WriteFile(ctx context.Context, req *pb.WriteFileRequest) (*pb.WriteFileResponse, error) {
	if err := s.verifySession(req.SessionId); err != nil {
		return nil, err
	}
	if len(req.Content) > maxFilePayload {
		return nil, status.Error(codes.ResourceExhausted,
			fmt.Sprintf("payload %d exceeds %d byte cap", len(req.Content), maxFilePayload))
	}
	path, err := safePath(req.Path)
	if err != nil {
		return nil, err
	}

	mode := fs.FileMode(req.Mode) //nolint:gosec // G115: Mode is always a small positive value
	if mode == 0 {
		mode = 0o644
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if req.Append {
		flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	}
	f, err := os.OpenFile(path, flags, mode) //nolint:gosec // path cleaned; mode caller-chosen
	if err != nil {
		return nil, fileError(err)
	}
	defer f.Close() //nolint:errcheck

	n, err := f.Write(req.Content)
	if err != nil {
		return nil, fileError(err)
	}
	return &pb.WriteFileResponse{BytesWritten: int64(n)}, nil
}

// ListDir lists one directory level.
func (s *SandboxServer) ListDir(ctx context.Context, req *pb.ListDirRequest) (*pb.ListDirResponse, error) {
	if err := s.verifySession(req.SessionId); err != nil {
		return nil, err
	}
	path, err := safePath(req.Path)
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fileError(err)
	}
	out := make([]*pb.FileEntry, 0, len(entries))
	for _, e := range entries {
		entry := &pb.FileEntry{Name: e.Name(), IsDir: e.IsDir()}
		if info, err := e.Info(); err == nil {
			entry.Size = info.Size()
			entry.ModifiedUnix = info.ModTime().Unix()
		}
		out = append(out, entry)
	}
	return &pb.ListDirResponse{Entries: out}, nil
}

// Stat returns metadata for a path.
func (s *SandboxServer) Stat(ctx context.Context, req *pb.StatRequest) (*pb.StatResponse, error) {
	if err := s.verifySession(req.SessionId); err != nil {
		return nil, err
	}
	path, err := safePath(req.Path)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, fileError(err)
	}
	return &pb.StatResponse{
		Size:         info.Size(),
		IsDir:        info.IsDir(),
		ModifiedUnix: info.ModTime().Unix(),
		Mode:         int32(info.Mode().Perm()), //nolint:gosec // G115: Mode() returns a small positive value (file permissions)
	}, nil
}

// Remove deletes a file or directory.
func (s *SandboxServer) Remove(ctx context.Context, req *pb.RemoveRequest) (*pb.RemoveResponse, error) {
	if err := s.verifySession(req.SessionId); err != nil {
		return nil, err
	}
	path, err := safePath(req.Path)
	if err != nil {
		return nil, err
	}
	// Check the same normalized path that the filesystem will receive.
	switch path {
	case "/", "/usr", "/bin", "/sbin", "/etc", "/var", "/home":
		return nil, status.Error(codes.PermissionDenied, "refusing to remove a protected directory")
	}
	if req.Recursive {
		err = os.RemoveAll(path)
	} else {
		err = os.Remove(path)
	}
	if err != nil {
		return nil, fileError(err)
	}
	return &pb.RemoveResponse{}, nil
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func randomSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
