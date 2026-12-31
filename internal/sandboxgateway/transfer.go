package sandboxgateway

import (
	"context"
	"io"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sandboxpb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
	"github.com/syscode-labs/imp/internal/sandboxfile"
)

func (s *Server) UploadFile(stream gwpb.SandboxGateway_UploadFileServer) error {
	ctx := stream.Context()
	if err := sandboxfile.CheckDeadline(ctx); err != nil {
		return err
	}
	// A client can open the stream without sending its first frame. Count
	// that wait until connectGuest can charge the decoded header by size.
	if !s.waiting.reserve(0) {
		return status.Error(codes.ResourceExhausted, "gateway upload wait limit reached")
	}
	header, err := stream.Recv()
	s.waiting.release(0)
	if err = sandboxfile.CheckHeader(header.GetSize(), header.GetContent(), err); err != nil {
		return err
	}
	socket, err := s.requireVM(ctx, header.GetVm())
	if err != nil {
		return err
	}
	return s.withSession(ctx, socket, header, func(ctx context.Context, c sandboxpb.SandboxControlClient, session *sandboxpb.OpenSessionResponse) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		dst, err := c.UploadFile(ctx)
		if err != nil {
			return err
		}
		send := func(msg *sandboxpb.UploadFileRequest) error {
			err := dst.Send(msg)
			if err == io.EOF {
				// Send reports EOF when the guest has already returned its status.
				if _, err = dst.CloseAndRecv(); err == nil {
					return status.Error(codes.DataLoss, "guest ended upload early")
				}
			}
			return err
		}
		if err = send(&sandboxpb.UploadFileRequest{SessionId: session.GetSessionId(), Path: header.Path, Size: header.Size}); err != nil {
			return err
		}
		err = sandboxfile.Receive(header.Size, func() ([]byte, error) {
			chunk, err := stream.Recv()
			if err != nil {
				return nil, err
			}
			if chunk.Vm != nil || chunk.Path != "" || chunk.Size != 0 {
				return nil, status.Error(codes.InvalidArgument, "repeated upload header")
			}
			return chunk.Content, nil
		}, func(data []byte) error { return send(&sandboxpb.UploadFileRequest{Content: data}) })
		if err != nil {
			return err
		}
		// Only a complete and still authorized upload may ask the guest to commit.
		if _, err = s.authorize(ctx); err != nil {
			return err
		}
		result, err := dst.CloseAndRecv()
		if err != nil {
			return err
		}
		if result.BytesWritten != header.Size {
			return status.Error(codes.DataLoss, "guest reported an incorrect upload size")
		}
		return stream.SendAndClose(&gwpb.WriteFileResponse{BytesWritten: result.BytesWritten})
	})
}

func (s *Server) DownloadFile(req *gwpb.ReadFileRequest, stream gwpb.SandboxGateway_DownloadFileServer) error {
	ctx := stream.Context()
	socket, err := s.requireVM(ctx, req.GetVm())
	if err != nil {
		return err
	}
	if err = sandboxfile.CheckDeadline(ctx); err != nil {
		return err
	}
	return s.withSession(ctx, socket, req, func(ctx context.Context, c sandboxpb.SandboxControlClient, session *sandboxpb.OpenSessionResponse) error {
		src, err := c.DownloadFile(ctx, &sandboxpb.ReadFileRequest{SessionId: session.GetSessionId(), Path: req.Path})
		if err != nil {
			return err
		}
		var size, received int64
		first := true
		for {
			chunk, err := src.Recv()
			if err == io.EOF {
				if first || received != size {
					return status.Error(codes.DataLoss, "incomplete download")
				}
				return nil
			}
			if err != nil {
				return err
			}
			if first {
				size = chunk.Size
				if err = sandboxfile.CheckSize(size); err != nil {
					return err
				}
			}
			if (!first && received == size) || chunk.Truncated || chunk.Size != size || int64(len(chunk.Content)) != min(size-received, sandboxfile.ChunkSize) {
				return status.Error(codes.DataLoss, "inconsistent download chunk")
			}
			if _, err = s.authorize(ctx); err != nil {
				return err
			}
			if err = stream.Send(&gwpb.ReadFileResponse{Content: chunk.Content, Size: size}); err != nil {
				return err
			}
			received += int64(len(chunk.Content))
			first = false
		}
	})
}
