# Jobs

**Actors**: a member with `activity` access (Cancel and Retry: the manage level of the job's area); modules (enqueue jobs from actions and event reactions); Scheduler; worker pools.

Proxier runs long or remote operations as stored jobs, including provisioning, checks, router syncs, discovery, notifications and backups. Members can inspect logs, retry failures and cancel work. Stored progress lets interrupted jobs resume after a restart. See [architecture](../../architecture.md#jobs) for the implementation.

## Steps: lifecycle

1. A module enqueues a job: type, queue, payload, resource key, optional coalescing key, optional delay, created by (a member / schedule / event).
   - If the coalescing key matches a **queued** job, the new request merges into it: the payload is merged and the later of the two run-after times is kept. No new job is created.
   - A fallback timer has a fixed deadline. If a job is already queued under its key, the timer leaves that job unchanged. When an [external check](../servers/server-health.md#verdict) finishes, it can withdraw its unused timer without recording a cancellation. Anyone watching the timer's live log returns to the Jobs list.
   - If it matches a **running** job, or one that already started and waits for a retry, one follow-up is queued (or merged into the existing follow-up). Only a job that has never started is merged into.
   - A module may ask to skip instead (`SkipIfBusy`): when the resource key has a running, queued or interrupted job, nothing is queued and the caller records the skip.
2. When its run-after time has passed, a worker of its queue with free capacity claims it, provided no other job with the same resource key is running. The job becomes `running` with a lease, and its attempt count goes up.
3. The job runs its steps in order. Each step is marked running, then succeeded or failed, with timings. Log lines stream to the job page as they are written, redacted.
4. All steps succeeded → `succeeded`.
5. A step failed:
   - attempts are left and the error is retryable → `queued` again, after the backoff for that type, from the failed step;
   - otherwise → `failed`, and the module records its own failure event (or `job.failed` when it has none).
6. **Cancel** on a queued job → `cancelled` at once. On a running job, the cancel is requested. The handler stops at the next step boundary (or sooner where a step supports it) → `cancelled`. Steps already done are not undone unless the job type defines a cleanup.
7. **Retry** on a failed or cancelled job creates a new job ("retry of #123") that starts at the step that didn't finish. It runs even if the original had no attempts left.

## Steps: restart

1. On startup, every `running` job of another boot is marked `interrupted` in its log at once (one process owns the database, so it cannot still be running). Inside one boot a lease that expires means a stuck runner: the job is interrupted and `/healthz` fails until then.
2. Interrupted jobs resume at the first unfinished step. Queued jobs with the same resource key wait for them. Every step is written to be safe to run twice.
3. A job whose type says it can't resume becomes `failed` with "interrupted by restart" (no job type says so).

A step may also return `Defer(d)`: the job is queued again after `d` without counting the attempt (Telegram rate limits).

## Rules

- At most one running job per resource key (`server:12`, `router:3`). Health checks don't queue behind mutating jobs: a check round for a server whose key is busy is skipped and recorded as skipped.
- A job never holds a database transaction across a remote call. It reads, acts remotely, then writes the result.
- Secrets a job handles are registered with its logger. Lines are scrubbed before they are stored, so no log, job page or download contains them.
- A job's payload stores its secret parts encrypted. The root password of a provisioning job is removed from the payload as soon as key login works.
- Logs are capped at 10,000 lines per job. Beyond that the middle is dropped, and a line says how many were dropped.
- Scheduled jobs never overlap themselves: a schedule whose previous job is still queued or running skips its turn and records the skip.
- Proxier keeps quiet jobs that succeeded on their first attempt for 24 hours, failed jobs for 90 days and other finished jobs for 30 days. The same limits apply to their logs.
- Daily cleanup measures each job's age from its finish time. It deletes up to 10 expired jobs per transaction so workers can renew their leases between batches.
- A member at `activity: own` sees only their own jobs on the Jobs page and in the header's cell: those they started (`created_by` is them), or whose subject is theirs. Another member's job by URL, its log or its stream is a 404 ([members](./members.md#ownership)).

Default retry policies:

| Job type | Attempts | Backoff |
|---|---|---|
| provision, redeploy, upgrade, rotate, retire | 1 (a member retries) | — |
| check rounds | 1 (the next round comes anyway) | — |
| router sync | 4 | 5 min, 15 min, 1 h |
| upstream refresh, catalog refresh | 3 | 10 min, 30 min |
| Telegram delivery | 3 | 10 s, 1 min, 5 min |
| backup | 2 | 15 min |

## Edge cases (each is a test)

- Two router-sync requests for router 3, the second while the first still waits out its delay (`routing.sync_delay`) → one job runs.
- A sync request while router 3's sync is running → exactly one follow-up queued. A third request merges into that follow-up.
- A redeploy for server 12 while its health check round is due → the check round is skipped, not queued.
- Two provisioning jobs for different servers → both run (concurrency 2). A third waits.
- A step fails with a retryable error, and attempts are left → queued again after the backoff, starting at that step. The log shows both attempts.
- Cancel a queued job → `cancelled`, never claimed.
- Cancel a running provisioning job during "Install Docker" → it stops after that step. State `cancelled`, the server `failed`, and the log says who cancelled.
- The container restarts while a router sync is in its push step → after start the job is `interrupted`, then resumes. The service block it re-runs is idempotent, and the router ends correct.
- Retry a failed job → a new job linked to the old one, starting at the failed step.
- A log line containing the root password, a generated UUID or a link token → stored with `•••`.
- A job writing 15,000 lines → 10,000 kept, with a marker line.
- A daily schedule whose previous run is still going → skip recorded, no second job.
- A job failed 31 days ago → still listed (failed jobs are kept 90 days). One that succeeded 31 days ago → gone.
- Cleanup stops midway through a batch → SQLite rolls back only that batch. The next run deletes the remaining expired jobs.
- A member at `activity: own` → the Jobs page lists the jobs they started and those of their things, not another member's; that job's page and log by URL → 404 (`TestActivityAndJobsAtOwnShowOnlyTheMembers`).
