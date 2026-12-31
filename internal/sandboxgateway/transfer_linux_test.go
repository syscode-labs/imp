//go:build linux

package sandboxgateway

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/syscode-labs/imp/internal/guest"
	gw "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func transferStack(t *testing.T) (gw.SandboxGatewayClient, context.Context, *gw.VMRef) {
	t.Helper()
	t.Setenv("IMP_SANDBOX_CONTROL_TOKEN", testGuestToken())
	c := startExecStack(t, guest.NewSandboxServer())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return c, authed(ctx, "uid1", "ns1", "vm1"), &gw.VMRef{Namespace: "ns1", VmName: "vm1"}
}

func TestUnaryFileErrors(t *testing.T) {
	c, ctx, vm := transferStack(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "missing", "file")
	check := func(err error, want codes.Code) {
		t.Helper()
		require.Equal(t, want, status.Code(err))
		require.NotContains(t, status.Convert(err).Message(), dir)
	}

	_, err := c.ReadFile(ctx, &gw.ReadFileRequest{Vm: vm, Path: path})
	check(err, codes.NotFound)
	_, err = c.WriteFile(ctx, &gw.WriteFileRequest{Vm: vm, Path: path})
	check(err, codes.NotFound)
	_, err = c.ListDir(ctx, &gw.ListDirRequest{Vm: vm, Path: path})
	check(err, codes.NotFound)
	_, err = c.Stat(ctx, &gw.StatRequest{Vm: vm, Path: path})
	check(err, codes.NotFound)
	_, err = c.Remove(ctx, &gw.RemoveRequest{Vm: vm, Path: path})
	check(err, codes.NotFound)
	_, err = c.Remove(ctx, &gw.RemoveRequest{Vm: vm, Path: path, Recursive: true})
	require.NoError(t, err)

	_, err = c.Stat(ctx, &gw.StatRequest{Vm: vm, Path: ""})
	check(err, codes.InvalidArgument)
	_, err = c.Stat(ctx, &gw.StatRequest{Vm: vm, Path: "/proc/self"})
	check(err, codes.PermissionDenied)
	_, err = c.ReadFile(ctx, &gw.ReadFileRequest{Vm: vm, Path: dir})
	check(err, codes.FailedPrecondition)
	_, err = c.WriteFile(ctx, &gw.WriteFileRequest{Vm: vm, Path: dir})
	check(err, codes.FailedPrecondition)
	leaf := filepath.Join(dir, "leaf")
	require.NoError(t, os.WriteFile(leaf, nil, 0o600))
	_, err = c.ListDir(ctx, &gw.ListDirRequest{Vm: vm, Path: leaf})
	check(err, codes.FailedPrecondition)
	_, err = c.Remove(ctx, &gw.RemoveRequest{Vm: vm, Path: dir})
	check(err, codes.FailedPrecondition)
	require.FileExists(t, leaf)
}

func TestTransferRoundTrip(t *testing.T) {
	c, ctx, vm := transferStack(t)
	for _, size := range []int{0, 64 << 10, (1 << 20) + 17} {
		data := bytes.Repeat([]byte{0, 1, 2, 255}, size/4+1)[:size]
		path := filepath.Join(t.TempDir(), "data")
		var frames []*gw.UploadFileRequest
		for part := range slices.Chunk(data, 64<<10) {
			frames = append(frames, &gw.UploadFileRequest{Content: part})
		}
		header := &gw.UploadFileRequest{Vm: vm, Path: path, Size: int64(size)}
		written, err := upload(t, c, ctx, header, frames...)
		require.NoError(t, err)
		require.Equal(t, int64(size), written.BytesWritten)
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, data, b)
		stream, err := c.DownloadFile(ctx, &gw.ReadFileRequest{Vm: vm, Path: path})
		require.NoError(t, err)
		received := 0
		frameCount := 0
		for {
			chunk, err := stream.Recv()
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			frameCount++
			require.Equal(t, int64(size), chunk.Size)
			require.False(t, chunk.Truncated)
			require.Len(t, chunk.Content, min(size-received, 64<<10))
			require.True(t, bytes.Equal(data[received:received+len(chunk.Content)], chunk.Content))
			received += len(chunk.Content)
		}
		require.Equal(t, size, received)
		require.Equal(t, max(1, len(frames)), frameCount)
		_, err = upload(t, c, ctx, &gw.UploadFileRequest{Vm: vm, Path: path})
		require.Equal(t, codes.AlreadyExists, status.Code(err))
		original, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, data, original)
	}
}

func TestTransferRejectsIncompleteWrites(t *testing.T) {
	c, ctx, vm := transferStack(t)
	dir := t.TempDir()
	header := &gw.UploadFileRequest{Vm: vm, Path: filepath.Join(dir, "upload"), Size: 1}
	for _, frames := range [][]*gw.UploadFileRequest{
		nil, {{}}, {{Content: []byte("ab")}}, {{Content: []byte("x")}, {Content: []byte("x")}},
		{{Content: []byte("x"), Path: "other"}}, {{Vm: vm, Content: []byte("x")}},
	} {
		_, err := upload(t, c, ctx, header, frames...)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	}
	for _, size := range []int64{-1, (64 << 20) + 1} {
		header.Size = size
		_, err := upload(t, c, ctx, header)
		if size < 0 {
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		} else {
			require.Equal(t, codes.ResourceExhausted, status.Code(err))
		}
	}
	require.Eventually(t, func() bool { list, err := os.ReadDir(dir); return err == nil && len(list) == 0 }, 3*time.Second, 10*time.Millisecond)
}

func TestTransferCancellationBeforeCommit(t *testing.T) {
	c, ctx, vm := transferStack(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "never-published")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.UploadFile(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&gw.UploadFileRequest{Vm: vm, Path: path, Size: 1}))
	require.NoError(t, stream.Send(&gw.UploadFileRequest{Content: []byte("x")}))
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 || entries[0].Name() == "never-published" {
			return false
		}
		info, err := entries[0].Info()
		return err == nil && info.Size() == 1
	}, 3*time.Second, 10*time.Millisecond)
	cancel()
	_, err = stream.CloseAndRecv()
	require.Equal(t, codes.Canceled, status.Code(err))
	require.Eventually(t, func() bool {
		list, err := os.ReadDir(dir)
		return err == nil && len(list) == 0
	}, 3*time.Second, 10*time.Millisecond)
}

func TestTransferPaths(t *testing.T) {
	c, ctx, vm := transferStack(t)
	d := t.TempDir()
	path := filepath.Join(d, "data")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0600))
	require.NoError(t, os.Symlink(d, filepath.Join(d, "alias")))
	require.NoError(t, os.Symlink(path, filepath.Join(d, "link")))
	for _, p := range []string{"relative", d + "/../other", "/proc/version", "/sys/devices", "/dev/null", d + "/alias/data", d + "/link", d} {
		stream, err := c.DownloadFile(ctx, &gw.ReadFileRequest{Vm: vm, Path: p})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Error(t, err, p)
		_, err = upload(t, c, ctx, &gw.UploadFileRequest{Vm: vm, Path: p})
		require.Error(t, err, p)
	}
	_, err := upload(t, c, ctx, &gw.UploadFileRequest{Vm: vm, Path: d + "/alias/new"})
	require.Error(t, err)
	_, err = os.Stat(d + "/new")
	require.ErrorIs(t, err, os.ErrNotExist)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
	require.NoError(t, os.Truncate(path, (64<<20)+1))
	stream, err := c.DownloadFile(ctx, &gw.ReadFileRequest{Vm: vm, Path: path})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
}
