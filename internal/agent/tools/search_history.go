package tools

import (
	"context"
	_ "embed"
	"fmt"
	"strings"
	"time"

	"github.com/taigrr/fantasy"

	"github.com/taigrr/crush/internal/embedding"
	"github.com/taigrr/crush/internal/historysearch"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/session"
)

// CrossWorkspaceHit is one per-session hit returned by a cross-workspace
// fan-out. It mirrors the backend's per-session result but is defined
// locally so the tools package doesn't import the backend/proto layers
// (which would create an import cycle).
type CrossWorkspaceHit struct {
	SessionID     string
	SessionTitle  string
	WorkspaceRoot string
	Match         string
	Snippet       string
	MessageID     string
	Role          string
	CreatedAt     time.Time
}

// CrossWorkspaceResult is the merged, ranked page of cross-workspace hits.
type CrossWorkspaceResult struct {
	Hits         []CrossWorkspaceHit
	Total        int
	SemanticUsed bool
}

// HistorySearcher is the minimal contract the search_history tool needs
// to fan a query out over every known workspace (attached and
// registry-detached) and merge the results. It is satisfied by the
// backend shim; when nil the tool searches only the local workspace.
// limit is the number of sessions wanted from the top of the ranking.
type HistorySearcher interface {
	SearchAllWorkspaces(ctx context.Context, requestingWorkspaceID, query, scope string, semantic *bool, includeArchived bool, limit int) (CrossWorkspaceResult, error)
}

// ClusterHistoryQuery is a history search over one or more cluster nodes.
type ClusterHistoryQuery struct {
	Query           string
	Scope           string
	Semantic        *bool
	IncludeArchived bool
	AllWorkspaces   bool
	// Nodes is "cluster" or a node name, id, or id prefix.
	Nodes  string
	Limit  int
	Offset int
}

// ClusterHistoryHit is a per-session hit tagged with its node.
type ClusterHistoryHit struct {
	CrossWorkspaceHit
	NodeID   string
	NodeName string
}

// NodeSearchStatus reports how one node answered a cluster search:
// Status is ok, timeout, error, or offline.
type NodeSearchStatus struct {
	NodeID string
	Name   string
	Status string
	Error  string
	Total  int
}

// ClusterHistoryResult is a merged page of cluster hits.
type ClusterHistoryResult struct {
	Hits         []ClusterHistoryHit
	Total        int
	Offset       int
	SemanticUsed bool
	Nodes        []NodeSearchStatus
}

// ClusterHistorySearcher runs a history search across cluster nodes. A
// [HistorySearcher] that also implements it enables the nodes param.
type ClusterHistorySearcher interface {
	SearchClusterHistory(ctx context.Context, requestingWorkspaceID string, q ClusterHistoryQuery) (ClusterHistoryResult, error)
}

const (
	SearchHistoryToolName = "search_history"
	maxHistoryMatches     = 50
	// maxCrossSessions bounds limit+offset for the per-session
	// (cross-workspace and cluster) searches.
	maxCrossSessions = historysearch.MaxSessionLimit
	// currentSessionSentinel is the session_id value that resolves to
	// the running session from context.
	currentSessionSentinel = "current"
	// nodesCurrent searches only this machine.
	nodesCurrent = "current"
)

//go:embed search_history.md
var searchHistoryDescription string

// SearchHistoryParams scopes the search. SessionID and Scope are
// independent: SessionID optionally limits the search to one session,
// and Scope optionally widens the role filter from user-only to all
// messages.
type SearchHistoryParams struct {
	Query     string              `json:"query" description:"Search query (case-insensitive). Matched as a substring and, when embeddings are enabled, semantically."`
	SessionID string              `json:"session_id,omitempty" description:"Optional: limit the search to a single session. Pass 'current' for the active session. Only valid with nodes='current' and without all_workspaces."`
	Scope     historysearch.Scope `json:"scope,omitempty" description:"Which messages to search: 'user' (default, user/shell messages only) or 'all' (include assistant replies and reasoning)"`
	Semantic  *bool               `json:"semantic,omitempty" description:"Force semantic (vector) matching on/off for this query. Defaults to the global hybrid_search setting."`
	Limit     int                 `json:"limit,omitempty" description:"Max matches to return per page (default 20, max 50)"`
	Offset    int                 `json:"offset,omitempty" description:"Number of matches to skip for pagination (default 0)"`
	// AllWorkspaces opts into cross-workspace search: when true the tool
	// searches every known workspace (attached and registry-detached)
	// and merges the results. Ignored (and unavailable) when SessionID
	// is set, since a session id is workspace-local.
	AllWorkspaces   bool   `json:"all_workspaces,omitempty" description:"Search across every known workspace (attached and detached), not just the current one. Cannot be combined with session_id."`
	IncludeArchived bool   `json:"include_archived,omitempty" description:"Include archived sessions (default false). An explicit session_id is always searched."`
	Nodes           string `json:"nodes,omitempty" description:"Which machines to search: 'current' (default, this machine), 'cluster' (every cluster node), or one node name/id as listed by the cluster tool."`
}

// NewSearchHistoryTool returns the search_history tool. emb may be an
// inert service (no embedder configured); in that case search degrades
// to substring matching. searcher enables cross-workspace fan-out when
// non-nil (the local workspace's own id is passed as senderWorkspaceID),
// and cross-node search when it also implements
// [ClusterHistorySearcher]; pass a nil searcher to disable both.
func NewSearchHistoryTool(messages message.Service, sessions session.Service, emb embedding.Service, searcher HistorySearcher, senderWorkspaceID string) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		SearchHistoryToolName,
		searchHistoryDescription,
		func(ctx context.Context, params SearchHistoryParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			query := strings.TrimSpace(params.Query)
			if query == "" {
				return fantasy.NewTextErrorResponse("query is required"), nil
			}

			limit := params.Limit
			if limit <= 0 {
				limit = 20
			}
			if limit > maxHistoryMatches {
				limit = maxHistoryMatches
			}
			offset := max(params.Offset, 0)

			nodes := strings.TrimSpace(params.Nodes)
			if nodes != "" && !strings.EqualFold(nodes, nodesCurrent) {
				if params.SessionID != "" {
					return fantasy.NewTextErrorResponse("nodes cannot be combined with session_id; session ids are local to one machine"), nil
				}
				cs, ok := searcher.(ClusterHistorySearcher)
				if !ok {
					return fantasy.NewTextErrorResponse("cross-node search is unavailable in this context"), nil
				}
				if offset+limit > maxCrossSessions {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("offset+limit may not exceed %d for cross-node search", maxCrossSessions)), nil
				}
				res, err := cs.SearchClusterHistory(ctx, senderWorkspaceID, ClusterHistoryQuery{
					Query:           query,
					Scope:           string(params.Scope),
					Semantic:        params.Semantic,
					IncludeArchived: params.IncludeArchived,
					AllWorkspaces:   params.AllWorkspaces,
					Nodes:           nodes,
					Limit:           limit,
					Offset:          offset,
				})
				if err != nil {
					msg := fmt.Sprintf("search failed: %s", err)
					if len(res.Nodes) > 0 {
						msg += "\n" + formatNodeStatuses(res.Nodes)
					}
					return fantasy.NewTextErrorResponse(msg), nil
				}
				return fantasy.NewTextResponse(formatClusterHits(query, res)), nil
			}

			// Cross-workspace fan-out: a session id is workspace-local, so
			// the two are mutually exclusive. Requires a wired searcher.
			if params.AllWorkspaces {
				if params.SessionID != "" {
					return fantasy.NewTextErrorResponse("all_workspaces cannot be combined with session_id"), nil
				}
				if searcher == nil {
					return fantasy.NewTextErrorResponse("cross-workspace search is unavailable in this context"), nil
				}
				if offset+limit > maxCrossSessions {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("offset+limit may not exceed %d for cross-workspace search", maxCrossSessions)), nil
				}
				res, err := searcher.SearchAllWorkspaces(ctx, senderWorkspaceID, query, string(params.Scope), params.Semantic, params.IncludeArchived, offset+limit)
				if err != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("search failed: %s", err)), nil
				}
				if res.Total == 0 {
					return fantasy.NewTextResponse(fmt.Sprintf("No matches for %q across workspaces", query)), nil
				}
				return fantasy.NewTextResponse(formatCrossWorkspaceHits(query, res, offset)), nil
			}

			// Resolve the magic "current" value to the running session so
			// the agent can scope to this conversation without a prior
			// lookup. Empty stays empty (= all sessions).
			sessionID := params.SessionID
			if sessionID == currentSessionSentinel {
				sessionID = GetSessionFromContext(ctx)
				if sessionID == "" {
					return fantasy.NewTextErrorResponse("no current session in context; pass an explicit session_id"), nil
				}
			}

			res, err := historysearch.Search(ctx, messages, sessions, emb, query, historysearch.Options{
				SessionID:       sessionID,
				Scope:           params.Scope,
				Semantic:        params.Semantic,
				Limit:           limit,
				Offset:          offset,
				ExcludeArchived: !params.IncludeArchived,
			})
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("search failed: %s", err)), nil
			}

			if res.Total == 0 {
				return fantasy.NewTextResponse(fmt.Sprintf("No matches for %q", query)), nil
			}
			if len(res.Hits) == 0 {
				return fantasy.NewTextResponse(fmt.Sprintf("No matches for %q at offset %d (only %d total)", query, res.Offset, res.Total)), nil
			}
			return fantasy.NewTextResponse(formatHistoryHits(query, res)), nil
		},
	)
}

func searchModeLabel(semanticUsed bool) string {
	if semanticUsed {
		return "hybrid"
	}
	return "substring"
}

func hitTitle(title string) string {
	if title == "" {
		return "(untitled)"
	}
	return title
}

func hitRoot(root string) string {
	if root == "" {
		return "(unknown workspace)"
	}
	return root
}

// formatCrossWorkspaceHits renders a page of merged cross-workspace hits.
// res holds the top offset+limit sessions; the page starts at offset.
// Each hit carries its originating workspace root so the agent can tell
// which project a match came from.
func formatCrossWorkspaceHits(query string, res CrossWorkspaceResult, offset int) string {
	if offset >= len(res.Hits) {
		return fmt.Sprintf("No matches for %q across workspaces at offset %d (only %d total)", query, offset, res.Total)
	}
	page := res.Hits[offset:]
	var b strings.Builder
	last := offset + len(page)
	fmt.Fprintf(&b, "Matches %d-%d of %d for %q across workspaces (%s):\n\n", offset+1, last, res.Total, query, searchModeLabel(res.SemanticUsed))
	for i, h := range page {
		fmt.Fprintf(&b, "#%d [%s] %s — %s {%s}\n  workspace %s\n  session %s · message %s\n  %s\n\n",
			offset+i+1, h.CreatedAt.Format("2006-01-02 15:04"), h.Role, hitTitle(h.SessionTitle), h.Match,
			hitRoot(h.WorkspaceRoot), h.SessionID, h.MessageID, h.Snippet)
	}
	if last < res.Total {
		fmt.Fprintf(&b, "%d more session(s). Pass offset=%d to see the next page.\n", res.Total-last, last)
	}
	return b.String()
}

// formatClusterHits renders a merged page of cross-node hits followed by
// a footer saying which nodes answered and which did not.
func formatClusterHits(query string, res ClusterHistoryResult) string {
	var b strings.Builder
	switch {
	case res.Total == 0:
		fmt.Fprintf(&b, "No matches for %q across nodes.\n", query)
	case len(res.Hits) == 0:
		fmt.Fprintf(&b, "No matches for %q across nodes at offset %d (only %d total).\n", query, res.Offset, res.Total)
	default:
		last := res.Offset + len(res.Hits)
		fmt.Fprintf(&b, "Matches %d-%d of %d for %q across nodes (%s):\n\n", res.Offset+1, last, res.Total, query, searchModeLabel(res.SemanticUsed))
		for i, h := range res.Hits {
			fmt.Fprintf(&b, "#%d [%s] %s — %s {%s}\n  node %s · workspace %s\n  session %s · message %s\n  %s\n\n",
				res.Offset+i+1, h.CreatedAt.Format("2006-01-02 15:04"), h.Role, hitTitle(h.SessionTitle), h.Match,
				nodeLabel(h.NodeName, h.NodeID), hitRoot(h.WorkspaceRoot), h.SessionID, h.MessageID, h.Snippet)
		}
		if last < res.Total {
			fmt.Fprintf(&b, "%d more session(s). Pass offset=%d to see the next page.\n", res.Total-last, last)
		}
	}
	b.WriteString(formatNodeStatuses(res.Nodes))
	return b.String()
}

// formatNodeStatuses renders the per-node answer footer.
func formatNodeStatuses(nodes []NodeSearchStatus) string {
	var b strings.Builder
	b.WriteString("Nodes: ")
	for i, n := range nodes {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(nodeLabel(n.Name, n.NodeID) + " " + n.Status)
		switch {
		case n.Status == "ok":
			fmt.Fprintf(&b, " (%d)", n.Total)
		case n.Error != "":
			fmt.Fprintf(&b, " (%s)", n.Error)
		}
	}
	b.WriteString("\n")
	return b.String()
}

func nodeLabel(name, id string) string {
	switch {
	case name != "":
		return name
	case id != "":
		return id
	default:
		return "this node"
	}
}

// formatHistoryHits renders a page of fused hits. Each hit shows the
// full session id and title (lining up with list_sessions), the match
// type, and a snippet, with a pagination footer.
func formatHistoryHits(query string, res embedding.SearchResult) string {
	var b strings.Builder
	first := res.Offset + 1
	last := res.Offset + len(res.Hits)
	fmt.Fprintf(&b, "Matches %d-%d of %d for %q (%s):\n\n", first, last, res.Total, query, searchModeLabel(res.SemanticUsed))
	for _, h := range res.Hits {
		fmt.Fprintf(&b, "#%d [%s] %s — %s {%s}\n  session %s · message %s\n  %s\n\n",
			h.Rank, h.CreatedAt.Format("2006-01-02 15:04"), h.Role, hitTitle(h.SessionTitle), h.Match,
			h.SessionID, h.SourceID, h.Snippet)
	}
	if last < res.Total {
		fmt.Fprintf(&b, "%d more match(es). Pass offset=%d to see the next page.\n", res.Total-last, last)
	}
	return b.String()
}
