package sandboxgateway

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gw "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func terminalStart(ctx context.Context, client gw.SandboxGatewayClient, start *gw.TerminalRequest) error {
	stream, err := client.Terminal(ctx)
	if err != nil {
		return err
	}
	if err = stream.Send(start); err != nil && err != io.EOF {
		return err
	}
	_, err = stream.Recv()
	return err
}

func TestTerminalAuthorizationAndLegacyGuest(t *testing.T) {
	legacy := &legacyFileGuest{}
	c := startExecStack(t, legacy)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	auth := authed(ctx, "uid1", "ns1", "vm1")
	start := &gw.TerminalRequest{Vm: &gw.VMRef{Namespace: "ns1", VmName: "vm1"}, Rows: 24, Cols: 80, Command: []string{"true"}}
	require.Equal(t, codes.Unauthenticated, status.Code(terminalStart(ctx, c, start)))
	require.Equal(t, codes.InvalidArgument, status.Code(terminalStart(authed(context.Background(), "uid1", "ns1", "vm1"), c, start)))
	require.Equal(t, codes.PermissionDenied, status.Code(terminalStart(authed(ctx, "uid1", "ns1", "other"), c, start)))
	start.Rows = 0
	require.Equal(t, codes.InvalidArgument, status.Code(terminalStart(auth, c, start)))
	require.Zero(t, legacy.opened.Load())
	start.Rows = 24
	require.Equal(t, codes.Unimplemented, status.Code(terminalStart(auth, c, start)))
	require.EqualValues(t, 1, legacy.opened.Load())
}

type shortTerminal struct{ legacyFileGuest }

func (*shortTerminal) Terminal(pb.SandboxControl_TerminalServer) error { return nil }

func TestTerminalRequiresExitStatus(t *testing.T) {
	guest := &shortTerminal{}
	c := startExecStack(t, guest)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := terminalStart(authed(ctx, "uid1", "ns1", "vm1"), c, &gw.TerminalRequest{Vm: &gw.VMRef{Namespace: "ns1", VmName: "vm1"}, Rows: 24, Cols: 80, Command: []string{"true"}})
	require.Equal(t, codes.DataLoss, status.Code(err))
	require.EqualValues(t, 1, guest.opened.Load())
}
