package sandboxgateway

import (
	"context"
	"errors"
	"io"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

// brokerRelay forwards only typed gateway methods. The runtime rechecks the original proof.
type brokerRelay struct {
	gwpb.UnimplementedSandboxGatewayServer
	client gwpb.SandboxGatewayClient
}

func brokerContext(ctx context.Context) context.Context {
	incoming, _ := metadata.FromIncomingContext(ctx)
	out := metadata.MD{}
	for _, key := range []string{metaAuthorization, metaSandboxUID, metaSandboxNS, metaSandboxVMName} {
		if v := incoming.Get(key); len(v) == 1 {
			out.Set(key, v[0])
		}
	}
	return metadata.NewOutgoingContext(ctx, out)
}

// Do not expose broker dial paths in transport failures.
func brokerError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return status.FromContextError(ctxErr).Err()
	}
	if st, ok := status.FromError(err); ok && st.Code() != codes.Unavailable {
		return err
	}
	return status.Error(codes.Unavailable, "broker unavailable")
}

// relayServerStream copies one broker stream to the caller in order, exactly
// once. A broker error ends the relay. A caller send failure exits early:
// no further broker frames are consumed and nothing is retried.
func relayServerStream[Res any](ctx context.Context, ss grpc.ServerStreamingServer[Res], open func(context.Context) (grpc.ServerStreamingClient[Res], error)) error {
	cs, err := open(ctx)
	if err != nil {
		return brokerError(ctx, err)
	}
	for {
		frame, err := cs.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return brokerError(ctx, err)
		}
		if err := ss.Send(frame); err != nil {
			return brokerError(ctx, err)
		}
	}
}

func (b *brokerRelay) Exec(req *gwpb.ExecRequest, ss grpc.ServerStreamingServer[gwpb.ExecFrame]) error {
	ctx := ss.Context()
	return relayServerStream(ctx, ss, func(ctx context.Context) (grpc.ServerStreamingClient[gwpb.ExecFrame], error) {
		return b.client.Exec(brokerContext(ctx), req)
	})
}

func (b *brokerRelay) ReadFile(ctx context.Context, req *gwpb.ReadFileRequest) (*gwpb.ReadFileResponse, error) {
	resp, err := b.client.ReadFile(brokerContext(ctx), req)
	return resp, brokerError(ctx, err)
}

func (b *brokerRelay) WriteFile(ctx context.Context, req *gwpb.WriteFileRequest) (*gwpb.WriteFileResponse, error) {
	resp, err := b.client.WriteFile(brokerContext(ctx), req)
	return resp, brokerError(ctx, err)
}

func (b *brokerRelay) ListDir(ctx context.Context, req *gwpb.ListDirRequest) (*gwpb.ListDirResponse, error) {
	resp, err := b.client.ListDir(brokerContext(ctx), req)
	return resp, brokerError(ctx, err)
}

func (b *brokerRelay) Stat(ctx context.Context, req *gwpb.StatRequest) (*gwpb.StatResponse, error) {
	resp, err := b.client.Stat(brokerContext(ctx), req)
	return resp, brokerError(ctx, err)
}

func (b *brokerRelay) Remove(ctx context.Context, req *gwpb.RemoveRequest) (*gwpb.RemoveResponse, error) {
	resp, err := b.client.Remove(brokerContext(ctx), req)
	return resp, brokerError(ctx, err)
}

// The broker may finish or reject a header while input is still open. Read
// its status concurrently. Returning from the handler unblocks RecvMsg.
func pumpInput[T any](src grpc.ServerStream, dst grpc.ClientStream, cancel context.CancelFunc) {
	for {
		var frame T
		err := src.RecvMsg(&frame)
		if errors.Is(err, io.EOF) {
			_ = dst.CloseSend()
			return
		}
		if err != nil {
			cancel()
			return
		}
		if err = dst.SendMsg(&frame); err != nil {
			// SendMsg reports EOF when the broker already has a status for RecvMsg.
			if !errors.Is(err, io.EOF) {
				cancel()
			}
			return
		}
	}
}

func (b *brokerRelay) UploadFile(ss grpc.ClientStreamingServer[gwpb.UploadFileRequest, gwpb.WriteFileResponse]) error {
	ctx, cancel := context.WithCancel(ss.Context())
	defer cancel()
	cs, err := b.client.UploadFile(brokerContext(ctx))
	if err != nil {
		return brokerError(ctx, err)
	}
	go pumpInput[gwpb.UploadFileRequest](ss, cs, cancel)
	resp := new(gwpb.WriteFileResponse)
	if err = cs.RecvMsg(resp); err != nil {
		return brokerError(ctx, err)
	}
	return ss.SendAndClose(resp)
}

func (b *brokerRelay) DownloadFile(req *gwpb.ReadFileRequest, ss grpc.ServerStreamingServer[gwpb.ReadFileResponse]) error {
	ctx := ss.Context()
	return relayServerStream(ctx, ss, func(ctx context.Context) (grpc.ServerStreamingClient[gwpb.ReadFileResponse], error) {
		return b.client.DownloadFile(brokerContext(ctx), req)
	})
}

func (b *brokerRelay) Terminal(stream grpc.BidiStreamingServer[gwpb.TerminalRequest, gwpb.TerminalFrame]) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	cs, err := b.client.Terminal(brokerContext(ctx))
	if err != nil {
		return brokerError(ctx, err)
	}

	go pumpInput[gwpb.TerminalRequest](stream, cs, cancel)
	for { // broker output -> caller, synchronously
		frame, err := cs.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return brokerError(ctx, err)
		}
		if err := stream.Send(frame); err != nil {
			return brokerError(ctx, err)
		}
	}
}

func (b *brokerRelay) RunProcess(req *gwpb.ExecRequest, ss grpc.ServerStreamingServer[gwpb.ProcessEvent]) error {
	ctx := ss.Context()
	return relayServerStream(ctx, ss, func(ctx context.Context) (grpc.ServerStreamingClient[gwpb.ProcessEvent], error) {
		return b.client.RunProcess(brokerContext(ctx), req)
	})
}

func (b *brokerRelay) CancelProcess(ctx context.Context, req *gwpb.CancelProcessRequest) (*gwpb.CancelProcessResponse, error) {
	resp, err := b.client.CancelProcess(brokerContext(ctx), req)
	return resp, brokerError(ctx, err)
}
