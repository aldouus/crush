package backend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/taigrr/crush/internal/cluster"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/pubsub"
)

// ClusterBridge connects the backend to the other nodes of a cluster.
// The backend stays transport-agnostic; the server wires an
// implementation backed by the NATS mesh.
type ClusterBridge interface {
	// NodeID and NodeName identify this node.
	NodeID() string
	NodeName() string
	// PublishAttention broadcasts a locally originated attention event
	// to every other node.
	PublishAttention(ev proto.AttentionEvent)
	// SwarmLookup asks every other node to resolve address.
	SwarmLookup(ctx context.Context, address string) ([]SwarmLookupResult, error)
	// SwarmSend delivers part to target on target.NodeID. part already
	// carries the trusted sender identity stamped by this node.
	SwarmSend(ctx context.Context, target SwarmLookupResult, part proto.SwarmMessage, policy proto.PermissionPolicy) (SwarmSendResult, error)
	// RemoteOverviews returns every other node's workspace overviews,
	// tagged with the owning node, and which nodes they cover.
	RemoteOverviews(ctx context.Context) RemoteOverviews
}

// RemoteOverviews is the cluster's view of other nodes' sessions.
type RemoteOverviews struct {
	// Overviews are the nodes' workspaces (possibly stale, see
	// [proto.WorkspaceOverview.Stale]) plus node-level Unavailable
	// markers.
	Overviews []proto.WorkspaceOverview
	// Reachable holds the nodes whose overviews are being served, even
	// with no workspaces. Their replicas stay hidden.
	Reachable map[string]bool
	// Down describes members with no usable overview.
	Down map[string]NodeDown
	// SyncPositions are the members' session change log positions taken
	// before their Overviews were read (absent for members that predate
	// delta sync).
	SyncPositions map[string]NodeSyncPos
}

// NodeDown says why and since when a member's overviews are missing.
type NodeDown struct {
	// Since is when fetching started failing (zero if unknown).
	Since time.Time
	Error string
}

// SetClusterBridge attaches (or, with nil, detaches) the cluster bridge.
func (b *Backend) SetClusterBridge(cb ClusterBridge) {
	b.clusterMu.Lock()
	defer b.clusterMu.Unlock()
	b.cluster = cb
}

func (b *Backend) clusterBridge() ClusterBridge {
	b.clusterMu.RLock()
	defer b.clusterMu.RUnlock()
	return b.cluster
}

// forwardAttention mirrors a locally originated attention event to the
// rest of the cluster so every node's TUIs see alerts, sounds, and
// permission gates from every machine.
func (b *Backend) forwardAttention(ev proto.AttentionEvent) {
	if ev.NodeID != "" {
		return
	}
	cb := b.clusterBridge()
	if cb == nil {
		return
	}
	ev.NodeID, ev.NodeName = cb.NodeID(), cb.NodeName()
	cb.PublishAttention(ev)
}

// IngestRemoteAttention republishes an attention event received from
// another node on the local attention channel. Remote events always
// carry their NodeID so they are never forwarded again.
func (b *Backend) IngestRemoteAttention(ev proto.AttentionEvent) {
	if ev.NodeID == "" || b.attention == nil {
		return
	}
	if cb := b.clusterBridge(); cb != nil && ev.NodeID == cb.NodeID() {
		return
	}
	b.attention.Publish(pubsub.CreatedEvent, ev)
}

// ListClusterOverviews returns this node's overviews followed by every
// reachable remote node's, each remote overview tagged with its node.
func (b *Backend) ListClusterOverviews(ctx context.Context) ([]proto.WorkspaceOverview, error) {
	return b.ListClusterOverviewsLimit(ctx, 0)
}

// ListClusterOverviewsLimit is [Backend.ListClusterOverviews] bounded to
// limit sessions per workspace, as [Backend.ListWorkspaceOverviewsLimit].
func (b *Backend) ListClusterOverviewsLimit(ctx context.Context, limit int) ([]proto.WorkspaceOverview, error) {
	ovs, err := b.listClusterOverviews(ctx)
	if err != nil {
		return nil, err
	}
	return limitOverviews(ovs, limit), nil
}

func (b *Backend) listClusterOverviews(ctx context.Context) ([]proto.WorkspaceOverview, error) {
	all, err := b.listAllOverviews(ctx)
	if err != nil {
		return nil, err
	}
	local, replicas := b.splitByOwner(all)
	cb := b.clusterBridge()
	if cb == nil {
		return local, nil
	}
	return mergeReplicas(local, replicas, cb.RemoteOverviews(ctx), b.nodeName), nil
}

// mergeReplicas appends remote overviews to local ones and, for owners
// with no usable remote overview, shows their local replicas read-only.
func mergeReplicas(local []proto.WorkspaceOverview, replicas map[string][]proto.WorkspaceOverview, remote RemoteOverviews, nodeName func(string) string) []proto.WorkspaceOverview {
	owners := slices.Sorted(maps.Keys(replicas))
	for _, owner := range owners {
		if remote.Reachable[owner] {
			continue
		}
		name := nodeName(owner)
		reason := "owner unreachable"
		var since int64
		if down, ok := remote.Down[owner]; ok {
			if down.Error != "" {
				reason += ": " + down.Error
			}
			if !down.Since.IsZero() {
				since = down.Since.UnixMilli()
			}
		} else {
			reason = "owner not in cluster"
		}
		for _, ov := range replicas[owner] {
			for i := range ov.Sessions {
				ov.Sessions[i].OwnerName = name
				ov.Sessions[i].ReadOnly = true
				ov.Sessions[i].ReplicaReason = reason
				ov.Sessions[i].OwnerUnreachableSince = since
			}
			if i := slices.IndexFunc(local, func(l proto.WorkspaceOverview) bool { return l.Root == ov.Root }); i >= 0 {
				local[i].Sessions = append(local[i].Sessions, ov.Sessions...)
				continue
			}
			local = append(local, ov)
		}
	}
	return append(local, remote.Overviews...)
}

// SwarmNodeReason says why a node gave no swarm lookup answer.
type SwarmNodeReason int

const (
	// SwarmNodeNoReply means the node is routed but did not reply in
	// time: its server is slow, busy, restarting, or on an older build.
	SwarmNodeNoReply SwarmNodeReason = iota
	// SwarmNodeNoRoute means this node has no mesh route to it, so the
	// request never reached it: it is offline, unreachable over the
	// network, or failing the TLS handshake.
	SwarmNodeNoRoute
)

// SwarmNodeFailure is one node that did not answer a swarm lookup.
type SwarmNodeFailure struct {
	Node     string
	Reason   SwarmNodeReason
	LastSeen time.Time
}

// SwarmNodesSilentError reports cluster nodes that did not answer a
// swarm lookup within the lookup window. Failures, when set, says why
// per node; Nodes lists every silent node either way.
type SwarmNodesSilentError struct {
	Nodes    []string
	Window   time.Duration
	Failures []SwarmNodeFailure
}

func joinNodes(nodes []string) string {
	noun := "node"
	if len(nodes) > 1 {
		noun = "nodes"
	}
	return noun + " " + strings.Join(nodes, ", ")
}

func (e *SwarmNodesSilentError) Error() string {
	if len(e.Failures) == 0 {
		return fmt.Sprintf("%s did not answer within %s", joinNodes(e.Nodes), e.Window)
	}
	var unrouted, slow []string
	for _, f := range e.Failures {
		switch f.Reason {
		case SwarmNodeNoRoute:
			name := f.Node
			if !f.LastSeen.IsZero() {
				name += fmt.Sprintf(" (last seen %s ago)", time.Since(f.LastSeen).Round(time.Second))
			}
			unrouted = append(unrouted, name)
		default:
			slow = append(slow, f.Node)
		}
	}
	var parts []string
	if len(unrouted) > 0 {
		parts = append(parts, fmt.Sprintf("%s not connected to this node's mesh (offline, unreachable, or failing the TLS handshake)", joinNodes(unrouted)))
	}
	if len(slow) > 0 {
		parts = append(parts, fmt.Sprintf("%s connected but did not answer within %s (busy, restarting, or running an older build)", joinNodes(slow), e.Window))
	}
	return strings.Join(parts, "; ")
}

// remoteSwarmLookup consults other nodes. It returns every match the
// nodes reported; a non-nil error alongside means the result may be
// incomplete (e.g. a [*SwarmNodesSilentError]) or, for
// [ErrSwarmAddressAmbiguous], that a node saw several matches.
func (b *Backend) remoteSwarmLookup(ctx context.Context, address string) ([]SwarmLookupResult, error) {
	cb := b.clusterBridge()
	if cb == nil {
		return nil, nil
	}
	matches, err := cb.SwarmLookup(ctx, address)
	if err != nil && !errors.Is(err, ErrSwarmAddressAmbiguous) {
		slog.Warn("Cluster swarm lookup incomplete", "address", address, "error", err)
	}
	return matches, err
}

// LookupLocalSwarmAddress resolves address against this node only. It
// answers cluster lookups from other nodes.
func (b *Backend) LookupLocalSwarmAddress(ctx context.Context, address string) (SwarmLookupResult, error) {
	return b.lookupSwarmAddress(ctx, address, false, false)
}

// DeliverRemoteSwarm delivers a swarm message that another node already
// resolved and stamped with a trusted sender identity.
func (b *Backend) DeliverRemoteSwarm(ctx context.Context, target SwarmLookupResult, part proto.SwarmMessage, policy proto.PermissionPolicy) (SwarmSendResult, error) {
	if target.NodeID != "" {
		if cb := b.clusterBridge(); cb == nil || target.NodeID != cb.NodeID() {
			return SwarmSendResult{}, errors.New("swarm target belongs to another node")
		}
	}
	target.NodeID = ""
	if policy == proto.PermissionPolicyDeny {
		ctx = permission.WithPolicy(ctx, permission.SessionPolicyDeny)
	}
	return b.swarmSendLocal(ctx, "", target, part)
}

// ActiveJobs reports every session with an in-flight agent turn across
// attached workspaces, plus workspace and session totals, for the
// cluster dashboard.
func (b *Backend) ActiveJobs(ctx context.Context) (jobs []cluster.NodeJob, workspaces, sessions int) {
	jobs, _, workspaces, sessions = b.NodeJobs(ctx)
	return jobs, workspaces, sessions
}

// NodeJobs is [Backend.ActiveJobs] plus the sessions with an active
// scheduled wake-up that are not running. A running session is only
// reported in jobs, never in both lists.
func (b *Backend) NodeJobs(ctx context.Context) (jobs, scheduled []cluster.NodeJob, workspaces, sessions int) {
	active, err := b.schedules().Store().ActiveSessions()
	if err != nil {
		slog.Debug("Failed to read schedules for node jobs", "error", err)
	}
	done := make(map[string]bool)
	for _, ws := range b.workspaces.Seq2() {
		workspaces++
		for _, s := range b.attachedSessionOverviews(ctx, ws) {
			sessions++
			job := cluster.NodeJob{
				SessionID:     s.ID,
				Title:         s.Title,
				WorkspaceRoot: ws.resolvedPath,
				Animal:        s.Animal,
				Color:         s.Color,
			}
			switch {
			case s.IsBusy:
				jobs = append(jobs, job)
			case active[s.ID] && !done[s.ID]:
				scheduled = append(scheduled, job)
			default:
				continue
			}
			done[s.ID] = true
		}
	}
	if slices.ContainsFunc(slices.Collect(maps.Keys(active)), func(id string) bool { return !done[id] }) {
		scheduled = append(scheduled, b.detachedScheduledJobs(ctx, active, done)...)
	}
	return jobs, scheduled, workspaces, sessions
}

// detachedScheduledJobs describes scheduled sessions whose workspace is not
// attached, using the cached read-only peek of that workspace.
func (b *Backend) detachedScheduledJobs(ctx context.Context, active, done map[string]bool) []cluster.NodeJob {
	list, err := b.ListSchedules("")
	if err != nil {
		return nil
	}
	dataDirs := map[string]string{}
	if b.registry != nil {
		if entries, err := b.registry.List(); err == nil {
			for _, e := range entries {
				dataDirs[e.Root] = e.DataDir
			}
		}
	}
	var out []cluster.NodeJob
	for _, j := range list {
		if j.Paused || !active[j.SessionID] || done[j.SessionID] {
			continue
		}
		done[j.SessionID] = true
		job := cluster.NodeJob{SessionID: j.SessionID, Title: filepath.Base(j.WorkspaceRoot), WorkspaceRoot: j.WorkspaceRoot}
		if dd, ok := dataDirs[j.WorkspaceRoot]; ok {
			if ovs, _, err := b.peekCache.overviews(ctx, dd); err == nil {
				if i := slices.IndexFunc(ovs, func(s proto.SessionOverview) bool { return s.ID == j.SessionID }); i >= 0 {
					job.Title, job.Animal, job.Color = ovs[i].Title, ovs[i].Animal, ovs[i].Color
				}
			}
		}
		out = append(out, job)
	}
	return out
}

// ErrSessionNotOwned is returned when writing to a session another
// cluster node owns.
var ErrSessionNotOwned = errors.New("session is owned by another cluster node")

// selfNodeID returns this node's cluster ID ("" when not clustered).
func (b *Backend) selfNodeID() string {
	if cb := b.clusterBridge(); cb != nil {
		return cb.NodeID()
	}
	return ""
}

// ownedHere reports whether ownerNode (a session's owner_node) designates
// this node.
func (b *Backend) ownedHere(ownerNode string) bool {
	return ownerNode == "" || ownerNode == b.selfNodeID()
}

// checkOwned refuses writes to sessions owned elsewhere.
func (b *Backend) checkOwned(ctx context.Context, ws *Workspace, sessionID string) error {
	if ws.Sessions == nil {
		return nil
	}
	s, err := ws.Sessions.Get(ctx, sessionID)
	if err != nil || b.ownedHere(s.OwnerNode) {
		return nil
	}
	return fmt.Errorf("%w (%s); move it here to continue it on this machine", ErrSessionNotOwned, b.nodeName(s.OwnerNode))
}

// nodeName resolves a node ID to its display name via the bridge.
func (b *Backend) nodeName(id string) string {
	if nb, ok := b.clusterBridge().(interface{ MemberName(string) string }); ok {
		if n := nb.MemberName(id); n != "" {
			return n
		}
	}
	return id
}

// splitByOwner separates sessions owned here from replicas, keeping each
// workspace's grouping. Replicas are keyed by owning node.
func (b *Backend) splitByOwner(all []proto.WorkspaceOverview) (owned []proto.WorkspaceOverview, replicas map[string][]proto.WorkspaceOverview) {
	replicas = map[string][]proto.WorkspaceOverview{}
	for _, ov := range all {
		mine := ov
		mine.Sessions = nil
		byOwner := map[string][]proto.SessionOverview{}
		for _, s := range ov.Sessions {
			if b.ownedHere(s.OwnerNode) {
				s.OwnerNode = ""
				mine.Sessions = append(mine.Sessions, s)
				continue
			}
			byOwner[s.OwnerNode] = append(byOwner[s.OwnerNode], s)
		}
		owned = append(owned, mine)
		for owner, ss := range byOwner {
			rep := ov
			rep.Sessions = ss
			replicas[owner] = append(replicas[owner], rep)
		}
	}
	return owned, replicas
}

// ReloadAllConfigs re-reads config from disk for every attached
// workspace, e.g. after credentials synced from another node.
func (b *Backend) ReloadAllConfigs() {
	for _, ws := range b.workspaces.Seq2() {
		if err := b.ReloadConfig(ws.ID); err != nil {
			slog.Warn("Failed to reload workspace config", "workspace", ws.ID, "error", err)
		}
	}
}

// PublishOverviewsChanged tells local clients the cluster session list
// changed. It is local-only: every node maintains its own view.
func (b *Backend) PublishOverviewsChanged() {
	if b == nil || b.attention == nil {
		return
	}
	b.attention.Publish(pubsub.CreatedEvent, proto.AttentionEvent{Kind: proto.AttentionOverviews, NodeID: b.selfNodeID()})
}
