package sandboxgateway

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sandboxpb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func testGuestToken() string { return GuestToken([]byte(testKey), "uid1", "ns1", "vm1") }

func startExecStack(t *testing.T, service sandboxpb.SandboxControlServer) gwpb.SandboxGatewayClient {
	t.Helper()
	server, _, listener, _ := waitFixture(t)
	g := grpc.NewServer()
	sandboxpb.RegisterSandboxControlServer(g, service)
	go func() { _ = g.Serve(proxyListener{listener}) }()
	t.Cleanup(g.Stop)
	return gatewayClient(t, server)
}

type interruptedExec struct {
	fakeGuest
	fail  codes.Code
	calls atomic.Int32
}

func (f *interruptedExec) OpenSession(ctx context.Context, req *sandboxpb.OpenSessionRequest) (*sandboxpb.OpenSessionResponse, error) {
	session, err := f.fakeGuest.OpenSession(ctx, req)
	if err == nil {
		session.ExecStream = true
	}
	return session, err
}

func (f *interruptedExec) Exec(context.Context, *sandboxpb.ExecRequest) (*sandboxpb.ExecResponse, error) {
	f.calls.Add(1)
	return nil, status.Error(codes.Internal, "unexpected retry")
}

func (f *interruptedExec) ExecStream(_ *sandboxpb.ExecRequest, stream sandboxpb.SandboxControl_ExecStreamServer) error {
	f.calls.Add(1)
	if f.fail == codes.Unimplemented {
		return status.Error(f.fail, "guest stopped")
	}
	if err := stream.Send(&sandboxpb.ExecResponse{Stdout: "started"}); err != nil {
		return err
	}
	return status.Error(f.fail, "guest stopped")
}

func TestExecDoesNotReplay(t *testing.T) {
	for _, fail := range []codes.Code{codes.Unimplemented, codes.Unavailable, codes.OK} {
		t.Run(fail.String(), func(t *testing.T) {
			service := &interruptedExec{fakeGuest: fakeGuest{token: testGuestToken()}, fail: fail}
			c := startExecStack(t, service)
			stream, err := c.Exec(authed(t.Context(), "uid1", "ns1", "vm1"), &gwpb.ExecRequest{
				Vm: &gwpb.VMRef{Namespace: "ns1", VmName: "vm1"}, Command: []string{"once"},
			})
			require.NoError(t, err)
			if fail != codes.Unimplemented {
				frame, err := stream.Recv()
				require.NoError(t, err)
				require.Equal(t, "started", frame.GetStdout())
				require.False(t, frame.Final)
			}
			_, err = stream.Recv()
			want := fail
			if fail == codes.OK {
				want = codes.DataLoss
			} // EOF without a terminal frame
			require.Equal(t, want, status.Code(err))
			require.EqualValues(t, 1, service.calls.Load())
		})
	}
}
