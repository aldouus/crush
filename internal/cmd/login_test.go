package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/client"
)

func TestChatGPTSignInConfigError(t *testing.T) {
	t.Parallel()
	c, err := client.NewClient(t.TempDir(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	token, err := chatGPTSignIn(ctx, c, "test")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, token)
}

func TestLoginCmd_Aliases(t *testing.T) {
	t.Parallel()

	require.Equal(t, "auth", loginCmd.Aliases[0])
}

func TestLoginCmd_ForceFlag(t *testing.T) {
	t.Parallel()

	flag := loginCmd.Flags().Lookup("force")
	require.NotNil(t, flag)
	require.Equal(t, "f", flag.Shorthand)
}
