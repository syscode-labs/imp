package sandboxgateway

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

// fakeGateway is a broker stand-in exercising real gRPC streaming semantics
// (ordering, half-close, cancellation, status propagation) over bufconn.
type fakeGateway struct {
	gwpb.UnimplementedSandboxGatewayServer

	mu                sync.Mutex
	seenMD            metadata.MD
	readFileResp      *gwpb.ReadFileResponse
	readFileErr       error
	execFrames        []*gwpb.ExecFrame
	execBlock         bool
	downloadFrames    []*gwpb.ReadFileResponse
	processEvents     []*gwpb.ProcessEvent
	terminalExitEarly bool
}

func (f *fakeGateway) recordMD(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seenMD = md
}

func (f *fakeGateway) recordedMD() metadata.MD {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seenMD
}

// identityErr emulates the runtime auth interceptor: every identity metadata
// field must be present, otherwise the call fails closed with Unauthenticated.
func identityErr(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	for _, key := range []string{metaAuthorization, metaSandboxUID, metaSandboxNS, metaSandboxVMName} {
		if len(md.Get(key)) == 0 {
			return status.Errorf(codes.Unauthenticated, "missing %s", key)
		}
	}
	return nil
}

func (f *fakeGateway) ReadFile(ctx context.Context, _ *gwpb.ReadFileRequest) (*gwpb.ReadFileResponse, error) {
	f.recordMD(ctx)
	if err := identityErr(ctx); err != nil {
		return nil, err
	}
	return f.readFileResp, f.readFileErr
}

func (f *fakeGateway) Exec(_ *gwpb.ExecRequest, ss grpc.ServerStreamingServer[gwpb.ExecFrame]) error {
	f.recordMD(ss.Context())
	if f.execBlock {
		<-ss.Context().Done()
		return ss.Context().Err()
	}
	for _, frame := range f.execFrames {
		if err := ss.Send(frame); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeGateway) DownloadFile(_ *gwpb.ReadFileRequest, ss grpc.ServerStreamingServer[gwpb.ReadFileResponse]) error {
	f.recordMD(ss.Context())
	for _, chunk := range f.downloadFrames {
		if err := ss.Send(chunk); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeGateway) UploadFile(ss grpc.ClientStreamingServer[gwpb.UploadFileRequest, gwpb.WriteFileResponse]) error {
	f.recordMD(ss.Context())
	var total int64
	first := true
	for {
		req, err := ss.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if first {
			if req.GetPath() == "" || req.GetContent() != nil {
				return status.Error(codes.InvalidArgument, "upload header frame must carry a path and no content")
			}
			first = false
			continue
		}
		total += int64(len(req.GetContent()))
	}
	return ss.SendAndClose(&gwpb.WriteFileResponse{BytesWritten: total})
}

func (f *fakeGateway) Terminal(ss grpc.BidiStreamingServer[gwpb.TerminalRequest, gwpb.TerminalFrame]) error {
	f.recordMD(ss.Context())
	if f.terminalExitEarly {
		var start gwpb.TerminalRequest
		if err := ss.RecvMsg(&start); err != nil {
			return err
		}
		if err := ss.Send(&gwpb.TerminalFrame{Output: start.GetInput()}); err != nil {
			return err
		}
		// The guest exits here while the caller's input side stays open.
		return ss.Send(&gwpb.TerminalFrame{ExitCode: 0, Final: true})
	}
	for {
		var req gwpb.TerminalRequest
		if err := ss.RecvMsg(&req); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if len(req.GetInput()) == 0 {
			continue
		} // the start frame has no input
		if err := ss.Send(&gwpb.TerminalFrame{Output: req.GetInput()}); err != nil {
			return err
		}
	}
	return ss.Send(&gwpb.TerminalFrame{ExitCode: 0, Final: true})
}

func (f *fakeGateway) RunProcess(_ *gwpb.ExecRequest, ss grpc.ServerStreamingServer[gwpb.ProcessEvent]) error {
	f.recordMD(ss.Context())
	for _, event := range f.processEvents {
		if err := ss.Send(event); err != nil {
			return err
		}
	}
	return nil
}

// dialGateway serves register over an in-memory listener and returns a client
// for it, so the relay is exercised through real gRPC transports on both hops.
func dialGateway(t *testing.T, register func(*grpc.Server)) gwpb.SandboxGatewayClient {
	t.Helper()
	lis := bufconn.Listen(64 << 10)
	srv := grpc.NewServer()
	register(srv)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return gwpb.NewSandboxGatewayClient(cc)
}

func newRelay(t *testing.T, fake *fakeGateway) gwpb.SandboxGatewayClient {
	t.Helper()
	backend := dialGateway(t, func(s *grpc.Server) { gwpb.RegisterSandboxGatewayServer(s, fake) })
	return dialGateway(t, func(s *grpc.Server) { gwpb.RegisterSandboxGatewayServer(s, &brokerRelay{client: backend}) })
}

func relayCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func identityMD() metadata.MD {
	md := metadata.Pairs(
		metaAuthorization, "bearer token",
		metaSandboxUID, "uid-1",
		metaSandboxNS, "ns-1",
		metaSandboxVMName, "vm-1",
		"x-canary", "must-not-relay",
	)
	return md
}

func requireIdentityMD(t *testing.T, fake *fakeGateway) {
	t.Helper()
	md := fake.recordedMD()
	if md == nil {
		t.Fatal("broker received no metadata")
	}
	for key, want := range map[string]string{
		metaAuthorization: "bearer token",
		metaSandboxUID:    "uid-1",
		metaSandboxNS:     "ns-1",
		metaSandboxVMName: "vm-1",
	} {
		if got := md.Get(key); len(got) != 1 || got[0] != want {
			t.Errorf("broker metadata %s = %q, want exactly [%q]", key, got, want)
		}
	}
	if got := md.Get("x-canary"); len(got) != 0 {
		t.Errorf("non-identity metadata leaked to broker: x-canary=%v", got)
	}
}

func testVM() *gwpb.VMRef {
	return &gwpb.VMRef{Namespace: "ns-1", VmName: "vm-1"}
}

func TestRelayUnaryForwardsIdentityMetadataAndResult(t *testing.T) {
	fake := &fakeGateway{readFileResp: &gwpb.ReadFileResponse{Content: []byte("hi"), Size: 2}}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	resp, err := cc.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: testVM(), Path: "/tmp/in.txt"})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(resp.GetContent()) != "hi" || resp.GetSize() != 2 {
		t.Fatalf("response not passed through: %+v", resp)
	}
	requireIdentityMD(t, fake)
}

func TestRelayPreservesBrokerStatus(t *testing.T) {
	fake := &fakeGateway{readFileErr: status.Error(codes.NotFound, "file missing")}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	_, err := cc.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: testVM(), Path: "/tmp/gone"})
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.NotFound || st.Message() != "file missing" {
		t.Fatalf("broker status not preserved: code=%v msg=%q ok=%v", status.Code(err), st.Message(), ok)
	}
}

func TestRelayUnavailableIsGeneric(t *testing.T) {
	fake := &fakeGateway{readFileErr: status.Error(codes.Unavailable,
		`connection error: desc = "transport: dial unix /run/imp/sockets/ns-1-vm-1.vsock: no such file or directory"`)}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	_, err := cc.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: testVM(), Path: "/tmp/x"})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable", status.Code(err))
	}
	if leaked := strings.Contains(err.Error(), ".vsock"); leaked {
		t.Fatalf("broker path leaked through public error: %v", err)
	}
}

func TestRelayForwardsAuthRejectionWithoutMetadata(t *testing.T) {
	fake := &fakeGateway{readFileResp: &gwpb.ReadFileResponse{Content: []byte("secret")}}
	cc := newRelay(t, fake)

	_, err := cc.ReadFile(relayCtx(t), &gwpb.ReadFileRequest{Vm: testVM(), Path: "/tmp/x"})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("code = %v, want Unauthenticated", status.Code(err))
	}
	if !strings.Contains(err.Error(), "missing authorization") {
		t.Fatalf("broker rejection message not preserved: %v", err)
	}
}

func TestRelayExecStreamsFrames(t *testing.T) {
	fake := &fakeGateway{execFrames: []*gwpb.ExecFrame{
		{Payload: &gwpb.ExecFrame_Stdout{Stdout: "out"}},
		{Payload: &gwpb.ExecFrame_Stderr{Stderr: "err"}},
		{ExitCode: 0, Final: true},
	}}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	stream, err := cc.Exec(ctx, &gwpb.ExecRequest{Vm: testVM(), Command: []string{"echo", "hi"}, TimeoutSeconds: 30})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	var got []*gwpb.ExecFrame
	for {
		frame, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		got = append(got, frame)
	}
	if len(got) != len(fake.execFrames) {
		t.Fatalf("got %d frames, want %d", len(got), len(fake.execFrames))
	}
	for i := range got {
		if !proto.Equal(got[i], fake.execFrames[i]) {
			t.Fatalf("frame %d = %+v, want %+v", i, got[i], fake.execFrames[i])
		}
	}
	requireIdentityMD(t, fake)
}

func TestRelayExecCallerCancel(t *testing.T) {
	fake := &fakeGateway{execBlock: true}
	cc := newRelay(t, fake)
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(relayCtx(t), identityMD()))
	defer cancel()

	stream, err := cc.Exec(ctx, &gwpb.ExecRequest{Vm: testVM(), Command: []string{"sleep"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := stream.Recv(); status.Code(err) != codes.Canceled {
		t.Fatalf("Recv after cancel: code=%v err=%v, want Canceled", status.Code(err), err)
	}
}

func TestRelayUploadRejectedBeforeHalfClose(t *testing.T) {
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())
	upload, err := newRelay(t, &fakeGateway{}).UploadFile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upload.Send(&gwpb.UploadFileRequest{Content: []byte("invalid header")}); err != nil {
		t.Fatal(err)
	}
	// A rejected header must reach the caller even while input stays open.
	if err = upload.RecvMsg(&gwpb.WriteFileResponse{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected header rejection, got %v", err)
	}
}

func TestRelayUploadHalfCloseCommits(t *testing.T) {
	fake := &fakeGateway{}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	us, err := cc.UploadFile(ctx)
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if err := us.Send(&gwpb.UploadFileRequest{Vm: testVM(), Path: "/tmp/out", Size: 5}); err != nil {
		t.Fatalf("send header: %v", err)
	}
	if err := us.Send(&gwpb.UploadFileRequest{Content: []byte("he")}); err != nil {
		t.Fatalf("send chunk: %v", err)
	}
	if err := us.Send(&gwpb.UploadFileRequest{Content: []byte("llo")}); err != nil {
		t.Fatalf("send chunk: %v", err)
	}
	resp, err := us.CloseAndRecv()
	if err != nil {
		t.Fatalf("CloseAndRecv: %v", err)
	}
	if resp.GetBytesWritten() != 5 {
		t.Fatalf("bytes_written = %d, want 5", resp.GetBytesWritten())
	}
	requireIdentityMD(t, fake)
}

func TestRelayDownloadStreamsChunks(t *testing.T) {
	fake := &fakeGateway{downloadFrames: []*gwpb.ReadFileResponse{
		{Content: []byte("aa"), Size: 4},
		{Content: []byte("bb"), Size: 4},
	}}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	stream, err := cc.DownloadFile(ctx, &gwpb.ReadFileRequest{Vm: testVM(), Path: "/tmp/blob"})
	if err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	var got []*gwpb.ReadFileResponse
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		got = append(got, chunk)
	}
	if len(got) != len(fake.downloadFrames) {
		t.Fatalf("got %d chunks, want %d", len(got), len(fake.downloadFrames))
	}
	for i := range got {
		if !proto.Equal(got[i], fake.downloadFrames[i]) {
			t.Fatalf("chunk %d = %+v, want %+v", i, got[i], fake.downloadFrames[i])
		}
	}
	requireIdentityMD(t, fake)
}

func TestRelayRunProcessEvents(t *testing.T) {
	fake := &fakeGateway{processEvents: []*gwpb.ProcessEvent{
		{Handle: "h1", Final: false},
		{Handle: "h1", Final: true, ExitCode: 0},
	}}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	stream, err := cc.RunProcess(ctx, &gwpb.ExecRequest{Vm: testVM(), Command: []string{"bg"}})
	if err != nil {
		t.Fatalf("RunProcess: %v", err)
	}
	var got []*gwpb.ProcessEvent
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		got = append(got, event)
	}
	if len(got) != len(fake.processEvents) {
		t.Fatalf("got %d events, want %d", len(got), len(fake.processEvents))
	}
	for i := range got {
		if !proto.Equal(got[i], fake.processEvents[i]) {
			t.Fatalf("event %d = %+v, want %+v", i, got[i], fake.processEvents[i])
		}
	}
	requireIdentityMD(t, fake)
}

func TestRelayTerminalBidiHalfClose(t *testing.T) {
	fake := &fakeGateway{}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	ts, err := cc.Terminal(ctx)
	if err != nil {
		t.Fatalf("Terminal: %v", err)
	}
	if err := ts.Send(&gwpb.TerminalRequest{Vm: testVM(), Command: []string{"sh"}, Rows: 24, Cols: 80}); err != nil {
		t.Fatalf("send start: %v", err)
	}
	for _, in := range []string{"a", "b"} {
		if err := ts.Send(&gwpb.TerminalRequest{Input: []byte(in)}); err != nil {
			t.Fatalf("send input: %v", err)
		}
		frame, err := ts.Recv()
		if err != nil || string(frame.GetOutput()) != in {
			t.Fatalf("echo %q: frame=%+v err=%v", in, frame, err)
		}
	}
	// Half-close must hang up the terminal; the fake only sends the final
	// frame after it observes the caller's EOF, so this also proves the
	// relay forwards half-close instead of swallowing it.
	if err := ts.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	final, err := ts.Recv()
	if err != nil || !final.GetFinal() || final.GetExitCode() != 0 {
		t.Fatalf("final frame = %+v err=%v, want final exit 0", final, err)
	}
	if _, err := ts.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("stream did not end cleanly: %v", err)
	}
	requireIdentityMD(t, fake)
}

func TestRelayTerminalCallerCancel(t *testing.T) {
	fake := &fakeGateway{}
	cc := newRelay(t, fake)
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(relayCtx(t), identityMD()))
	defer cancel()

	ts, err := cc.Terminal(ctx)
	if err != nil {
		t.Fatalf("Terminal: %v", err)
	}
	if err := ts.Send(&gwpb.TerminalRequest{Vm: testVM(), Command: []string{"sh"}, Rows: 24, Cols: 80}); err != nil {
		t.Fatalf("send start: %v", err)
	}
	if err := ts.Send(&gwpb.TerminalRequest{Input: []byte("input")}); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Recv(); err != nil {
		t.Fatalf("Recv: %v", err)
	}
	cancel()
	if _, err := ts.Recv(); status.Code(err) != codes.Canceled {
		t.Fatalf("Recv after cancel: code=%v err=%v, want Canceled", status.Code(err), err)
	}
}

// TestRelayTerminalGuestExitWithOpenInput proves the relay returns as soon as
// the broker stream ends, even though a terminal client keeps its input side
// open until the final frame: the caller still receives the final frame and a
// clean end of stream without ever half-closing. The old two-pump handler
// waited on caller input first and deadlocked here until the deadline.
func TestRelayTerminalGuestExitWithOpenInput(t *testing.T) {
	fake := &fakeGateway{terminalExitEarly: true}
	cc := newRelay(t, fake)
	ctx := metadata.NewOutgoingContext(relayCtx(t), identityMD())

	ts, err := cc.Terminal(ctx)
	if err != nil {
		t.Fatalf("Terminal: %v", err)
	}
	if err := ts.Send(&gwpb.TerminalRequest{Vm: testVM(), Command: []string{"exit"}, Rows: 24, Cols: 80}); err != nil {
		t.Fatalf("send start: %v", err)
	}
	echo, err := ts.Recv()
	if err != nil || echo.GetFinal() {
		t.Fatalf("echo frame = %+v err=%v, want non-final echo", echo, err)
	}
	final, err := ts.Recv()
	if err != nil || !final.GetFinal() || final.GetExitCode() != 0 {
		t.Fatalf("final frame = %+v err=%v, want final exit 0", final, err)
	}
	// Deliberately no CloseSend: caller input stays open past guest exit.
	if _, err := ts.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("stream did not end cleanly after guest exit: %v", err)
	}
	requireIdentityMD(t, fake)
}
