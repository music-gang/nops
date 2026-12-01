# Architecture

How Nops works inside. The states of a deployment are in
[deployment lifecycle](deployment-lifecycle.md); the rules every part keeps
are in [philosophy](philosophy.md).

## Components

| Package | Role |
|---|---|
| `cmd/nops` | Runs the server (`nops serve`): wires everything together and runs the loops and the dashboard. Any other command goes to `internal/cli`. |
| `internal/config` | Flags, environment variables, and the configuration file. |
| `internal/gitwatch` | Keeps each repository in memory and polls it. |
| `internal/nomadx` | Nomad client: parse, plan, CAS register, dispatch. |
| `internal/meta` | Reads and validates the `nops_*` keys. |
| `internal/acl` | Parses ACL policies and binding rules and decides what a token may do. |
| `internal/store` | SQLite, the only place state lives. |
| `internal/engine` | Detection and apply: the state machine. |
| `internal/hooks` | Runs a hook job and waits for its outcome. |
| `internal/cli` | The command line: a client of the API, and a few offline utilities. |
| `internal/web` | The dashboard, the login, and the git webhook. |
| `internal/metrics` | `/metrics`. Each scrape reads the store and the engine. |
| `internal/notify` | Notification adapters. |
| `internal/redact` | Removes secrets from the plan diff. |
| `internal/secret` | Generates random secrets. |
| `internal/version` | The build's version. |

## Loops

Nops moves deployments forward on its own:

1. **Detection** runs at startup, on every new commit, every
   `drift_interval`, and after anything that can change a job's state (a
   deployment ending, a reject, a retry, a pause).
2. **Apply** runs every `engine_interval` and advances active deployments.
3. **Recovery** is the first apply cycle after a start: it resumes whatever a
   restart interrupted ([deployment lifecycle](deployment-lifecycle.md#recovery-after-a-crash)).

## Reading the repositories

`gitwatch` keeps a shallow, in-memory clone of each repository's branch and
fetches it again when its head moves. Nops reads every `*.nomad.hcl` or
`*.nomad` file under the repository's path, with its optional
`<name>.vars.hcl`. Nomad parses each file. Its meta decides what it is:
`nops_role = "hook"` makes a hook, `nops_managed = "true"` a managed job;
Nops ignores anything else. Detection reads the files of every repository as
one set, so a hook serves the jobs of its namespace in any repository.

If a fetch fails, Nops keeps working on that repository's last good snapshot
and shows the error on the Overview.

## Detection

Each cycle, for every managed job, Nops:

1. plans the job against the cluster;
2. freezes the hooks it declares ([hook revisions](#hook-revisions));
3. revalidates its waiting deployment: Nops supersedes it when git or the
   live job changed ([revalidation](deployment-lifecycle.md#revalidating-pending-deployments));
4. creates a deployment if there is drift and the policy, a block, or a hold
   don't stop it.

A job's drift, hooks and state live in memory and are rebuilt every cycle;
only deployments go to SQLite. A deployment stores the full spec to register,
with the file and var-file it was parsed from, so apply registers exactly what
was planned and approved. The dashboard never shows that spec, only the
redacted diff. Once a deployment has ended, Nops drops them, with its hooks'
specs, after the [`spec_retention`](configuration.md#storage-intervals-and-timeouts)
period, except from the latest completed deployment of each job.

### Rules detection keeps

- A job is identified by namespace and ID. Nops ignores jobs outside the
  managed namespaces.
- A new commit supersedes a waiting deployment only if it changes the job's
  spec or hooks.
- A task group with a `scaling` block keeps its live count, so Nops doesn't
  fight the autoscaler.
- Two files that declare the same job, in one repository or in two, are
  both ignored with an ERROR.
- Nops refuses a file whose job its repository's
  [`jobs`](configuration.md#repositories) doesn't match, with an ERROR. A
  refused file is not a job or a hook, so it can't make another repository's
  job a duplicate, and it doesn't count as a file that doesn't parse. Its job
  counts as removed from that repository.
- A missing or invalid hook fails the deployment at detection.
- While any file doesn't parse, Nops doesn't treat missing jobs as removed:
  an unparsed file looks the same as a deleted one.

### Orphan jobs

Nops never stops a job it deployed. If you remove a deployed job from git and
it still runs in Nomad, the dashboard lists it as an orphan until you stop it,
put the file back, or dismiss it. Nops stops reporting a dismissed job until a
new deployment of it completes; its page shows who dismissed it, with an undo.

## Apply

Each step saves its state before it calls Nomad, so recovery is the same step
run again. Only `Approve` and `Reject` move a deployment out of
`pending_approval`.

1. **Pre-hooks** run in order ([hooks](hooks.md#several-hooks)).
2. **Register:** Nops plans again, and registers only if the plan still shows
   the difference it showed at detection. If someone changed the job, the
   deployment fails. A count Nops leaves to an autoscaler isn't a change.
3. **Wait for health**, within the [apply timeout](#the-apply-timeout).
4. **Post-hooks** run in order, then the deployment completes.

Nomad carries out the update according to the job's `update` block, so
rolling updates, canaries and `auto_revert` work as usual. A deployment that
doesn't become healthy fails; Nops doesn't roll back.

### Healthy

- With a Nomad deployment for this register: healthy when it's `successful`.
- Without one: healthy when Nomad has placed the whole new version and every
  allocation of it is `complete` for a `batch` or `sysbatch` job, so the
  [apply timeout](#the-apply-timeout) covers its whole run, and `running` or
  `complete` for any other job or one with `nops_healthy = "running"`. An
  allocation is `running` once its tasks, `poststop` tasks aside, have run
  for 10 seconds without a restart. While no node has room for part of a
  `service` or `batch` job, the deployment waits. A `system` or `sysbatch`
  job is healthy without the nodes that have no room, as its Nomad deployment
  would be. A failed or lost allocation that Nomad reschedules counts as its
  replacement does, and one Nomad gives up on fails the deployment.
- A job with no allocations, like a periodic or parameterized job: healthy
  once registered.

### The apply timeout

`apply_timeout`, or the job's `nops_apply_timeout`, counts from the start of
the apply and covers the register and the wait for health. When it runs out
while no node has room for part of the job, its message says what ran out. It
pauses while canaries wait for someone to promote them, and restarts in full
after the promotion. Promote from the deployment's page or in Nomad.

## Hook revisions

A deployment runs its hooks exactly as they were when it was created, so an
approval covers them. At detection, Nops hashes each hook's spec and includes
it in the deployment's spec hash. Before running a hook, Nops registers it as
its own job, `<hook-id>-<first 8 hex digits of the hash>`. After each cycle,
it stops the revisions no active deployment needs.

Each hook run is dispatched with an idempotency token, so a dispatch repeated
after a crash returns the same run instead of starting a second one.

## What Nops does not do

- Write to git, or write meta into a live job.
- Roll back, or stop the jobs it deploys.
- Pick nodes for hooks: the scheduler does ([hooks](hooks.md#placement)).
