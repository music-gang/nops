# Changelog

What changes in each release of Nops, newest first. Before upgrading, read
[Upgrading](docs/running-nops.md#upgrading). Release candidates are on the
[GitHub releases](https://github.com/music-gang/nops/releases) only.

## v0.18.0

### Breaking changes

- `config`: `nops serve` no longer takes options from environment variables,
  deprecated since v0.16.0. It refuses to start with `NOPS_CONFIG`,
  `NOPS_LISTEN_ADDR`, `NOPS_PUBLIC_URL`, `NOPS_DB_PATH`, `NOPS_NOMAD_ADDR` or
  `NOPS_LOG_LEVEL` set. Before upgrading, pass `-config` as a flag, and move
  the others to the configuration file or to their flag. The variables of the
  [command-line client](docs/cli.md#configuration), such as `NOPS_ADDR`, stay
  ([rules](docs/configuration.md#rules),
  [#372](https://github.com/music-gang/nops/pull/372)).

### Other changes

- The dependencies are updated: `go-git` moves to v5.19.5, `hcl` to v2.26.0
  and `golang.org/x/crypto` to v0.62.0
  ([#375](https://github.com/music-gang/nops/pull/375),
  [#368](https://github.com/music-gang/nops/pull/368),
  [#376](https://github.com/music-gang/nops/pull/376)).

## v0.17.3

### Other changes

- Built with Go 1.27.5, which fixes vulnerabilities in `net/http`,
  `encoding/json` and `mime/multipart`, with the dependencies updated
  ([#366](https://github.com/music-gang/nops/pull/366),
  [#362](https://github.com/music-gang/nops/pull/362),
  [#363](https://github.com/music-gang/nops/pull/363),
  [#364](https://github.com/music-gang/nops/pull/364),
  [#365](https://github.com/music-gang/nops/pull/365)).

## v0.17.2

### Fixes

- `engine`: a retry after a Nomad deployment that failed without
  `auto_revert` fails at once when nothing of the job is placed or about to
  be. It no longer waits for the whole apply timeout, or ends completed on a
  canary that Nomad stopped, with the previous version still in service. A
  retry doesn't restart a failed Nomad deployment: its error and the
  dashboard say to push a new spec, or revert the job in Nomad and retry
  ([not retrying an unchanged failure](docs/deployment-lifecycle.md#not-retrying-an-unchanged-failure),
  [#359](https://github.com/music-gang/nops/pull/359)).

## v0.17.1

### Fixes

- `engine`: a job with a `poststop` task no longer fails its deployment at
  the apply timeout when it has no Nomad deployment and is healthy once it
  runs, as a `batch` job with `nops_healthy = "running"`. Since v0.17.0 the
  `poststop` task, which waits for the others to end, kept its allocation
  from counting as running ([healthy](docs/architecture.md#healthy),
  [#354](https://github.com/music-gang/nops/pull/354)).
- `redact`: the plan diff hides every option of an artifact except `ref`,
  `rev`, `depth`, `archive`, `checksum` and `filename`. The private key of a
  repository cloned over SSH showed on the dashboard, in the API, and to a
  token that may only plan. A diff saved before the upgrade is redacted too
  when shown, but a key that reached one is in the backups: rotate it
  ([secret redaction](docs/dashboard.md#secret-redaction),
  [#353](https://github.com/music-gang/nops/pull/353)).
- `web`: over HTTP/2, with the `tls` block, a plan that waits longer than
  `write_timeout` before its answer, or a backup of a database that takes
  that long to copy, no longer fails with `stream error: INTERNAL_ERROR`
  ([listen](docs/configuration.md#listen),
  [#355](https://github.com/music-gang/nops/pull/355)).

## v0.17.0

### Features

- `cli`: `nops config validate <file>` checks a configuration file as
  `nops serve` reads it, with the same messages, and exits non-zero when it's
  invalid. It runs offline, so a pipeline can check the file before it
  reaches the server ([commands](docs/cli.md#commands),
  [#344](https://github.com/music-gang/nops/pull/344)).
- `engine`: `nops plan` and `POST /api/plan` show what Nops would do with a
  change to a repository before it's merged, so a pipeline on the pull
  request can check it: each job's sync state, policy, hooks, meta issues and
  redacted diff, and the jobs the change removes. Nops writes nothing, and
  the command exits non-zero on an error that keeps a job from deploying. It
  takes the new `plan` capability, which `policy = "write"` grants
  ([planning a change](docs/cli.md#planning-a-change),
  [#347](https://github.com/music-gang/nops/pull/347)).
- `meta`: `nops_apply_timeout` sets a job's own apply timeout, with
  `apply_timeout` as the default. The deployment's page shows the one that
  applies ([the apply timeout](docs/architecture.md#the-apply-timeout),
  [#345](https://github.com/music-gang/nops/pull/345)).
- `meta`: a `batch` or `sysbatch` job with `nops_healthy = "running"` is
  healthy once it runs instead of once its run is over, so its post-hooks
  run while it still runs. Without a Nomad deployment, a running allocation
  now counts once its tasks have run for 10 seconds without a restart: a job
  whose task fails in its first seconds fails its deployment instead of
  completing it ([healthy](docs/architecture.md#healthy),
  [#346](https://github.com/music-gang/nops/pull/346)).

### Other changes

- The dependencies are updated: `modernc.org/sqlite` moves to v1.63.0
  ([#343](https://github.com/music-gang/nops/pull/343)).
- The image's base, `distroless/static-debian13`, moves to a newer digest
  ([#339](https://github.com/music-gang/nops/pull/339)).

## v0.16.0

### Breaking changes

- `config`: `nops serve` reads its options from the `-config` file. Only
  `-config`, `-listen-addr`, `-public-url`, `-db-path`, `-nomad-addr` and
  `-log-level` stay flags. Nops refuses to start without an `auth` block, or
  with any other flag or `NOPS_*` variable, and names the attribute that
  replaces it. Move them as the [upgrade notes](#upgrade-notes) say
  ([configuration](docs/configuration.md),
  [#325](https://github.com/music-gang/nops/pull/325),
  [#326](https://github.com/music-gang/nops/pull/326),
  [#327](https://github.com/music-gang/nops/pull/327),
  [#331](https://github.com/music-gang/nops/pull/331),
  [#332](https://github.com/music-gang/nops/pull/332),
  [#333](https://github.com/music-gang/nops/pull/333)).

### Upgrade notes

1. Write the `-config` file with what your flags and variables set, each
   secret in the file a `*_file` attribute names. Three names keep what
   Nops has recorded: `repository "default"` for the repository of
   `-git-url`, so the deployments keep their repository; `auth "oidc"` or
   `auth "basic"`, so the binding rules keep matching; a `notify` block named
   after its type, such as `notify "slack"`, so the `adapter` label of
   `nops_notifications_failed_total` keeps its value.
2. In the Nops job, remove the other flags and variables, pass `-config`,
   and move the image to `0.16`. The
   [example job](docs/running-nops.md#as-a-nomad-job) shows the result.

### Features

- `config`: two `notify` blocks of the same type can run side by side, each
  with its own timeout ([notifications](docs/configuration.md#notifications),
  [#325](https://github.com/music-gang/nops/pull/325)).
- `config`: each `NOPS_*` variable that `nops serve` still reads is
  deprecated, and logs a WARN at start naming the attribute that replaces it
  ([rules](docs/configuration.md#rules),
  [#334](https://github.com/music-gang/nops/pull/334)).
- `engine`: after `spec_retention`, 30 days by default, a deployment that
  has ended loses its job spec, its file and var-file, and its hooks' specs,
  except the latest completed one of each job. The database and its backups
  no longer grow for good, nor keep secrets that nothing reads. The plan
  diff, the events, and the hook runs stay. The first detection cycle after
  the upgrade drops the specs of the deployments that ended over 30 days
  ago: set `spec_retention = "0"` before upgrading to keep them
  ([storage](docs/configuration.md#storage-intervals-and-timeouts),
  [#335](https://github.com/music-gang/nops/pull/335)).
- Dismiss an orphan job from its page, the Overview, the API, or
  `nops dismiss`: Nops stops reporting it and leaves it running, until a new
  deployment of the job completes. It takes the new `dismiss` capability,
  which `policy = "write"` grants
  ([orphan jobs](docs/architecture.md#orphan-jobs),
  [#336](https://github.com/music-gang/nops/pull/336)).

### Other changes

- The dependencies are updated: `golang.org/x/crypto` moves to v0.59.0
  ([#330](https://github.com/music-gang/nops/pull/330)).
- The image's base, `distroless/static-debian13`, moves to a newer digest
  ([#328](https://github.com/music-gang/nops/pull/328)).

## v0.15.6

### Fixes

- `engine`: a `system` or `sysbatch` job without a Nomad deployment no longer
  fails at the apply timeout while a node has no room for it: it's healthy on
  the nodes with room, as its Nomad deployment would be. With a Nomad
  deployment or without one, the completion names the nodes without room
  ([healthy](docs/architecture.md#healthy),
  [#322](https://github.com/music-gang/nops/pull/322)).
- `hooks`: a hook dispatch that Nomad answers with 429, or whose connection
  never opens, no longer fails the hook: Nops sends it again on each poll
  until the hook's timeout, which names the last error. After any other
  dispatch error, a hook that Nomad didn't create fails with Nomad's error,
  no longer with a message saying that Nops stopped
  ([#323](https://github.com/music-gang/nops/pull/323)).

## v0.15.5

### Fixes

- `store`: the Jobs page and the orphan check no longer read the whole
  deployment history on each refresh and detection cycle: their cost follows
  the number of jobs, however long the history grows. The upgrade reads the
  history once to fill a table of the latest deployment of each job
  ([#315](https://github.com/music-gang/nops/pull/315)).
- `store`: the lists, newest first, no longer show rows of the same second
  oldest first, and the latest deployment of a job is no longer the older of
  two created within one second. The upgrade rewrites the stored timestamps
  once ([#316](https://github.com/music-gang/nops/pull/316)).
- `meta`: a `nops_*` key that doesn't apply to its job logs a WARN that names
  it and says why: a managed job's key on a hook, and `nops_pre_hook` or
  `nops_post_hook` on a job that isn't managed
  ([validation](docs/meta-keys.md#validation),
  [#317](https://github.com/music-gang/nops/pull/317)).
- `engine`: a job without a Nomad deployment that Nomad places only in part
  no longer completes its deployment: it waits for the rest, up to the apply
  timeout. An allocation Nomad gives up on fails the deployment at once with
  its own failure, even while another part of the job waits for room. When
  the apply timeout runs out while no node has room for part of a job, its
  message names the cause
  ([healthy](docs/architecture.md#healthy),
  [the apply timeout](docs/architecture.md#the-apply-timeout),
  [#318](https://github.com/music-gang/nops/pull/318)).

## v0.15.4

### Fixes

- `engine`: a `batch` or `sysbatch` job without a Nomad deployment is healthy
  only once every allocation of the new version is complete, so a job that
  fails after it starts fails its deployment, and its post-hooks don't run.
  The apply timeout covers its whole run
  ([healthy](docs/architecture.md#healthy),
  [#299](https://github.com/music-gang/nops/pull/299)).

## v0.15.3

### Other changes

- Built with Go 1.27.4, with the dependencies updated
  ([#291](https://github.com/music-gang/nops/pull/291),
  [#287](https://github.com/music-gang/nops/pull/287),
  [#288](https://github.com/music-gang/nops/pull/288)).
- The image's base, `distroless/static-debian13`, moves to a newer digest
  ([#286](https://github.com/music-gang/nops/pull/286)).
- `policies`: the docs say that a job stopped in Nomad and kept in git runs
  again, and how to keep it stopped
  ([pausing a job](docs/policies.md#pausing-a-job),
  [#289](https://github.com/music-gang/nops/pull/289)).
- The docs say that a hold supersedes only a deployment under `auto`: one
  waiting for approval stays
  ([holding a job](docs/deployment-lifecycle.md#holding-a-job),
  [#290](https://github.com/music-gang/nops/pull/290)).

## v0.15.2

### Fixes

- `engine`: a job without a Nomad deployment, like a batch job, no longer
  fails its deployment on the first failed or lost allocation when Nomad
  reschedules it. The replacement decides, within the apply timeout, and the
  deployment fails only once Nomad gives up on the allocation
  ([healthy](docs/architecture.md#healthy),
  [#277](https://github.com/music-gang/nops/pull/277)).
- `engine`: a job that Nomad couldn't read or plan no longer looks gone from
  git until the next cycle. It shows the new **Nomad error** sync state with
  the error, an approval answers `409` with it, and pause and resume work.
  `nops_job_drift` and `nops_job_blocked` have no series for it
  ([sync state of a job](docs/dashboard.md#sync-state-of-a-job),
  [metrics](docs/metrics.md),
  [#278](https://github.com/music-gang/nops/pull/278)).

## v0.15.1

### Features

- `hooks`: a hook that no node has room for still waits until its timeout,
  but Nops logs a WARN with the cause, and the timeout's error names the
  resource that ran out, like `no room on 1 node (memory)`
  ([placement](docs/hooks.md#placement),
  [#262](https://github.com/music-gang/nops/pull/262)).

### Fixes

- `web`: `/healthz` answers `ok` without the version, so a request without a
  token no longer learns which version runs. The dashboard's footer,
  `nops_build_info` on `/metrics` and `-version` still show it
  ([#263](https://github.com/music-gang/nops/pull/263)).

### Other changes

- Tested against Nomad 2.1.1 and 2.0.7, the latest patch of the two most
  recent Nomad minor releases. Support for a Nomad minor release ends only
  in a minor release of Nops
  ([Nomad compatibility](README.md#nomad-compatibility),
  [#260](https://github.com/music-gang/nops/pull/260),
  [#269](https://github.com/music-gang/nops/pull/269)).
- `hooks`: a hook whose failures are often transient, like an image pull,
  may keep a few restarts within its timeout, as the pre-pull on every node
  now does ([rules for hook authors](docs/hooks.md#rules-for-hook-authors),
  [pre-pull on every node](docs/hooks.md#pre-pull-on-every-node),
  [#265](https://github.com/music-gang/nops/pull/265)).
- The image's base, `distroless/static-debian13`, moves to a newer digest
  ([#255](https://github.com/music-gang/nops/pull/255)).

## v0.15.0

### Features

- `config`: the dashboard's server has timeouts, on by default: 10 seconds to
  send the request headers, a minute for the whole request, a minute for the
  answer, and 2 minutes for an idle connection. A slow client can no longer
  hold a connection for as long as it likes. The `listen` block of the configuration file changes
  them, and a backup download isn't cut while it moves
  ([listen](docs/configuration.md#listen),
  [#244](https://github.com/music-gang/nops/pull/244)).
- `config`: a request to Nomad and a poll of a repository have a deadline,
  30 seconds and 2 minutes by default, so a Nomad or a git server that never
  answers no longer blocks Nops. The `nomad` block, the `timeout` of a `repository`
  block and `-git-timeout` change them
  ([Nomad](docs/configuration.md#nomad),
  [repositories](docs/configuration.md#repositories),
  [#245](https://github.com/music-gang/nops/pull/245)).
- `web`: after 10 failed logins with a password in 15 minutes, a username is
  locked until the 15 minutes are up, even one that doesn't exist, and a flood
  of logins no longer saturates the CPU. The `auth "basic"` block changes both
  values ([local users](docs/dashboard.md#local-users),
  [#246](https://github.com/music-gang/nops/pull/246)).
- `config`: Nops serves the dashboard and the git webhook over HTTPS itself,
  with no proxy or behind one that trusts your certificate authority, from
  the `tls` block of `listen`. `SIGHUP` reloads the certificate and the key
  ([certificate and key](docs/configuration.md#certificate-and-key),
  [encrypting the dashboard](docs/running-nops.md#encrypting-the-dashboard),
  [#248](https://github.com/music-gang/nops/pull/248)).
- Nops logs a WARN at start when it serves passwords and tokens over plain
  HTTP to a host other than localhost
  ([#249](https://github.com/music-gang/nops/pull/249)).

### Fixes

- A GitLab webhook request with a body over the limit gets a 400, like the
  other forges, instead of a 202
  ([#247](https://github.com/music-gang/nops/pull/247)).

## v0.14.0

### Features

- `hooks`: a hook can be a `sysbatch` job, which runs once on every eligible
  node. A pre-hook can then pull the new image on all of them, as in the
  [pre-pull example](docs/hooks.md#pre-pull-on-every-node). A `sysbatch` hook
  that matches no node fails the run with "ran on no node"
  ([hook contract](docs/hooks.md#contract),
  [#230](https://github.com/music-gang/nops/pull/230)).

## v0.13.0

### Breaking changes

- `GET /api/deployments` and `GET /api/jobs` answer a page of 50 rows, with a
  `next_token` while more follow. A client that reads every row follows
  `next_token` until it's absent ([lists](docs/api.md#lists),
  [#222](https://github.com/music-gang/nops/pull/222)).

### Features

- `web`: page, search, and filter the lists of deployments and jobs. Activity,
  Jobs and a job's deployments show a page at a time, with a search box and
  filters by state, policy, and repository. The API and `nops deployments` and
  `nops jobs` take the same parameters ([API lists](docs/api.md#lists),
  [command-line lists](docs/cli.md#lists),
  [#222](https://github.com/music-gang/nops/pull/222)).

## v0.12.2

### Other changes

- Built with Go 1.27.3, with the dependencies updated
  ([#219](https://github.com/music-gang/nops/pull/219)).
- The image's base, `distroless/static-debian13`, moves to a newer digest
  ([#215](https://github.com/music-gang/nops/pull/215)).

## v0.12.1

### Fixes

- `engine`: register the next version with the file from git as its source
  ([#214](https://github.com/music-gang/nops/pull/214))

## v0.12.0

### Features

- `engine`: pass the commit to the job as the `nops_commit` variable
  ([#210](https://github.com/music-gang/nops/pull/210))
- limit the jobs a repository may declare
  ([#209](https://github.com/music-gang/nops/pull/209))

### Fixes

- `web`: check the next path before the redirect to the login
  ([#206](https://github.com/music-gang/nops/pull/206))

## v0.11.0

### Features

- `web`: link ACL policies from the token pages to a read-only view
  ([#198](https://github.com/music-gang/nops/pull/198))
- `web`: list the repositories on their own page
  ([#204](https://github.com/music-gang/nops/pull/204))
- read jobs from several git repositories
  ([#202](https://github.com/music-gang/nops/pull/202))

### Fixes

- `engine`: stop failing a health wait on a scale
  ([#199](https://github.com/music-gang/nops/pull/199))

## v0.10.1

### Fixes

- `engine`: stop reading a scale as an outside edit
  ([#195](https://github.com/music-gang/nops/pull/195))
- `nomadx`: stop deploying a new job with a scaling block twice
  ([#194](https://github.com/music-gang/nops/pull/194))

## v0.10.0

### Breaking changes

- `-metrics-token-file`, `NOPS_METRICS_TOKEN_FILE` and `NOPS_METRICS_TOKEN`
  are removed, and Nops refuses to start with them. With the ACL on, give
  Prometheus a token whose ACL policy has `capabilities = ["metrics"]`; with it
  off, `/metrics` is open
  ([#184](https://github.com/music-gang/nops/pull/184)).

### Features

- `metrics`: protect `/metrics` with the ACL instead of its own token
  ([#184](https://github.com/music-gang/nops/pull/184))
- `cli`: complete commands and flags in `bash` and `zsh`
  ([#186](https://github.com/music-gang/nops/pull/186))
- `metrics`: expose when each token expires
  ([#182](https://github.com/music-gang/nops/pull/182))
- mark the token in use in the list of tokens
  ([#176](https://github.com/music-gang/nops/pull/176))

### Fixes

- `engine`: fail a deployment whose job is removed from Nomad while applying
  ([#180](https://github.com/music-gang/nops/pull/180))

## v0.9.0

### Features

- `cli`: log in from the command line with `nops login`
  ([#163](https://github.com/music-gang/nops/pull/163))
- pause every job at once
  ([#172](https://github.com/music-gang/nops/pull/172))
- take a backup of the database on request
  ([#173](https://github.com/music-gang/nops/pull/173))

### Fixes

- `store`: refuse a database newer than the schema
  ([#171](https://github.com/music-gang/nops/pull/171))

## v0.8.0

### Breaking changes

- The upgrade deletes the existing API tokens: create new ones on the
  Administration page or with `nops acl token create`. Nops refuses to start
  with `-oidc-allowed-users` or `-oidc-allowed-groups`: limit who can log in at
  the identity provider, or use binding rules with `-acl`.

### Features

- add access control with ACL policies, tokens, and binding rules
- `cli`: generate a Nops secret from the command line
  ([#145](https://github.com/music-gang/nops/pull/145))

### Fixes

- `deps`: build with Go 1.27.2 and `golang.org/x/net` v0.60.0
  ([#162](https://github.com/music-gang/nops/pull/162))
- `release`: start a final release's notes from the last final release
  ([#160](https://github.com/music-gang/nops/pull/160))
- `web`: show error pages on boosted forms and links
  ([#158](https://github.com/music-gang/nops/pull/158))

## v0.7.0

### Breaking changes

- The server runs as `nops serve`: put `serve` before its flags
  (`nops -git-url ...` becomes `nops serve -git-url ...`). The image runs it
  with no arguments; a Nomad job that passes flags in `args` must start them
  with `serve` ([#126](https://github.com/music-gang/nops/pull/126)).

### Features

- `cli`: add a command-line client and run the server as `nops serve`
  ([#126](https://github.com/music-gang/nops/pull/126))
- `notify`: say who asked for a Deploy now in a notification
  ([#121](https://github.com/music-gang/nops/pull/121))
- `web`: add a JSON API with per-user tokens
  ([#124](https://github.com/music-gang/nops/pull/124))
- `web`: serve an OpenAPI description of the API
  ([#133](https://github.com/music-gang/nops/pull/133))

### Fixes

- `web`: send an htmx request without a session to the login
  ([#123](https://github.com/music-gang/nops/pull/123))

## v0.6.0

### Features

- `engine`: deploy a held job outside its sync window
  ([#116](https://github.com/music-gang/nops/issues/116),
  [#120](https://github.com/music-gang/nops/pull/120))
- `notify`: say what changed, who and where in a notification
  ([#114](https://github.com/music-gang/nops/pull/114))

## v0.5.0

### Features

- `engine`: retry a failed deployment from its page
  ([#111](https://github.com/music-gang/nops/pull/111))
- `metrics`: expose Prometheus metrics at `/metrics`
  ([#107](https://github.com/music-gang/nops/pull/107))

### Fixes

- `engine`: show a promotion from the dashboard at once
  ([#108](https://github.com/music-gang/nops/pull/108))
- `hooks`: fail a refused hook dispatch with Nomad's answer
  ([#110](https://github.com/music-gang/nops/pull/110))
- `nomadx`: parse a job in a managed namespace
  ([#103](https://github.com/music-gang/nops/pull/103))

## v0.4.0

### Features

- `engine`: pause a job from the dashboard
  ([#88](https://github.com/music-gang/nops/pull/88))
- `engine`: sync windows for automatic deployments
  ([#89](https://github.com/music-gang/nops/pull/89))
- `web`: link jobs and deployments to the Nomad UI
  ([#85](https://github.com/music-gang/nops/pull/85))
- `web`: show a job's Nomad health and promote canaries
  ([#84](https://github.com/music-gang/nops/pull/84))

### Fixes

- `engine`: keep a held job's block visible
  ([#90](https://github.com/music-gang/nops/pull/90))
- `engine`: wait for a canary promotion without failing the deployment
  ([#83](https://github.com/music-gang/nops/pull/83))

## v0.3.0

### Features

- `web`: add the logo and the icons of the browser tab and the home screen
  ([#68](https://github.com/music-gang/nops/pull/68))

## v0.2.2

### Fixes

- `engine`: create a deployment in the state it waits in
  ([#61](https://github.com/music-gang/nops/pull/61))
- `engine`: log `deployment_id` once on an apply transition
  ([#64](https://github.com/music-gang/nops/pull/64))
- `engine`: refuse to approve a job that is not in git
  ([#62](https://github.com/music-gang/nops/pull/62))

## v0.2.1

### Fixes

- `engine`: a file that fails to parse is not read as a removal
  ([#53](https://github.com/music-gang/nops/pull/53))
- `engine`: a target that never has an allocation is healthy once registered
  ([#57](https://github.com/music-gang/nops/pull/57))
- `engine`: do not remember a failed parse
  ([#54](https://github.com/music-gang/nops/pull/54))
- `engine`: log a failed deployment at ERROR
  ([#55](https://github.com/music-gang/nops/pull/55))
- `engine`: never advance a detected deployment under approval
  ([#52](https://github.com/music-gang/nops/pull/52))

## v0.2.0

### Features

- `notify`: opt-in notification when a deployment completes
  ([#49](https://github.com/music-gang/nops/pull/49))
- `release`: interactive script to cut a release
  ([#50](https://github.com/music-gang/nops/pull/50))
- `web`: serve the dashboard under a sub path
  ([#47](https://github.com/music-gang/nops/pull/47))
- `web`: show recently completed deployments on the Overview
  ([#48](https://github.com/music-gang/nops/pull/48))

## v0.1.0

### Features

- `config`: add flags and environment variables with validation
  ([#8](https://github.com/music-gang/nops/pull/8))
- `config`: default `-public-url` to the local listen address
  ([#23](https://github.com/music-gang/nops/pull/23))
- `config`, `notify`: notification adapters and plain environment variable
  secrets ([#10](https://github.com/music-gang/nops/pull/10))
- `engine`: apply deployments from approval to completed
  ([#14](https://github.com/music-gang/nops/pull/14))
- `engine`: detect drift and create deployments
  ([#13](https://github.com/music-gang/nops/pull/13))
- `engine`: manage several Nomad namespaces from one instance
  ([#40](https://github.com/music-gang/nops/pull/40))
- `engine`: resume interrupted deployments after a restart
  ([#16](https://github.com/music-gang/nops/pull/16))
- `engine`, `store`, `gitwatch`, `web`: data and actions for the redesigned
  dashboard ([#27](https://github.com/music-gang/nops/pull/27))
- `engine`, `store`, `nomadx`, `web`: freeze hooks with the deployment and
  register them as revisions ([#33](https://github.com/music-gang/nops/pull/33))
- `engine`, `store`, `web`: report jobs removed from git that still run in Nomad
  ([#32](https://github.com/music-gang/nops/pull/32))
- `gitwatch`: add the in-memory git watcher
  ([#12](https://github.com/music-gang/nops/pull/12))
- `hooks`: add hook runner with dispatch, wait, and timeout
  ([#3](https://github.com/music-gang/nops/pull/3))
- `meta`, `store`, `hooks`, `engine`, `web`: run several hooks per phase, with
  the timeout on the hook ([#34](https://github.com/music-gang/nops/pull/34))
- `nomadx`: add Nomad client wrapper with CAS-only register
- `redact`: redact secrets from the plan diff
  ([#9](https://github.com/music-gang/nops/pull/9))
- `release`: publish a versioned image and binary on a `vX.Y.Z` tag
  ([#42](https://github.com/music-gang/nops/pull/42))
- `web`: add OIDC login for the dashboard
  ([#17](https://github.com/music-gang/nops/pull/17))
- `web`: dashboard pages and git webhook
  ([#18](https://github.com/music-gang/nops/pull/18))
- `web`: local users as a second login backend
  ([#19](https://github.com/music-gang/nops/pull/19))
- `web`: poll Overview, Jobs, Job, and Activity for live updates
  ([#36](https://github.com/music-gang/nops/pull/36))
- `web`: redesign the dashboard around what an operator does with it
  ([#28](https://github.com/music-gang/nops/pull/28))
- `wiring`: `cmd/nops` entrypoint
  ([#20](https://github.com/music-gang/nops/pull/20))

### Fixes

- `engine`: ask for a detection cycle when a deployment ends
  ([#35](https://github.com/music-gang/nops/pull/35))
- `engine`: fail a deployment whose register keeps failing past the apply
  timeout ([#41](https://github.com/music-gang/nops/pull/41))
- `web`: refuse control characters in the post-login redirect
  ([#26](https://github.com/music-gang/nops/pull/26))
- `web`: version the static files so a changed style sheet is downloaded
  ([#30](https://github.com/music-gang/nops/pull/30))
