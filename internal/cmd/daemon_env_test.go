package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDaemonEnvSnapshot(t *testing.T) {
	env := snapshotEnv([]string{"AWS_PROFILE=dev", "PWD=/x", "TMUX=/tmp/t", "TERM_PROGRAM=ghostty", "PATH=/bin", "EMPTY=", "BAD", "OSC7577_TOKEN=secret"})
	require.Equal(t, map[string]string{"AWS_PROFILE": "dev", "PATH": "/bin", "EMPTY": ""}, env)

	path := filepath.Join(t.TempDir(), "env.json")
	t.Setenv("CRUSH_TEST_SNAPSHOT", "kept")
	require.NoError(t, writeDaemonEnv(path))
	t.Setenv("CRUSH_TEST_SNAPSHOT", "changed")
	require.NoError(t, loadDaemonEnv(path))
	require.Equal(t, "kept", os.Getenv("CRUSH_TEST_SNAPSHOT"))
}

func TestLoadDaemonEnvSkipsMissingHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CRUSH_TEST_LOADED", "")
	path := filepath.Join(t.TempDir(), "daemon-env.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"HOME":"/Users/nobody-does-not-exist","CRUSH_TEST_LOADED":"yes"}`), 0o600))
	require.NoError(t, loadDaemonEnv(path))
	require.Equal(t, home, os.Getenv("HOME"))
	require.Equal(t, "yes", os.Getenv("CRUSH_TEST_LOADED"))
}
