package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/taigrr/crush/internal/backend"
	"github.com/taigrr/crush/internal/cluster"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/proto"
	"github.com/taigrr/crush/internal/transfer"
)

// Mesh subjects. Every node subscribes to all of them; per-node subjects
// end in the node ID.
const (
	subjAttention   = "crush.attention"
	subjSwarmLookup = "crush.swarm.lookup"
	subjSwarmSend   = "crush.swarm.send."     // + node ID
	subjSwarmCreate = "crush.swarm.create."   // + node ID
	subjHistory     = "crush.history.search." // + node ID
	// Session status and cancel requests, answered by the owning node.
	subjSessionStatus = "crush.session.status." // + node ID
	subjSessionCancel = "crush.session.cancel." // + node ID
)

const (
	// swarmLookupWindow bounds how long a lookup waits for other nodes.
	// Answering nodes peek their detached workspaces on disk, which can
	// take a moment on a busy machine over a slow link.
	swarmLookupWindow = 5 * time.Second
	// swarmLookupBudget bounds how long an answering node searches, kept
	// well under swarmLookupWindow so its reply arrives before the asker
	// gives up. A partial answer beats a late one.
	swarmLookupBudget = 3 * time.Second
	// meshRequestAttempts and meshRequestBackoff retry a request that
	// found no responder: a node's server can briefly lack its
	// subscriptions while it restarts.
	meshRequestAttempts = 3
	meshRequestBackoff  = time.Second
	// overviewTimeout bounds a background overview refresh. Requests
	// never wait on it (except the first load, see firstLoadWait), so it
	// can be generous enough for a large list over a slow link.
	overviewTimeout = 15 * time.Second
	// syncPositionTimeout bounds the change log position read that
	// precedes each overview fetch, so a slow answer cannot use up the
	// fetch's budget.
	syncPositionTimeout = 3 * time.Second
)

// meshBridge implements [backend.ClusterBridge] over the NATS mesh (for
// events and swarm) and the member API proxy (for overviews).
type meshBridge struct {
	mesh    *cluster.Mesh
	node    *cluster.Node
	backend *backend.Backend
	subs    []*nats.Subscription
	tel     *telemetry
	view    remoteView
	repl    *replicator
	creds   *credsSync

	historyOnce sync.Once
	historySem  chan struct{}
}

// historySlots is the semaphore bounding concurrent remote history
// searches served by this node.
func (m *meshBridge) historySlots() chan struct{} {
	m.historyOnce.Do(func() { m.historySem = make(chan struct{}, maxConcurrentHistorySearches) })
	return m.historySem
}

var _ backend.ClusterBridge = (*meshBridge)(nil)

func (m *meshBridge) NodeID() string   { return m.node.Identity().ID }
func (m *meshBridge) NodeName() string { return m.node.Identity().Name }

func (m *meshBridge) PublishAttention(ev proto.AttentionEvent) {
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if err := m.mesh.Conn().Publish(subjAttention, data); err != nil {
		slog.Debug("Failed to publish attention to mesh", "error", err)
	}
}

type swarmLookupRequest struct {
	From    string `json:"from"`
	Address string `json:"address"`
}

type swarmLookupReply struct {
	NodeID string                     `json:"node_id"`
	Match  *backend.SwarmLookupResult `json:"match,omitempty"`
	Error  string                     `json:"error,omitempty"`
}

func (m *meshBridge) SwarmLookup(ctx context.Context, address string) ([]backend.SwarmLookupResult, error) {
	nc := m.mesh.Conn()
	if !nc.IsConnected() {
		return nil, fmt.Errorf("this node's cluster mesh connection is %s", strings.ToLower(nc.Status().String()))
	}
	inbox := nc.NewRespInbox()
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		return nil, fmt.Errorf("subscribe for swarm lookup replies: %w", err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	data, _ := json.Marshal(swarmLookupRequest{From: m.NodeID(), Address: address})
	if err := nc.PublishRequest(subjSwarmLookup, inbox, data); err != nil {
		return nil, fmt.Errorf("publish swarm lookup to the cluster mesh: %w", err)
	}
	members := m.node.Members()
	pending := make(map[string]string, len(members))
	for _, mem := range members {
		pending[mem.NodeID] = cmp.Or(mem.Name, mem.NodeID)
	}
	deadline := time.Now().Add(swarmLookupWindow)
	var matches []backend.SwarmLookupResult
	for replies := 0; replies < len(members); {
		wait := time.Until(deadline)
		if wait <= 0 {
			break
		}
		msg, err := sub.NextMsgWithContext(withTimeout(ctx, wait))
		if err != nil {
			break
		}
		replies++
		var rep swarmLookupReply
		if json.Unmarshal(msg.Data, &rep) != nil {
			continue
		}
		delete(pending, rep.NodeID)
		if rep.Match == nil {
			continue
		}
		if rep.Error == backend.ErrSwarmAddressAmbiguous.Error() {
			return nil, backend.ErrSwarmAddressAmbiguous
		}
		rep.Match.NodeID = rep.NodeID
		matches = append(matches, *rep.Match)
	}
	if len(pending) > 0 {
		return matches, m.silentNodes(members, pending)
	}
	return matches, nil
}

// silentNodes explains, per node, why pending nodes gave no answer.
func (m *meshBridge) silentNodes(members []cluster.Member, pending map[string]string) error {
	names := slices.Sorted(maps.Values(pending))
	routes, ok := m.mesh.RoutedPeers()
	if !ok {
		return &backend.SwarmNodesSilentError{Nodes: names, Window: swarmLookupWindow}
	}
	var failures []backend.SwarmNodeFailure
	for _, mem := range members {
		name, silent := pending[mem.NodeID]
		if !silent {
			continue
		}
		f := backend.SwarmNodeFailure{Node: name, Reason: backend.SwarmNodeNoReply}
		if !routes[mem.NodeID] {
			f.Reason = backend.SwarmNodeNoRoute
			f.LastSeen = mem.LastSeen
		}
		failures = append(failures, f)
	}
	slices.SortFunc(failures, func(a, b backend.SwarmNodeFailure) int { return cmp.Compare(a.Node, b.Node) })
	return &backend.SwarmNodesSilentError{Nodes: names, Window: swarmLookupWindow, Failures: failures}
}

// request sends a mesh request to nodeID, retrying briefly when no
// responder is subscribed (the node's server is busy or restarting).
func (m *meshBridge) request(ctx context.Context, subject, nodeID string, data []byte) (*nats.Msg, error) {
	return requestWithRetry(ctx, cmp.Or(m.MemberName(nodeID), nodeID), meshRequestBackoff, func(ctx context.Context) (*nats.Msg, error) {
		return m.mesh.Request(ctx, subject, data)
	})
}

func requestWithRetry(ctx context.Context, node string, backoff time.Duration, do func(context.Context) (*nats.Msg, error)) (*nats.Msg, error) {
	var err error
	for attempt := range meshRequestAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}
		var msg *nats.Msg
		msg, err = do(ctx)
		if !errors.Is(err, nats.ErrNoResponders) {
			return msg, err
		}
	}
	return nil, fmt.Errorf("node %s is online but its Crush server did not respond (busy or restarting); retry shortly: %w", node, err)
}

// withTimeout returns a context bounded by d. The cancel func is
// intentionally dropped: the context expires on its own within d.
func withTimeout(ctx context.Context, d time.Duration) context.Context {
	c, cancel := context.WithTimeout(ctx, d)
	time.AfterFunc(d, cancel)
	return c
}

type swarmSendRequest struct {
	Target backend.SwarmLookupResult `json:"target"`
	Part   proto.SwarmMessage        `json:"part"`
	Policy proto.PermissionPolicy    `json:"policy,omitempty"`
}

type swarmSendReply struct {
	Result backend.SwarmSendResult `json:"result"`
	Error  string                  `json:"error,omitempty"`
}

func (m *meshBridge) SwarmSend(ctx context.Context, target backend.SwarmLookupResult, part proto.SwarmMessage, policy proto.PermissionPolicy) (backend.SwarmSendResult, error) {
	data, err := json.Marshal(swarmSendRequest{Target: target, Part: part, Policy: policy})
	if err != nil {
		return backend.SwarmSendResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	msg, err := m.request(ctx, subjSwarmSend+target.NodeID, target.NodeID, data)
	if err != nil {
		return backend.SwarmSendResult{}, err
	}
	var rep swarmSendReply
	if err := json.Unmarshal(msg.Data, &rep); err != nil {
		return backend.SwarmSendResult{}, err
	}
	if rep.Error != "" {
		return backend.SwarmSendResult{}, errors.New(rep.Error)
	}
	return rep.Result, nil
}

type swarmCreateReply struct {
	Result backend.SwarmLookupResult `json:"result"`
	Error  string                    `json:"error,omitempty"`
}

var _ backend.SwarmCreateBridge = (*meshBridge)(nil)

// SwarmCreate asks nodeID to create a session in the workspace rooted at
// req.Path on that node.
func (m *meshBridge) SwarmCreate(ctx context.Context, nodeID string, req backend.SwarmCreateRequest) (backend.SwarmLookupResult, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return backend.SwarmLookupResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	msg, err := m.request(ctx, subjSwarmCreate+nodeID, nodeID, data)
	if err != nil {
		return backend.SwarmLookupResult{}, err
	}
	var rep swarmCreateReply
	if err := json.Unmarshal(msg.Data, &rep); err != nil {
		return backend.SwarmLookupResult{}, err
	}
	if rep.Error != "" {
		return backend.SwarmLookupResult{}, errors.New(rep.Error)
	}
	return rep.Result, nil
}

type historySearchReply struct {
	Result proto.NodeSearchHistoryResult `json:"result"`
	Error  string                        `json:"error,omitempty"`
	// TimedOut marks an Error caused by the answering node's own budget.
	TimedOut bool `json:"timed_out,omitempty"`
}

// Remote history searches scan every workspace database, so a node runs
// only a few at once and refuses the rest rather than queueing them.
// Each gets slightly less than the caller's budget so a slow search
// still answers (as timed out) before the caller stops listening.
const (
	maxConcurrentHistorySearches = 4
	remoteHistoryBudget          = backend.NodeHistoryDeadline - 500*time.Millisecond
)

var _ backend.HistorySearchBridge = (*meshBridge)(nil)

// SearchRemoteHistory runs a history search on nodeID. The caller bounds
// ctx; the answering node also stops at [backend.NodeHistoryDeadline].
func (m *meshBridge) SearchRemoteHistory(ctx context.Context, nodeID string, params proto.NodeSearchHistoryParams) (proto.NodeSearchHistoryResult, error) {
	data, err := json.Marshal(params)
	if err != nil {
		return proto.NodeSearchHistoryResult{}, err
	}
	msg, err := m.mesh.Request(ctx, subjHistory+nodeID, data)
	switch {
	case errors.Is(err, nats.ErrTimeout):
		return proto.NodeSearchHistoryResult{}, fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
	case errors.Is(err, nats.ErrNoResponders):
		return proto.NodeSearchHistoryResult{}, errors.New("node does not support cluster history search (older version?)")
	case err != nil:
		return proto.NodeSearchHistoryResult{}, err
	}
	var rep historySearchReply
	if err := json.Unmarshal(msg.Data, &rep); err != nil {
		return proto.NodeSearchHistoryResult{}, err
	}
	if rep.TimedOut {
		return proto.NodeSearchHistoryResult{}, fmt.Errorf("%w: %s", context.DeadlineExceeded, rep.Error)
	}
	if rep.Error != "" {
		return proto.NodeSearchHistoryResult{}, errors.New(rep.Error)
	}
	return rep.Result, nil
}

type sessionControlReply struct {
	Result backend.SessionStatusInfo `json:"result"`
	Error  string                    `json:"error,omitempty"`
}

var _ backend.SessionControlBridge = (*meshBridge)(nil)

// SessionStatus asks nodeID for the status of a session it owns.
func (m *meshBridge) SessionStatus(ctx context.Context, nodeID string, req backend.SessionControlRequest) (backend.SessionStatusInfo, error) {
	return m.sessionControl(ctx, subjSessionStatus+nodeID, req)
}

// SessionCancel asks nodeID to cancel the current turn of a session it
// owns.
func (m *meshBridge) SessionCancel(ctx context.Context, nodeID string, req backend.SessionControlRequest) (backend.SessionStatusInfo, error) {
	return m.sessionControl(ctx, subjSessionCancel+nodeID, req)
}

func (m *meshBridge) sessionControl(ctx context.Context, subj string, req backend.SessionControlRequest) (backend.SessionStatusInfo, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return backend.SessionStatusInfo{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	msg, err := m.mesh.Request(ctx, subj, data)
	switch {
	case errors.Is(err, nats.ErrNoResponders):
		return backend.SessionStatusInfo{}, errors.New("node does not support session status/cancel (older version?)")
	case err != nil:
		return backend.SessionStatusInfo{}, err
	}
	var rep sessionControlReply
	if err := json.Unmarshal(msg.Data, &rep); err != nil {
		return backend.SessionStatusInfo{}, err
	}
	if rep.Error != "" {
		return backend.SessionStatusInfo{}, errors.New(rep.Error)
	}
	return rep.Result, nil
}

// serveSessionControl answers a session status/cancel request off the
// subscription goroutine: either may reattach a sleeping workspace.
func (m *meshBridge) serveSessionControl(msg *nats.Msg, cancelTurn bool) {
	go func() {
		var req backend.SessionControlRequest
		rep := sessionControlReply{}
		if err := json.Unmarshal(msg.Data, &req); err != nil {
			rep.Error = err.Error()
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			res, err := m.backend.HandleSessionControl(ctx, req, cancelTurn)
			cancel()
			rep.Result = res
			if err != nil {
				rep.Error = err.Error()
			}
		}
		data, _ := json.Marshal(rep)
		_ = msg.Respond(data)
	}()
}

func (m *meshBridge) RemoteOverviews(ctx context.Context) backend.RemoteOverviews {
	return m.view.get(ctx, m)
}

// remoteViewTTL is how long a node's overviews are served before a
// background refresh; attention events from a node refresh it at once.
const remoteViewTTL = 5 * time.Second

// staleGrace is how long a node's last good overviews keep being served
// after refreshes start failing. Slow links (large lists over a WAN)
// time out now and then; flipping the whole node to read-only replicas
// on every miss is worse than briefly showing slightly old data.
const staleGrace = 2 * time.Minute

// firstLoadWait bounds how long the very first overview request waits for
// nodes this server has never heard from. After that, requests never wait
// on the network.
const firstLoadWait = time.Second

type nodeView struct {
	// ovs is the last successful fetch, taken at at.
	ovs []proto.WorkspaceOverview
	at  time.Time
	ok  bool
	// failedSince is the first failure after the last success.
	failedSince time.Time
	// failedAt is the latest failure.
	failedAt time.Time
	tried    bool
	stale    bool
	loading  bool
	// err is the last fetch failure, cleared on success.
	err string
	// pos is the node's session change log position, taken before ovs
	// were read (nil if unknown).
	pos *backend.NodeSyncPos
}

// remoteView caches every other node's workspace overviews so listing
// sessions answers from memory. Stale entries refresh in the background
// and a change pings attached TUIs to re-read.
type remoteView struct {
	mu    sync.Mutex
	nodes map[string]*nodeView
	// now is overridable in tests.
	now func() time.Time
}

func (v *remoteView) clock() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

func (v *remoteView) get(ctx context.Context, m *meshBridge) backend.RemoteOverviews {
	members := m.node.Members()
	var firstLoad []chan struct{}
	v.mu.Lock()
	if v.nodes == nil {
		v.nodes = map[string]*nodeView{}
	}
	now := v.clock()
	for _, mem := range members {
		nv := v.nodes[mem.NodeID]
		if nv == nil {
			nv = &nodeView{}
			v.nodes[mem.NodeID] = nv
		}
		// One refresh per node at a time; a failed one is retried after
		// the TTL like a successful one.
		if nv.loading || (nv.tried && !nv.stale && now.Sub(nv.lastTry()) < remoteViewTTL) {
			continue
		}
		nv.loading = true
		done := make(chan struct{})
		if !nv.tried {
			firstLoad = append(firstLoad, done)
		}
		go v.refresh(m, mem, done)
	}
	v.mu.Unlock()

	if len(firstLoad) > 0 {
		timer := time.NewTimer(firstLoadWait)
		for _, done := range firstLoad {
			select {
			case <-done:
			case <-timer.C:
			case <-ctx.Done():
			}
		}
		timer.Stop()
	}

	return v.collect(members)
}

// lastTry is when the node was last fetched, successfully or not.
func (nv *nodeView) lastTry() time.Time {
	if nv.err != "" && nv.failedAt.After(nv.at) {
		return nv.failedAt
	}
	return nv.at
}

// collect assembles members' cached overviews. A node whose refresh
// failed keeps its last good overviews, marked stale, for staleGrace;
// after that (or if it never answered) it gets an unavailable marker.
func (v *remoteView) collect(members []cluster.Member) backend.RemoteOverviews {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.clock()
	out := backend.RemoteOverviews{Reachable: map[string]bool{}, Down: map[string]backend.NodeDown{}, SyncPositions: map[string]backend.NodeSyncPos{}}
	for _, mem := range members {
		nv := v.nodes[mem.NodeID]
		switch {
		case nv == nil:
		case nv.ok && (nv.err == "" || now.Sub(nv.at) < staleGrace):
			out.Reachable[mem.NodeID] = true
			if nv.pos != nil {
				out.SyncPositions[mem.NodeID] = *nv.pos
			}
			for _, ov := range nv.ovs {
				if nv.err != "" {
					ov.Stale, ov.StaleSince, ov.LastError = true, nv.at.UnixMilli(), nv.err
				}
				out.Overviews = append(out.Overviews, ov)
			}
		case nv.tried || nv.loading:
			// A node that failed (or has not answered yet) is reported
			// rather than silently dropped, so clients can show it.
			reason := nv.err
			if reason == "" {
				reason = "node did not answer in time"
			}
			marker := proto.WorkspaceOverview{
				NodeID:      mem.NodeID,
				NodeName:    mem.Name,
				Unavailable: true,
				Error:       reason,
			}
			if !nv.at.IsZero() {
				marker.StaleSince = nv.at.UnixMilli()
			}
			out.Overviews = append(out.Overviews, marker)
			out.Down[mem.NodeID] = backend.NodeDown{Since: nv.failedSince, Error: reason}
		}
	}
	return out
}

func (v *remoteView) refresh(m *meshBridge, mem cluster.Member, done chan struct{}) {
	defer close(done)
	ctx, cancel := context.WithTimeout(context.Background(), overviewTimeout)
	defer cancel()
	var ovs []proto.WorkspaceOverview
	started := time.Now()
	// The position is read first so it never runs ahead of the data:
	// a delta from it may repeat a change, never miss one.
	posCtx, posCancel := context.WithTimeout(ctx, syncPositionTimeout)
	pos := fetchSyncPosition(posCtx, m.memberCaller(mem), mem.NodeID)
	posCancel()
	err := m.node.CallAPI(ctx, mem, http.MethodGet, "/v1/workspace-overviews?local=1", &ovs)
	for j := range ovs {
		ovs[j].NodeID, ovs[j].NodeName = mem.NodeID, mem.Name
	}
	changed := v.apply(mem.NodeID, ovs, err)
	if err == nil {
		v.setPosition(mem.NodeID, pos)
	}
	if changed {
		m.backend.PublishOverviewsChanged()
	}
	if err != nil {
		slog.Debug("Failed to fetch remote overviews", "node", mem.Name, "elapsed", time.Since(started), "error", err)
	}
}

// apply records a fetch result and reports whether what collect serves
// changed.
func (v *remoteView) apply(nodeID string, ovs []proto.WorkspaceOverview, err error) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.clock()
	nv := v.nodes[nodeID]
	if nv == nil {
		nv = &nodeView{}
		v.nodes[nodeID] = nv
	}
	wasFailing := nv.err != ""
	nv.loading, nv.tried, nv.stale = false, true, false
	if err != nil {
		if !wasFailing {
			nv.failedSince = now
		}
		nv.err, nv.failedAt = err.Error(), now
		if nv.ok && now.Sub(nv.at) >= staleGrace {
			// Past the grace: drop the data so replicas take over.
			nv.ok, nv.ovs = false, nil
			return true
		}
		// Otherwise the data is now flagged stale.
		return !wasFailing
	}
	changed := !nv.ok || wasFailing || !reflect.DeepEqual(nv.ovs, ovs)
	nv.ovs, nv.ok, nv.at = ovs, true, now
	nv.err, nv.failedSince = "", time.Time{}
	return changed
}

// setPosition records the change log position nodeID's overviews were
// read at. It runs after apply, so collect may briefly pair new data with
// an older position (harmless) but never the reverse.
func (v *remoteView) setPosition(nodeID string, pos *backend.NodeSyncPos) {
	v.mu.Lock()
	defer v.mu.Unlock()
	// A failed position read keeps the last one: dropping it would turn
	// the member's next delta into a full reset.
	if nv := v.nodes[nodeID]; nv != nil && pos != nil {
		nv.pos = pos
	}
}

// recentlyDown reports whether nodeID's last fetch failed within the
// refresh TTL, so callers can skip it instead of waiting on a timeout.
func (v *remoteView) recentlyDown(nodeID string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	nv := v.nodes[nodeID]
	return nv != nil && nv.err != "" && v.clock().Sub(nv.failedAt) < remoteViewTTL
}

// markStale makes the next read refresh nodeID's overviews.
func (v *remoteView) markStale(nodeID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if nv := v.nodes[nodeID]; nv != nil {
		nv.stale = true
	}
}

// subscribe installs the handlers that answer other nodes.
func (m *meshBridge) subscribe() error {
	self := m.NodeID()
	handlers := map[string]func(*nats.Msg){
		subjAttention: func(msg *nats.Msg) {
			var ev proto.AttentionEvent
			if json.Unmarshal(msg.Data, &ev) == nil && ev.NodeID != self {
				// Busy/idle and prompts change that node's session list.
				m.view.markStale(ev.NodeID)
				m.backend.IngestRemoteAttention(ev)
			}
		},
		subjSwarmLookup: func(msg *nats.Msg) {
			var req swarmLookupRequest
			if json.Unmarshal(msg.Data, &req) != nil || req.From == self {
				return
			}
			go func() {
				rep := swarmLookupReply{NodeID: self}
				ctx, cancel := context.WithTimeout(context.Background(), swarmLookupBudget)
				res, err := m.backend.LookupLocalSwarmAddress(ctx, req.Address)
				cancel()
				switch {
				case err == nil:
					rep.Match = &res
				case errors.Is(err, backend.ErrSwarmAddressAmbiguous):
					rep.Error = err.Error()
					rep.Match = &backend.SwarmLookupResult{}
				}
				data, _ := json.Marshal(rep)
				_ = msg.Respond(data)
			}()
		},
		subjSwarmSend + self: func(msg *nats.Msg) {
			var req swarmSendRequest
			rep := swarmSendReply{}
			if err := json.Unmarshal(msg.Data, &req); err != nil {
				rep.Error = err.Error()
			} else {
				res, err := m.backend.DeliverRemoteSwarm(context.Background(), req.Target, req.Part, req.Policy)
				rep.Result = res
				if err != nil {
					rep.Error = err.Error()
				}
			}
			data, _ := json.Marshal(rep)
			_ = msg.Respond(data)
		},
		subjHistory + self: func(msg *nats.Msg) {
			select {
			case m.historySlots() <- struct{}{}:
			default:
				data, _ := json.Marshal(historySearchReply{Error: "node busy with other history searches"})
				_ = msg.Respond(data)
				return
			}
			go func() {
				defer func() { <-m.historySlots() }()
				var req proto.NodeSearchHistoryParams
				rep := historySearchReply{}
				if err := json.Unmarshal(msg.Data, &req); err != nil {
					rep.Error = err.Error()
				} else {
					ctx, cancel := context.WithTimeout(context.Background(), remoteHistoryBudget)
					res, err := m.backend.SearchNodeHistory(ctx, req)
					cancel()
					rep.Result = res
					if err != nil {
						rep.Error = err.Error()
						rep.TimedOut = errors.Is(err, context.DeadlineExceeded)
					}
				}
				data, _ := json.Marshal(rep)
				_ = msg.Respond(data)
			}()
		},
		subjSessionStatus + self: func(msg *nats.Msg) { m.serveSessionControl(msg, false) },
		subjSessionCancel + self: func(msg *nats.Msg) { m.serveSessionControl(msg, true) },
		subjSwarmCreate + self: func(msg *nats.Msg) {
			// Creating a workspace can be slow; answer off the
			// subscription's goroutine so concurrent spawns don't queue.
			go func() {
				var req backend.SwarmCreateRequest
				rep := swarmCreateReply{}
				if err := json.Unmarshal(msg.Data, &req); err != nil {
					rep.Error = err.Error()
				} else {
					ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
					res, err := m.backend.HandleRemoteSwarmCreate(ctx, req)
					cancel()
					rep.Result = res
					if err != nil {
						rep.Error = err.Error()
					}
				}
				data, _ := json.Marshal(rep)
				_ = msg.Respond(data)
			}()
		},
	}
	for subj, fn := range handlers {
		sub, err := m.mesh.Subscribe(subj, fn)
		if err != nil {
			return err
		}
		m.subs = append(m.subs, sub)
	}
	return m.mesh.Conn().Flush()
}

func (m *meshBridge) close() {
	if m.creds != nil {
		m.creds.stop()
	}
	if m.repl != nil {
		m.repl.stop()
	}
	if m.tel != nil {
		m.tel.stop()
	}
	for _, s := range m.subs {
		_ = s.Unsubscribe()
	}
}

// startMesh brings the NATS mesh up and attaches the cluster bridge to
// the backend. It is a no-op when already running or not in a cluster.
func (s *Server) startMesh() error {
	s.meshMu.Lock()
	defer s.meshMu.Unlock()
	if s.mesh != nil || s.cluster == nil || !s.cluster.Store().InCluster() {
		return nil
	}
	mesh, err := s.cluster.StartMesh(s.meshAddr)
	if err != nil {
		return err
	}
	if s.deviceMaxConns != nil {
		mesh.SetDeviceMaxConns(*s.deviceMaxConns)
	}
	br := &meshBridge{mesh: mesh, node: s.cluster, backend: s.backend}
	if err := br.subscribe(); err != nil {
		mesh.Close()
		return err
	}
	br.tel = newTelemetry(br)
	if err := br.tel.start(); err != nil {
		br.close()
		mesh.Close()
		return err
	}
	br.creds = newCredsSync(br, cmp.Or(s.credsPath, config.GlobalConfigData()))
	if err := br.creds.start(); err != nil {
		br.close()
		mesh.Close()
		return err
	}
	br.repl = newReplicator(br)
	if err := br.repl.start(); err != nil {
		br.close()
		mesh.Close()
		return err
	}
	s.mesh, s.bridge = mesh, br
	s.backend.SetClusterBridge(br)
	if s.pairing != nil {
		if err := s.pairing.startMesh(mesh); err != nil {
			slog.Error("Mobile pairing failed to start", "error", err)
		}
	}
	return nil
}

// stopMesh detaches the bridge and shuts the mesh down.
func (s *Server) stopMesh() {
	s.meshMu.Lock()
	defer s.meshMu.Unlock()
	// Pairing never takes meshMu, so it can stop under it; doing so keeps
	// a concurrent startMesh from attaching it to a mesh being torn down.
	if s.pairing != nil {
		s.pairing.stopMesh()
	}
	if s.mesh == nil {
		return
	}
	s.backend.SetClusterBridge(nil)
	s.bridge.close()
	s.mesh.Close()
	s.mesh, s.bridge = nil, nil
}

var _ backend.TransferBridge = (*meshBridge)(nil)

func (m *meshBridge) TransferPreflight(ctx context.Context, nodeID string, req proto.TransferPreflightRequest) (proto.TransferPreflightResponse, error) {
	mem, err := m.node.MemberByID(nodeID)
	if err != nil {
		return proto.TransferPreflightResponse{}, err
	}
	var out proto.TransferPreflightResponse
	err = m.node.CallAPIJSON(ctx, mem, http.MethodPost, "/v1/transfer/preflight", req, &out)
	if out.NodeName == "" {
		out.NodeName = mem.Name
	}
	return out, err
}

func (m *meshBridge) TransferSend(ctx context.Context, nodeID string, plan transfer.Plan, resume bool, body io.Reader) (proto.TransferImportResponse, error) {
	mem, err := m.node.MemberByID(nodeID)
	if err != nil {
		return proto.TransferImportResponse{}, err
	}
	q := url.Values{"plan": {string(plan)}}
	if resume {
		q.Set("resume", "1")
	}
	var out proto.TransferImportResponse
	err = m.node.StreamAPI(ctx, mem, "/v1/transfer/import?"+q.Encode(), "application/x-crush-bundle", body, &out)
	return out, err
}

// MemberName returns a member's display name.
func (m *meshBridge) MemberName(id string) string {
	if mem, err := m.node.MemberByID(id); err == nil {
		return mem.Name
	}
	return ""
}

var _ backend.DashboardBridge = (*meshBridge)(nil)

// Dashboard returns live node health for the scheduler.
func (m *meshBridge) Dashboard(ctx context.Context) []cluster.NodeDashboard {
	if m.tel == nil {
		return nil
	}
	return m.tel.dashboard(ctx)
}
