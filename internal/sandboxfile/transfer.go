// Package sandboxfile defines the streaming file contract shared by the gateway and guest.
package sandboxfile

import (
	"context"
	"io"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	ChunkSize = 64 << 10
	MaxSize   = 64 << 20
)

// A deadline on the incoming stream also bounds a blocked Recv or Send.
// A timeout on a derived context alone cannot interrupt those calls.
func CheckDeadline(ctx context.Context) error {
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > time.Minute {
		return status.Error(codes.InvalidArgument, "file transfer requires a deadline within 60 seconds")
	}
	return status.FromContextError(ctx.Err()).Err()
}

func CheckSize(size int64) error {
	if size < 0 {
		return status.Error(codes.InvalidArgument, "negative file size")
	}
	if size > MaxSize {
		return status.Error(codes.ResourceExhausted, "file exceeds 64 MiB")
	}
	return nil
}

func CheckHeader(size int64, content []byte, err error) error {
	if err == io.EOF || len(content) != 0 {
		return status.Error(codes.InvalidArgument, "expected upload header without content")
	}
	if err != nil {
		return err
	}
	return CheckSize(size)
}

// Receive accepts exactly the declared bytes and requires the sender to finish.
// A short, extra or repeated header frame never reaches the commit step.
func Receive(size int64, recv func() ([]byte, error), write func([]byte) error) error {
	for {
		data, err := recv()
		if err == io.EOF {
			if size == 0 {
				return nil
			}
			return status.Error(codes.InvalidArgument, "incomplete upload")
		}
		if err != nil {
			return err
		}
		if size == 0 || int64(len(data)) != min(size, ChunkSize) {
			return status.Error(codes.InvalidArgument, "invalid upload chunk size")
		}
		if err = write(data); err != nil {
			return err
		}
		size -= int64(len(data))
	}
}
