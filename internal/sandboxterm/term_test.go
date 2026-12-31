package sandboxterm

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTerminalInputBudget(t *testing.T) {
	var data, resize Budget
	block := make([]byte, 16<<10)
	for range 64 {
		require.NoError(t, data.Check(false, 0, 0, block))
	}
	require.Equal(t, codes.ResourceExhausted, status.Code(data.Check(false, 0, 0, block[:1])))
	for range 4096 {
		require.NoError(t, resize.Check(false, 24, 80, nil))
	}
	require.Equal(t, codes.ResourceExhausted, status.Code(resize.Check(false, 24, 80, nil)))
	for _, err := range []error{
		Start(nil, 24, 80, nil),
		Start([]string{"echo"}, 24, 80, block),
		(&Budget{}).Check(false, 24, 80, block),
		(&Budget{}).Check(false, 0, 0, nil),
		(&Budget{}).Check(true, 0, 0, block),
	} {
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}
