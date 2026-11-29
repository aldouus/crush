The swarm tool sends a message from the current session to another
session identified by a color-animal address (or raw session id). The
target may live in any workspace on this Crush backend or on any other
node of the cluster. All sessions are peers: there is no parent/child
relationship between a sender and the sessions it messages or spawns.

Address formats accepted:

- `color-animal` (e.g. `aliceblue-tiger`) — canonical human-readable
  form. Fails with an ambiguous error if two sessions happen to share
  the same pair; retry with the 4-character shorthash suffix.
- `color-animal-shorthash` (e.g. `aliceblue-tiger-1a2b`) — disambiguated
  form. The shorthash is the last 4 characters of the target session's
  UUID (lowercased).
- A raw session UUID — always unambiguous.

Every form works for sessions on this node and on other cluster nodes.
Multi-word animals are written with hyphens (`lime-crane-fly-091d`);
a space inside the animal is accepted too (`lime-crane fly`).

Archived and sleeping targets:

- An archived session is still addressable by any form. Live sessions
  are preferred: an archived one is picked only when no live session
  matches the address. Delivering to it unarchives (resurrects) it.
- A session whose workspace is sleeping (detached after going idle,
  here or on another node) is woken: the workspace is brought back up
  on delivery. No need to spawn a replacement.

Errors:

- "does not match any session ... nodes X did not answer within Ns":
  nothing matched here and the named nodes did not reply in time, so
  the target may exist there. Retry, or use the raw session UUID.
- "node X is online but its Crush server did not respond (busy or
  restarting)": the send was already retried; wait a little and retry.
- "matches multiple sessions": add the shorthash or use the raw UUID.

Modes:

- `queue` (default): the message is dispatched as a new user turn on
  the target session. If the target is idle it starts running
  immediately; if it is already running, the message is enqueued and
  drains after the current turn finishes.
- `btw`: identical dispatch, but the delivered text is additionally
  prefixed with `[btw]` — the same marker the `/btw` slash command
  uses. If the target session is currently running, the target's
  agent treats the marker as an aside to fold into the ongoing turn
  rather than a fresh instruction. If the target is idle the marker
  is inert; the behavior collapses to `queue`.

Interrupting a stuck session: a `queue` message waits behind the
target's current turn, which may never end if the target is stuck.
Send a `btw` aside so it is folded into the running turn, and if the
target still does not respond, cancel its current turn (with the
session management tool) and then send a normal `queue` message.

Getting answers back: there is no automatic reply. When you need the
target's answer before you can continue, say so in the prompt and give
your own address (e.g. "reply via swarm to <your-color-animal>"), then
end your turn; the reply arrives as a new user turn in this session.
For fire-and-forget work (status updates, handing off independent
tasks), do not ask for a reply.

Special addresses:

- `new` — create a new session and send `prompt` as its initial user
  message. Choose the target workspace one of two ways:
  - `workspace_id` — an existing, currently-running workspace. Defaults
    to the sender's own workspace when omitted.
  - `path` — an existing directory path. The workspace rooted there is
    brought up if it is not currently running (initialized if new, or
    attached if previously detached), then the session is created in
    it. `path` takes precedence over `workspace_id` when both are set.
    If the path doesn't exist (or isn't a directory), creation fails and
    the error tells you: the bad path, the closest known workspace paths
    ("did you mean"), and a directory-only listing of the nearest
    existing parent. Pick a path from that output and retry; don't
    guess.
  Optionally pass `model` to choose what the new session runs on: a
  configured role name (`large`, `small`, `worker`, or a user-defined
  role), `provider/model`, or a bare model id, resolved in the TARGET
  workspace's config on every turn. Omitted, the new session runs its
  workspace's large model (the default). `model` is rejected for
  existing addresses.
  The new session is picked up by any attached client's sidebar; the
  agent runs immediately.
  If your workspace has yolo on, the workspace you spawn into gets yolo turned on too (never turned off).

The receiving session sees the message as a user turn prefixed with
`message from <color-animal>:`. The sender's color/animal and workspace
are also stored as structured metadata on the delivered message so
the target's UI can render a colored header.

Restrictions:

- Sub-agent sessions (task tool children, title/summary sessions) are
  not addressable.
- Sessions cannot address themselves.
