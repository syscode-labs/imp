//go:build linux

package guest

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
	"github.com/syscode-labs/imp/internal/sandboxfile"
)

func fileError(err error) error {
	switch {
	case errors.Is(err, unix.ENOENT):
		return status.Error(codes.NotFound, "file or parent directory not found")
	case errors.Is(err, unix.EISDIR), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ENOTEMPTY):
		return status.Error(codes.FailedPrecondition, "operation does not match file or directory state")
	case errors.Is(err, unix.EEXIST):
		return status.Error(codes.AlreadyExists, "upload destination exists")
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM), errors.Is(err, unix.ELOOP):
		return status.Error(codes.PermissionDenied, "file path is not accessible")
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		return status.Error(codes.ResourceExhausted, "insufficient space for file")
	case errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP):
		return status.Error(codes.FailedPrecondition, "guest filesystem lacks required file operations")
	default:
		return status.Error(codes.Internal, "guest file operation failed")
	}
}

// Resolve the parent once without following links. All later operations use
// that directory descriptor, even if its path changes during the transfer.
func transferParent(path string) (int, string, error) {
	clean, err := safePath(path)
	if err != nil || clean != path || path == "/" || path == "/dev" || strings.HasPrefix(path, "/dev/") {
		return -1, "", status.Error(codes.InvalidArgument, "expected a clean, absolute guest file path")
	}
	dir, err := unix.Openat2(unix.AT_FDCWD, filepath.Dir(path), &unix.OpenHow{
		Flags: unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_PATH, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return -1, "", fileError(err)
	}
	return dir, filepath.Base(path), nil
}

func (s *SandboxServer) UploadFile(stream pb.SandboxControl_UploadFileServer) error {
	ctx := stream.Context()
	if err := sandboxfile.CheckDeadline(ctx); err != nil {
		return err
	}
	header, err := stream.Recv()
	if err = sandboxfile.CheckHeader(header.GetSize(), header.GetContent(), err); err != nil {
		return err
	}
	if err = s.verifySession(header.SessionId); err != nil {
		return err
	}
	dir, name, err := transferParent(header.Path)
	if err != nil {
		return err
	}
	defer unix.Close(dir) //nolint:errcheck
	// Publish only a complete file. Never truncate an existing destination.
	tmp := ".imp-upload-" + rand.Text()
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CLOEXEC|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return fileError(err)
	}
	file := os.NewFile(uintptr(fd), tmp)
	defer func() {
		if tmp != "" {
			_ = unix.Unlinkat(dir, tmp, 0)
		}
	}()
	err = sandboxfile.Receive(header.Size, func() ([]byte, error) {
		chunk, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if chunk.SessionId != "" || chunk.Path != "" || chunk.Size != 0 {
			return nil, status.Error(codes.InvalidArgument, "repeated upload header")
		}
		return chunk.Content, nil
	}, func(data []byte) error {
		if _, err := file.Write(data); err != nil {
			return fileError(err)
		}
		return nil
	})
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return fileError(closeErr)
	}
	if err = s.verifySession(header.SessionId); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if err = unix.Renameat2(dir, tmp, dir, name, unix.RENAME_NOREPLACE); err != nil {
		return fileError(err)
	}
	tmp = ""
	return stream.SendAndClose(&pb.WriteFileResponse{BytesWritten: header.Size})
}

func (s *SandboxServer) DownloadFile(req *pb.ReadFileRequest, stream pb.SandboxControl_DownloadFileServer) error {
	if err := s.verifySession(req.SessionId); err != nil {
		return err
	}
	if err := sandboxfile.CheckDeadline(stream.Context()); err != nil {
		return err
	}
	dir, name, err := transferParent(req.Path)
	if err != nil {
		return err
	}
	defer unix.Close(dir) //nolint:errcheck
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return fileError(err)
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close() //nolint:errcheck
	info, err := file.Stat()
	if err != nil {
		return fileError(err)
	}
	if !info.Mode().IsRegular() {
		return status.Error(codes.InvalidArgument, "expected a regular file")
	}
	size := info.Size()
	if err = sandboxfile.CheckSize(size); err != nil {
		return err
	}
	for remaining := size; ; {
		if err = s.verifySession(req.SessionId); err != nil {
			return err
		}
		data := make([]byte, min(remaining, sandboxfile.ChunkSize))
		if _, err = io.ReadFull(file, data); err != nil {
			return status.Error(codes.DataLoss, "cannot read declared file size")
		}
		if err = stream.Send(&pb.ReadFileResponse{Size: size, Content: data}); err != nil {
			return err
		}
		remaining -= int64(len(data))
		if remaining == 0 {
			return nil
		}
	}
}
