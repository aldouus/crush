Check on, cancel, and list Crush sessions anywhere in the cluster. Use it to supervise peer sessions you sent work to with `swarm` or `cluster`.

Addresses are the same as for `swarm`: `color-animal`, `color-animal-shorthash`, or a raw session UUID. They are resolved across every workspace on every cluster node.

Actions:

- `session({ action: "status", address: "aliceblue-tiger" })`: reports (archived sessions resolve too and are flagged `archived: true`; a swarm send resurrects them) the node, workspace, title, and state (`busy`, `blocked` on a permission request or question, or `idle`), the tool currently running and for how long, queued prompts, last activity time, whether it is archived, and its stop reason.
- `session({ action: "cancel", address: "aliceblue-tiger" })`: aborts the session's current turn and drops its queued prompts, on whichever node owns it. You cannot cancel your own session.
- `session({ action: "list" })`: every top-level session cluster-wide, newest activity first. Filter with `stop_reason` and/or `busy_only: true`. Listing never wakes sleeping (detached) workspaces; their sessions show as `asleep`.

Stop reason is how the session's last turn ended:

- `running`: a turn is in progress right now.
- `completed`: the last turn ended normally.
- `user_canceled`: a user or a `cancel` stopped it.
- `error`: it failed (provider or tool error).
- `interrupted`: the server stopped mid-turn (killed, restarted, upgraded, crashed, or lost power). Interrupted sessions are never restarted automatically.
- none: it has not run a turn yet.

Is a peer busy or stuck?

- `status` it. `busy` with a current tool running for a long time (or no activity for a long time) suggests it is stuck. `blocked` means it waits on a human answering a permission request or question; cancelling will not help that, tell the user.
- To nudge a running peer without stopping it, `swarm` it with `mode: "btw"`; the note is folded into its current turn.
- To interrupt a stuck peer, `cancel` it, then `swarm` it a normal (queue mode) message with new instructions; after a cancel that send starts a fresh turn.

Restarting interrupted work:

1. `session({ action: "list", stop_reason: "interrupted" })` to find sessions that lost their turn when a server went down.
2. For each one you own or orchestrate, `swarm` it a message such as "You were interrupted by a server restart; continue where you left off." Sending wakes its workspace if it is asleep and starts a new turn, which clears the interrupted state.

Do not restart sessions you know nothing about; report them to the user instead.
