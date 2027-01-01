// Package sandboxterm validates foreground terminal frames at both RPC boundaries.
package sandboxterm

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The incoming deadline also bounds Recv and Send on a stalled stream.
func Deadline(ctx context.Context) error {
	end, ok := ctx.Deadline()
	if !ok || time.Until(end) > time.Minute {
		return status.Error(codes.InvalidArgument, "terminal requires a deadline within 60 seconds")
	}
	return status.FromContextError(ctx.Err()).Err()
}

func dimensions(rows, cols uint32) error {
	if rows == 0 || rows > 65535 || cols == 0 || cols > 65535 {
		return status.Error(codes.InvalidArgument, "terminal dimensions must be in 1..65535")
	}
	return nil
}

func Start(command []string, rows, cols uint32, input []byte) error {
	if len(command) == 0 || command[0] == "" || len(input) != 0 {
		return status.Error(codes.InvalidArgument, "expected terminal command and dimensions without input")
	}
	return dimensions(rows, cols)
}

// Budget includes resize requests so small frames cannot evade the input limit.
type Budget struct{ frames, bytes int }

func (b *Budget) Check(repeated bool, rows, cols uint32, input []byte) error {
	b.frames++
	b.bytes += len(input)
	if b.frames > 4096 || len(input) > 16<<10 || b.bytes > 1<<20 {
		return status.Error(codes.ResourceExhausted, "terminal input limit exceeded")
	}
	if repeated || len(input) > 0 && (rows != 0 || cols != 0) {
		return status.Error(codes.InvalidArgument, "expected terminal input or resize")
	}
	if len(input) == 0 {
		return dimensions(rows, cols)
	}
	return nil
}
