Schedule this session to wake itself up later with a prompt you write now.
Use this instead of `sleep N` in bash: sleeping blocks the turn, burns a
tool call, times out, and dies with the process. A loop ends your turn and
delivers a new user turn to this session when it fires.

<when_to_use>
- Wait for something slow (CI, a deploy, a long build, another agent):
  `delay: "10m"` for a single check-back.
- Poll on a fixed interval: `every: "15m"`, optionally `max_runs: 8`.
- For wall-clock schedules ("every hour on the hour", "daily at 9am"),
  use the `cron` tool instead.
</when_to_use>

<actions>
- `create`: requires `prompt` and `delay` and/or `every` (Go durations,
  minimum 10s). `delay` alone = one wake-up; `every` repeats (first run
  after `delay`, or after `every` if no delay). `max_runs` caps repeats.
- `list`: show this session's loops and cron jobs with their ids and next
  run times.
- `cancel`: stop one by `id`, or `id: "all"` for every schedule of this
  session. Always cancel a repeating loop once its purpose is met.
</actions>

<behavior>
- After creating a loop, end your turn. Do not sleep or poll yourself.
- The wake-up arrives as a user turn starting with `[scheduled wake-up]`
  followed by your prompt. If the session is busy it is queued behind the
  current turn.
- Write `prompt` as complete instructions to your future self (what to
  check, what to do next, when to cancel), since context may have moved on.
- Loops are persisted and survive restarts; missed wake-ups fire once on
  startup, not once per missed interval. The user can also pause or delete
  them from the "Scheduled wake-ups" command palette entry.
</behavior>
