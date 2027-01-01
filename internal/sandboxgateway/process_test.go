package sandboxgateway

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gw "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func TestProcessAuthorizationAndLegacyGuest(t *testing.T) {
	old := &legacyFileGuest{}
	c := startExecStack(t, old)
	vm := &gw.VMRef{Namespace: "ns1", VmName: "vm1"}
	auth := authed(t.Context(), "uid1", "ns1", "vm1")
	run := func(ctx context.Context, seconds int32) codes.Code {
		s, err := c.RunProcess(ctx, &gw.ExecRequest{Vm: vm, Command: []string{"true"}, TimeoutSeconds: seconds})
		if err == nil {
			_, err = s.Recv()
		}
		return status.Code(err)
	}
	for _, tc := range []struct {
		ctx  context.Context
		want codes.Code
	}{
		{t.Context(), codes.Unauthenticated},
		{authed(t.Context(), "uid1", "ns1", "vm2"), codes.PermissionDenied},
	} {
		require.Equal(t, tc.want, run(tc.ctx, 0))
		_, err := c.CancelProcess(tc.ctx, &gw.CancelProcessRequest{Vm: vm, Handle: "test"})
		require.Equal(t, tc.want, status.Code(err))
	}
	require.Equal(t, codes.InvalidArgument, run(auth, 61))
	_, err := c.CancelProcess(auth, &gw.CancelProcessRequest{Vm: vm})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Zero(t, old.opened.Load())
	require.Equal(t, codes.Unimplemented, run(auth, 0))
	require.EqualValues(t, 1, old.opened.Load())
}

type lostProcess struct {
	legacyFileGuest
	starts atomic.Int32
}

func (g *lostProcess) RunProcess(_ *pb.ExecRequest, st pb.SandboxControl_RunProcessServer) error {
	g.starts.Add(1)
	return st.Send(&pb.ProcessEvent{Handle: "started"})
}

func TestProcessLostExitIsNotReplayed(t *testing.T) {
	guest := &lostProcess{}
	c := startExecStack(t, guest)
	st, err := c.RunProcess(authed(t.Context(), "uid1", "ns1", "vm1"), &gw.ExecRequest{Vm: &gw.VMRef{Namespace: "ns1", VmName: "vm1"}, Command: []string{"true"}})
	require.NoError(t, err)
	_, err = st.Recv()
	require.NoError(t, err)
	_, err = st.Recv()
	require.Equal(t, codes.DataLoss, status.Code(err))
	require.EqualValues(t, 1, guest.starts.Load())
}
