Schedule this session to be woken by a standard cron expression, for
recurring wall-clock tasks: hourly reports, a daily 9am check, weekday
standups. When the job fires, your prompt is delivered to this session as a
new user turn. Never emulate this with `sleep` in bash.

<when_to_use>
- Use `cron` when the time of day matters ("0 9 * * 1-5", "@daily",
  "@hourly", "30 */2 * * *").
- Use `loop` instead for relative waits ("check back in 10 minutes") or
  fixed intervals from now ("every 15m").
</when_to_use>

<actions>
- `create`: requires `prompt` and `schedule` (5 fields: minute hour
  day-of-month month day-of-week, server local time; descriptors like
  `@hourly`, `@daily`, `@weekly` work too). Optional `max_runs`.
- `list`: show this session's cron jobs and loops with ids and next runs.
- `cancel`: stop one by `id`, or `id: "all"` for every schedule of this
  session.
</actions>

<behavior>
- After creating a job, end your turn; it fires on its own.
- The wake-up starts with `[scheduled wake-up]` followed by your prompt,
  and is queued if the session is busy.
- Jobs are persisted globally, tied to this session and its workspace, and
  survive restarts. A sleeping workspace is brought back up when its job
  fires. Runs missed while Crush was down fire once on startup, not as a
  burst.
- Write `prompt` as self-contained instructions; the user can pause or
  delete jobs from the "Scheduled wake-ups" command palette entry.
</behavior>
