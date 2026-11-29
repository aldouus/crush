package backend

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/app"
	"github.com/taigrr/crush/internal/cluster"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/proto"
)

func newYoloTestBackend(t *testing.T) *Backend {
	t.Helper()
	hostHome := t.TempDir()
	t.Setenv("HOME", hostHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(hostHome, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(hostHome, ".local", "share"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(hostHome, ".cache"))
	srvCfg, err := config.Init(t.TempDir(), "", false)
	require.NoError(t, err)
	b := New(t.Context(), srvCfg, nil)
	t.Cleanup(b.Shutdown)
	b.SetCreateGrace(10 * time.Second)
	return b
}

func newYoloProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	const cfg = `{"options":{"swarm":{"enabled":true}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "crush.json"), []byte(cfg), 0o644))
	return dir
}

func newYoloWorkspace(t *testing.T, b *Backend, yolo bool) string {
	t.Helper()
	ws, _, err := b.CreateWorkspace(proto.Workspace{
		ClientID: uuid.New().String(),
		Path:     newYoloProject(t),
	})
	require.NoError(t, err)
	require.NoError(t, b.SetPermissionsSkip(ws.ID, yolo))
	return ws.ID
}

func requireYolo(t *testing.T, b *Backend, wsID string, want bool) {
	t.Helper()
	got, err := b.GetPermissionsSkip(wsID)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestInheritYolo_SpawnAtPath(t *testing.T) {
	cases := []struct {
		name   string
		sender bool
		ctx    func(context.Context) context.Context
		want   bool
	}{
		{name: "on turns target on", sender: true, want: true},
		{name: "off leaves target off", sender: false, want: false},
		{
			name:   "deny policy never propagates",
			sender: true,
			ctx: func(ctx context.Context) context.Context {
				return permission.WithPolicy(ctx, permission.SessionPolicyDeny)
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newYoloTestBackend(t)
			sender := newYoloWorkspace(t, b, tc.sender)
			ctx := t.Context()
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			shim := &swarmShim{b: b}
			target, _, err := shim.CreateSessionInWorkspaceAtPath(ctx, sender, newYoloProject(t), "hi", "")
			require.NoError(t, err)
			require.NotEqual(t, sender, target)
			requireYolo(t, b, target, tc.want)
			requireYolo(t, b, sender, tc.sender)
		})
	}
}

func TestInheritYolo_SpawnByWorkspaceID(t *testing.T) {
	b := newYoloTestBackend(t)
	shim := &swarmShim{b: b}

	on := newYoloWorkspace(t, b, true)
	off := newYoloWorkspace(t, b, false)

	// An already-on target stays on when the creator is off.
	alreadyOn := newYoloWorkspace(t, b, true)
	_, err := shim.CreateSessionInWorkspace(t.Context(), off, alreadyOn, "hi", "")
	require.NoError(t, err)
	requireYolo(t, b, alreadyOn, true)

	// Off creator leaves an off target off.
	target := newYoloWorkspace(t, b, false)
	_, err = shim.CreateSessionInWorkspace(t.Context(), off, target, "hi", "")
	require.NoError(t, err)
	requireYolo(t, b, target, false)

	// On creator turns it on.
	_, err = shim.CreateSessionInWorkspace(t.Context(), on, target, "hi", "")
	require.NoError(t, err)
	requireYolo(t, b, target, true)

	// Same workspace: nothing changes.
	_, err = shim.CreateSessionInWorkspace(t.Context(), off, off, "hi", "")
	require.NoError(t, err)
	requireYolo(t, b, off, false)
}

func TestInheritYolo_RemoteCreateRequest(t *testing.T) {
	b, _ := newTestBackend(t)
	sender, _ := insertTestWorkspace(t, b, "/sender")
	sender.App = app.NewForTest(t.Context())

	fb := &fakeCreateBridge{nodes: []cluster.NodeDashboard{
		{Member: cluster.Member{NodeID: "self-0000", Name: "laptop"}, Self: true, Online: true},
		{Member: cluster.Member{NodeID: "remote-1", Name: "mini1"}, Online: true},
	}}
	b.SetClusterBridge(fb)

	_, err := b.CreateSwarmSessionOnNode(t.Context(), sender.ID, "mini1", "/p", "t", "")
	require.NoError(t, err)
	require.False(t, fb.req.Yolo)

	sender.Permissions.SetSkipRequests(true)
	_, err = b.CreateSwarmSessionOnNode(t.Context(), sender.ID, "mini1", "/p", "t", "")
	require.NoError(t, err)
	require.True(t, fb.req.Yolo)

	denyCtx := permission.WithPolicy(t.Context(), permission.SessionPolicyDeny)
	_, err = b.CreateSwarmSessionOnNode(denyCtx, sender.ID, "mini1", "/p", "t", "")
	require.NoError(t, err)
	require.False(t, fb.req.Yolo)
}

func TestInheritYolo_HandleRemoteSwarmCreate(t *testing.T) {
	b := newYoloTestBackend(t)

	res, err := b.HandleRemoteSwarmCreate(t.Context(), SwarmCreateRequest{Path: newYoloProject(t), Title: "t"})
	require.NoError(t, err)
	requireYolo(t, b, res.WorkspaceID, false)

	res, err = b.HandleRemoteSwarmCreate(t.Context(), SwarmCreateRequest{Path: newYoloProject(t), Title: "t", Yolo: true})
	require.NoError(t, err)
	requireYolo(t, b, res.WorkspaceID, true)
}
