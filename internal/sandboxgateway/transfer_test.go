package sandboxgateway

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gw "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func TestTransferHeaderWaitBounds(t *testing.T) {
	s, _, _, vm := waitFixture(t)
	client := gatewayClient(t, s)
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	ctx = authed(ctx, "uid1", vm.Namespace, vm.VmName)
	waitFor := func(count int) {
		t.Helper()
		require.Eventually(t, func() bool {
			s.waiting.mu.Lock()
			defer s.waiting.mu.Unlock()
			return s.waiting.count == count && s.waiting.bytes == 0
		}, 3*time.Second, time.Millisecond)
	}
	pending, cancel := context.WithCancel(ctx)
	defer cancel()
	for range maxWaitingRequests {
		_, err := client.UploadFile(pending)
		require.NoError(t, err)
	}
	waitFor(maxWaitingRequests)
	_, err := client.Stat(ctx, &gw.StatRequest{Vm: vm, Path: "/file"})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	probe := func() codes.Code {
		stream, err := client.UploadFile(ctx)
		require.NoError(t, err)
		_, err = stream.CloseAndRecv()
		return status.Code(err)
	}
	require.Equal(t, codes.ResourceExhausted, probe())
	cancel()
	waitFor(0)
	require.Equal(t, codes.InvalidArgument, probe()) // Empty header now reaches validation.
	waitFor(0)
}

type legacyFileGuest struct {
	pb.UnimplementedSandboxControlServer
	opened atomic.Int32
}

func (g *legacyFileGuest) OpenSession(context.Context, *pb.OpenSessionRequest) (*pb.OpenSessionResponse, error) {
	g.opened.Add(1)
	return &pb.OpenSessionResponse{SessionId: "test-transfer"}, nil
}

func TestTransferAuthorizationAndLegacyGuest(t *testing.T) {
	old := &legacyFileGuest{}
	client := startExecStack(t, old)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	authorized := authed(ctx, "uid1", "ns1", "vm1")
	for _, tc := range []struct {
		ctx           context.Context
		namespace, vm string
		want          codes.Code
	}{
		{ctx, "ns1", "vm1", codes.Unauthenticated},
		{authorized, "ns1", "vm2", codes.PermissionDenied},
		{authorized, "ns2", "vm1", codes.PermissionDenied},
		{authed(context.Background(), "uid1", "ns1", "vm1"), "ns1", "vm1", codes.InvalidArgument},
		{authorized, "ns1", "vm1", codes.Unimplemented},
	} {
		target := &gw.VMRef{Namespace: tc.namespace, VmName: tc.vm}
		_, err := upload(t, client, tc.ctx, &gw.UploadFileRequest{Vm: target, Path: "/test"})
		require.Equal(t, tc.want, status.Code(err), "%v", err)
		stream, err := client.DownloadFile(tc.ctx, &gw.ReadFileRequest{Vm: target, Path: "/test"})
		if err == nil {
			_, err = stream.Recv()
		}
		require.Equal(t, tc.want, status.Code(err), "%v", err)
		if tc.want != codes.Unimplemented {
			require.Zero(t, old.opened.Load())
		}
	}
	require.Equal(t, int32(2), old.opened.Load())
}

type incompleteDownload struct{ legacyFileGuest }

func (*incompleteDownload) DownloadFile(_ *pb.ReadFileRequest, stream pb.SandboxControl_DownloadFileServer) error {
	return stream.Send(&pb.ReadFileResponse{Size: 65537, Content: make([]byte, 65536)})
}

func TestTransferMissingFinalBytes(t *testing.T) {
	client := startExecStack(t, &incompleteDownload{})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := client.DownloadFile(authed(ctx, "uid1", "ns1", "vm1"), &gw.ReadFileRequest{Vm: &gw.VMRef{Namespace: "ns1", VmName: "vm1"}, Path: "/test"})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Equal(t, codes.DataLoss, status.Code(err))
}

func upload(t *testing.T, c gw.SandboxGatewayClient, ctx context.Context, header *gw.UploadFileRequest, frames ...*gw.UploadFileRequest) (*gw.WriteFileResponse, error) {
	t.Helper()
	stream, err := c.UploadFile(ctx)
	if err != nil {
		return nil, err
	}
	for _, frame := range append([]*gw.UploadFileRequest{header}, frames...) {
		if err = stream.Send(frame); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
	}
	return stream.CloseAndRecv()
}
