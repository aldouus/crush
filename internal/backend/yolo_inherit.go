package backend

import (
	"context"

	"github.com/taigrr/crush/internal/permission"
)

// SpawnYolo reports whether a session created on behalf of a turn in
// senderWorkspaceID should turn yolo on in the workspace it spawns
// into. It is true only when the sender's workspace skips permission
// requests and the turn does not run under a deny policy (a headless
// deny run must never widen approval elsewhere).
func (b *Backend) SpawnYolo(ctx context.Context, senderWorkspaceID string) bool {
	if senderWorkspaceID == "" || permission.PolicyFromContext(ctx) == permission.SessionPolicyDeny {
		return false
	}
	ws, ok := b.workspaces.Get(senderWorkspaceID)
	if !ok || ws.App == nil || ws.Permissions == nil {
		return false
	}
	return ws.Permissions.SkipRequests()
}

// InheritYolo turns yolo on in targetWorkspaceID when [Backend.SpawnYolo]
// holds for the sender. It never turns yolo off.
func (b *Backend) InheritYolo(ctx context.Context, senderWorkspaceID, targetWorkspaceID string) error {
	if targetWorkspaceID == "" || targetWorkspaceID == senderWorkspaceID {
		return nil
	}
	if !b.SpawnYolo(ctx, senderWorkspaceID) {
		return nil
	}
	return b.SetPermissionsSkip(targetWorkspaceID, true)
}
