# Server redeploy

**Actors**: a member with `servers: manage`; the redeploy job (queue `provisioning`); the server.

Proxier changes a provisioned server by rendering its files again and applying the difference. A redeploy uses the same template version. An upgrade uses another version and can run on one server or as a rollout.

This flow also covers parameter changes, stack restarts, image updates, reboots and container logs. [Credential rotation](./credential-rotation.md) has its own flow and uses the same deployment steps.

## Steps: redeploy, upgrade, parameter change

1. The member chooses an action on an **active** server's page:
   - **Redeploy**: the current version.
   - **Upgrade**: pick a newer (or older) version. The form asks for parameters the target version adds that have no default, and shows ones it removes.
   - **Edit parameters**: the current version with changed values.
2. Proxier renders the target for this server and compares it with the server's **current files**: the files of its latest succeeded deployment that uploaded files (a restart, an image update or a reboot uploads nothing, so it does not count). It shows the **plan**:
   - the files that will be added, changed and removed (a diff per file, secrets masked);
   - the generated values that will be created;
   - the endpoints that will change (a changed connection URI is flagged: "links will get new URIs on their next refresh");
   - the steps that will run.
3. Nothing differs → "Nothing to change", with **Force redeploy**, which uploads everything and runs the redeploy steps anyway.
4. **Apply** queues the job. The page follows its steps and log.
5. Job steps:
   1. Connect over SSH. A pinned host key is required.
   2. Upload the changed files and delete the removed ones (`upload-files`).
   3. Run the version's `redeploy` steps (in the seed template: `compose up`).
   4. Store the new endpoints, then run the self-check, then run the proxy test through every endpoint.
   5. Record the deployment, the server's version and parameters. → `server.redeployed{kind, from_version, to_version, files_changed}`
6. A failure stops the job. The server stays **active**, at whatever state the remote side reached, and the deployment is recorded as failed. Health checks report the actual effect. → `server.redeploy_failed{kind, step, error}` (notifies). A cancelled job fails its deployment the same way (`error: cancelled`) and records the event with `cancelled: true`, which does not notify.
7. **Retry** on the job page resumes at the first unfinished step. If the upload succeeded, the retry reopens that deployment only if it is still the latest one and belongs to a job in the retry chain. A successful retry records the version and clears the warning. The original job stays in history.
8. **Roll back** on the latest deployment, when it failed after putting files on the server, opens a forced redeploy of the version and parameters of the current files through the same plan screen. It is forced because the failed deployment may have changed the server in ways the stored current files do not show.

## Steps: addresses

1. An **active** server → **Addresses…**.
2. **Add address**: an IPv4 and a hostname. Proxier checks that neither is the server's primary address or another non-retired server's address, and that the hostname is a full DNS name. It stores the address and queues a forced redeploy of the current version; the plan shows the files and endpoints it changes. A template that ignores addresses changes nothing, and only the address is stored.
3. **Remove** (the last additional address only): the server is redeployed without it. Positions never shift, so endpoints that bind by number keep their meaning. To replace an earlier address, remove the later ones first.
4. The member points the new hostname at its IP. Proxier never writes or checks that record; until it resolves, the proxy test through the endpoints on that address fails, and the deployment is recorded as failed while the server stays active.
5. → `server.address_added{ip, hostname}` / `server.address_removed{ip, hostname}`; the redeploy records `server.redeployed`.
6. Every check runs again in the transaction that stores or removes the address, so two members acting at once cannot both take one IP or hostname. The change is committed before the redeploy is queued. When the redeploy cannot start, the page stays and says "The address change was saved, but the redeploy did not start" with the reason; the member redeploys from the server page.

## Steps: rolling upgrade

1. The server list → select servers (or "all on older versions") → **Upgrade to default version**.
2. Proxier shows, per server, the version change and the number of changed files. Servers needing new parameters without defaults are listed and need values first.
3. **Start rollout** runs the upgrades **one server at a time**, in name order. The next server starts only after the previous one's proxy test passed. No job waits for another: each server's deploy job ends, and the `servers.rollout` event subscriber starts the next when it sees that job's `server.redeployed`.
4. The first failure (a cancelled job included) stops the rollout. The servers after it are untouched, and the rollout shows done / failed / not started per server.
5. **Stop rollout** starts nothing new; the server being upgraded finishes on its own. When the rollout ends, one `server.rollout_finished{state, done, failed, not_started}` is recorded.
6. A server that is not active, or already at the target version, when its turn comes is **skipped** with the reason shown.

## Steps: lighter operations

| Operation | Job steps | Records |
|---|---|---|
| Restart stack | `docker compose restart` in `dir`, then a self-check | `server.redeployed{kind: restart}` |
| Update images | `docker compose pull --quiet`, `up -d --remove-orphans --quiet-pull`, self-check, proxy test | `server.redeployed{kind: images, changed_images}` |
| Reboot | `systemctl reboot`, wait for SSH (timeout 5 min), self-check, proxy test | `server.redeployed{kind: reboot}` |
| Container logs | `docker compose logs --tail 200` per service. Read-only; the output goes into the job log, which is visible only on the job page. Also allowed on a **failed** server whose stack was uploaded | nothing |

## Rules

- Only one mutating job runs per server at a time (resource key `server:<id>`). A redeploy waits for a running rotation, and the reverse.
- A rotation cancelled after it generated new values is restored by a `servers.restore` job, queued in the cancellation.
- The plan is computed again when the job starts. If something changed between preview and apply (another deployment finished), the job applies the new difference and logs that the plan was recomputed.
- `upload-files` only removes files that an earlier deployment of this server created. Runtime data in `dir` (certificates, volumes) is never touched.
- Changing the template's default version never changes a server. Servers show "update available" until upgraded.
- Generated values a new version declares are created at upgrade. Values a version no longer declares are kept, so a rollback finds them.
- An endpoint key the target version no longer has disappears from the server's endpoints, and subscriptions stop serving it. The plan shows this as a warning before **Apply**.
- A redeploy never asks for the root password: Proxier's key is the only way in.

## Edge cases (each is a test)

- Redeploy with nothing changed → "Nothing to change", no job unless **Force redeploy**.
- Upgrade v1 → v2 where v2 changes only `site/index.html` → the plan shows one file. The job uploads it and runs `compose up`. Connection URIs unchanged.
- Upgrade where v2 adds parameter `log_level` without a default → the form asks for it before the plan is shown.
- Upgrade where v2 adds generated value `stats_token` → created at upgrade and listed in the plan.
- Upgrade where v2 removes `site/extra.css` that v1 deployed → the plan lists it as removed, and the job deletes it. `certbot/conf/` is untouched.
- Upgrade where v2 drops endpoint `main` → plan warning, and after apply the subscriptions no longer serve it.
- The server is unreachable → the job fails at connect, and the server's files are unchanged.
- `compose up` fails (bad image) → `server.redeploy_failed`. The page offers **Roll back**, and health reflects the broken stack on its next round.
- An upgrade fails at `compose up` after the upload. If the retry fails again, the warning links to that retry. Once a retry succeeds, Overview shows the new version and no longer offers **Roll back**.
- Cancelling a queued retry leaves the deployment of a running retry alone. Retrying a cancelled job can still use the original upload if no newer deployment has started.
- After a restart, an interrupted upgrade finishes before the next upgrade on that server starts. Each job records its own template version.
- A newer deployment has replaced the failed upload. Retrying the old job stops before it runs any commands on the server.
- Edit parameters during a running health check round → the round finishes or is skipped. The redeploy runs after any other mutating job on the server.
- A rolling upgrade of five servers where the third fails its proxy test → two upgraded, one failed, two not started. The rollout stops and reports it.
- Update images where no image changed → the job succeeds and records `changed_images: []`.
- Reboot where SSH doesn't come back within 5 min → the job fails, and health checks report the server.
- Add an address that is the primary IP, an additional IP of the same server, one of its previous IPs, or that has one of its hostnames → refused as a duplicate. An IP or hostname of another non-retired server (primary, previous or additional) → refused, naming that server.
- Remove an address that is not the last one → refused (409); nothing changes and no event is recorded.
- Two members add the same IP at once → one is stored, the other is refused.
- The address is stored but the redeploy cannot start → the page shows that the change was saved and why the redeploy did not start; no error page, and the address stays.
- A host key that changed since the last connection → the job fails with "host key changed" before uploading anything ([ADR 0007](../../adr/0007-agentless-ssh-with-pinned-host-keys.md)).
