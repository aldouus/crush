package server

import (
	"context"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestRequestWithRetry(t *testing.T) {
	t.Parallel()
	calls := 0
	_, err := requestWithRetry(t.Context(), "mini1", 0, func(context.Context) (*nats.Msg, error) {
		calls++
		return nil, nats.ErrNoResponders
	})
	require.ErrorIs(t, err, nats.ErrNoResponders)
	require.ErrorContains(t, err, "node mini1 is online but its Crush server did not respond")
	require.Equal(t, meshRequestAttempts, calls)

	calls = 0
	msg, err := requestWithRetry(t.Context(), "mini1", 0, func(context.Context) (*nats.Msg, error) {
		calls++
		if calls < 2 {
			return nil, nats.ErrNoResponders
		}
		return &nats.Msg{Data: []byte("ok")}, nil
	})
	require.NoError(t, err)
	require.Equal(t, "ok", string(msg.Data))
	require.Equal(t, 2, calls)
}
