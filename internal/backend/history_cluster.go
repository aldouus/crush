package backend

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/taigrr/crush/internal/historysearch"
	"github.com/taigrr/crush/internal/proto"
)

// HistorySearchBridge is implemented by cluster bridges that can run a
// history search on another node.
type HistorySearchBridge interface {
	SearchRemoteHistory(ctx context.Context, nodeID string, params proto.NodeSearchHistoryParams) (proto.NodeSearchHistoryResult, error)
}

// NodeHistoryDeadline bounds each node's share of a cluster history
// search. A node that has not answered by then is reported as timed out;
// it never holds up the other nodes' results.
const NodeHistoryDeadline = 5 * time.Second

// Node scopes for [ClusterHistoryParams.Nodes].
const (
	HistoryNodesCurrent = "current"
	HistoryNodesCluster = "cluster"
)

// Node answer states reported in [NodeHistoryStatus.Status].
const (
	NodeHistoryOK       = "ok"
	NodeHistoryTimedOut = "timeout"
	NodeHistoryError    = "error"
	NodeHistoryOffline  = "offline"
)

// ClusterHistoryParams configures [Backend.SearchClusterHistory].
type ClusterHistoryParams struct {
	Query           string
	Scope           string
	Semantic        *bool
	IncludeArchived bool
	// AllWorkspaces searches every workspace on each node. When false
	// only workspaces rooted at the requesting workspace's root are
	// searched (the same project checked out at the same path).
	AllWorkspaces bool
	// Nodes is "current", "cluster", or a node name, id, or id prefix.
	Nodes  string
	Limit  int
	Offset int
}

// ClusterHistoryHit is one per-session hit tagged with its node.
type ClusterHistoryHit struct {
	proto.SessionHit
	NodeID   string
	NodeName string
}

// NodeHistoryStatus says how one node answered.
type NodeHistoryStatus struct {
	NodeID string
	Name   string
	Status string
	Error  string
	Total  int
}

// ClusterHistoryResult is a merged page of cluster history hits.
type ClusterHistoryResult struct {
	Hits         []ClusterHistoryHit
	Total        int
	Offset       int
	SemanticUsed bool
	Nodes        []NodeHistoryStatus
}

type historyTarget struct {
	id, name string
	self     bool
	online   bool
}

// nodeHistoryAnswer is one node's reply (or failure) to a cluster
// history search.
type nodeHistoryAnswer struct {
	status NodeHistoryStatus
	res    proto.NodeSearchHistoryResult
}

// SearchClusterHistory runs a history search on the selected nodes in
// parallel, each bounded by [NodeHistoryDeadline], and merges the
// per-session hits by score. Every node is asked for its top
// limit+offset sessions, so the merged page at offset is exact as long
// as offset+limit stays within [historysearch.MaxSessionLimit] and no
// session is replicated on several nodes. Replicas are deduplicated
// within the fetched windows only, so with replicas Total is an upper
// bound and a deep page can come back short.
func (b *Backend) SearchClusterHistory(ctx context.Context, requestingWorkspaceID string, params ClusterHistoryParams) (ClusterHistoryResult, error) {
	limit := max(params.Limit, 1)
	offset := max(params.Offset, 0)
	req := proto.NodeSearchHistoryParams{
		Query:           params.Query,
		Scope:           params.Scope,
		Semantic:        params.Semantic,
		ExcludeArchived: !params.IncludeArchived,
		Limit:           min(limit+offset, historysearch.MaxSessionLimit),
	}
	if !params.AllWorkspaces {
		ws, err := b.GetWorkspace(requestingWorkspaceID)
		if err != nil {
			return ClusterHistoryResult{}, err
		}
		req.Root = ws.resolvedPath
	}

	targets, err := b.historyTargets(ctx, params.Nodes)
	if err != nil {
		return ClusterHistoryResult{}, err
	}

	answers := make([]nodeHistoryAnswer, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Go(func() {
			answers[i] = b.searchHistoryTarget(ctx, t, req, NodeHistoryDeadline)
		})
	}
	wg.Wait()

	if ctx.Err() != nil {
		return ClusterHistoryResult{}, ctx.Err()
	}
	res := mergeClusterHistory(answers, offset, limit)
	if len(targets) > 0 && !slices.ContainsFunc(res.Nodes, func(s NodeHistoryStatus) bool { return s.Status == NodeHistoryOK }) {
		return res, fmt.Errorf("no node answered: %s", describeNodeFailures(res.Nodes))
	}
	return res, nil
}

func describeNodeFailures(nodes []NodeHistoryStatus) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		s := n.Name + " " + n.Status
		if n.Error != "" {
			s += " (" + n.Error + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

// historyTargets resolves a node scope to the nodes to search. Without a
// cluster only this node exists, and "current"/"cluster" both mean it.
func (b *Backend) historyTargets(ctx context.Context, nodes string) ([]historyTarget, error) {
	self := historyTarget{id: b.selfNodeID(), self: true, online: true}
	self.name = b.nodeName(self.id)
	if self.name == "" {
		self.name = "this node"
	}
	scope := strings.TrimSpace(nodes)
	if scope == "" || strings.EqualFold(scope, HistoryNodesCurrent) {
		return []historyTarget{self}, nil
	}
	if !b.ClusterActive() {
		if strings.EqualFold(scope, HistoryNodesCluster) {
			return []historyTarget{self}, nil
		}
		return nil, ErrNoCluster
	}
	if strings.EqualFold(scope, HistoryNodesCluster) {
		dash, err := b.ClusterNodes(ctx)
		if err != nil {
			return nil, err
		}
		targets := make([]historyTarget, 0, len(dash))
		for _, n := range dash {
			targets = append(targets, historyTarget{id: n.Member.NodeID, name: n.Member.Name, self: n.Self, online: n.Self || n.Online})
		}
		return targets, nil
	}
	n, err := b.ResolveClusterNode(ctx, scope)
	if err != nil {
		return nil, err
	}
	return []historyTarget{{id: n.Member.NodeID, name: n.Member.Name, self: n.Self, online: n.Self || n.Online}}, nil
}

// searchHistoryTarget runs req on one node within deadline.
func (b *Backend) searchHistoryTarget(ctx context.Context, t historyTarget, req proto.NodeSearchHistoryParams, deadline time.Duration) nodeHistoryAnswer {
	ans := nodeHistoryAnswer{status: NodeHistoryStatus{NodeID: t.id, Name: t.name}}
	if !t.online {
		ans.status.Status = NodeHistoryOffline
		return ans
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	type result struct {
		res proto.NodeSearchHistoryResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		if t.self {
			r.res, r.err = b.SearchNodeHistory(ctx, req)
		} else if hb, ok := b.clusterBridge().(HistorySearchBridge); ok {
			r.res, r.err = hb.SearchRemoteHistory(ctx, t.id, req)
		} else {
			r.err = ErrNoCluster
		}
		done <- r
	}()

	select {
	case r := <-done:
		switch {
		case r.err == nil:
			ans.status.Status = NodeHistoryOK
			ans.status.Total = r.res.Total
			ans.res = r.res
		case errors.Is(r.err, context.DeadlineExceeded):
			ans.status.Status = NodeHistoryTimedOut
		default:
			ans.status.Status = NodeHistoryError
			ans.status.Error = r.err.Error()
		}
	case <-ctx.Done():
		ans.status.Status = NodeHistoryTimedOut
	}
	return ans
}

// mergeClusterHistory merges every answering node's per-session hits by
// score (ties broken by node, root, session for a stable order), drops
// duplicate sessions (a replicated session can surface on its owner and
// on a replica holder; the best hit wins), and slices the page at
// offset. Total sums the nodes' totals less the dropped duplicates.
func mergeClusterHistory(answers []nodeHistoryAnswer, offset, limit int) ClusterHistoryResult {
	out := ClusterHistoryResult{Offset: offset, Nodes: make([]NodeHistoryStatus, 0, len(answers))}
	var hits []ClusterHistoryHit
	for _, a := range answers {
		out.Nodes = append(out.Nodes, a.status)
		if a.status.Status != NodeHistoryOK {
			continue
		}
		out.Total += a.res.Total
		out.SemanticUsed = out.SemanticUsed || a.res.SemanticUsed
		for _, h := range a.res.Hits {
			hits = append(hits, ClusterHistoryHit{SessionHit: h.SessionHit, NodeID: a.status.NodeID, NodeName: a.status.Name})
		}
	}
	slices.SortFunc(hits, func(x, y ClusterHistoryHit) int {
		return cmp.Or(
			cmp.Compare(y.Score, x.Score),
			cmp.Compare(x.NodeID, y.NodeID),
			cmp.Compare(x.WorkspaceRoot, y.WorkspaceRoot),
			cmp.Compare(x.SessionID, y.SessionID),
		)
	})
	seen := make(map[string]struct{}, len(hits))
	unique := hits[:0]
	for _, h := range hits {
		if _, dup := seen[h.SessionID]; dup {
			out.Total--
			continue
		}
		seen[h.SessionID] = struct{}{}
		unique = append(unique, h)
	}
	if offset < len(unique) {
		out.Hits = unique[offset:min(offset+limit, len(unique))]
	}
	return out
}
