Search past conversation history. Useful for "did the user already tell me how to deploy this", "where did we discuss auth", or finding an exact error string or flag.

Matching is hybrid: an exact substring signal and (when an embedder is configured) a semantic vector signal are fused by Reciprocal Rank Fusion. Each hit is tagged exact / semantic / both. When no embedder is configured, or `semantic: false` is passed, it degrades to pure substring search.

Filters (all optional and combinable unless noted):

- `session_id`: limit to one session. Pass `current` for the active session. Session ids are local, so this cannot be combined with `all_workspaces` or a `nodes` value other than `current`.
- `scope`: `user` (default, user/shell messages) or `all` (include assistant replies and reasoning).
- `semantic`: force the vector signal on/off for this query.
- `include_archived`: also search archived sessions (default false). A session named by `session_id` is always searched, archived or not.
- `all_workspaces`: search every known workspace (attached and detached), not just the current one. Each hit reports its workspace root.
- `nodes`: which machines to search.
  - `current` (default): this machine only.
  - `cluster`: every node in the Crush cluster.
  - a node name, id, or id prefix (as listed by the `cluster` tool): that node only.
  On another node, "current workspace" means the workspace at the same project path there; add `all_workspaces: true` to search all of its workspaces. Each node gets about 5 seconds; slow or offline nodes never block the others and are reported in the footer (`ok`, `timeout`, `error`, `offline`). Each hit shows its node.
- `limit` / `offset`: paginate (default 20, max 50). The footer reports the next offset.

Results:

- Default (one workspace on this machine): one line per matching message.
- With `all_workspaces` or `nodes`: one line per session (its best-matching message), ranked by score across all workspaces and nodes. Paging here is by session and `offset + limit` may not exceed 200.

Each result shows the full session id and message id (lining up with list_sessions), the match type, timestamp, role, and a snippet.
