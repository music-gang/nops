# Development and testing

How to change Nops: tests, docs, the flow of a change, releases, and Go
conventions.

## What needs which tests

| Area | Tests |
|---|---|
| `internal/meta` | Table-driven unit tests: valid and invalid values, unknown keys, defaults. |
| `internal/acl` | Table-driven unit tests: valid and invalid rules and selectors, the most specific rule, deny, and which binding rules match. |
| `internal/engine` | Unit tests for every transition, for crash recovery, and for CAS conflicts. They use a fake Nomad and an injected clock. Each invariant has an adversarial test in `invariants_test.go`. |
| `internal/nomadx` | Unit tests against an `httptest` stub, plus integration tests. |
| `internal/store` | Tests against real SQLite in `t.TempDir()`. |
| `internal/hooks` | Unit tests with a fake Nomad and real SQLite, plus integration tests. |
| `internal/redact` | Unit tests on hand-built and real plan diffs: no secret reaches the database or the HTML. |
| `internal/secret` | Unit tests on the format and the randomness of a secret. |
| `internal/metrics` | Every metric against fakes. |
| `internal/notify` | `httptest` receivers for every adapter and every failure. |
| `internal/gitwatch` | Tests against a local bare repository. |
| `internal/web` | `httptest` for every page and state, and the login against a fake OIDC provider. |
| `internal/cli` | `httptest` stubs of the API for every command, plus an integration test against the real server. |
| `cmd/nops` | Covered by the integration smoke test. |
| The docs | `go test ./...` checks the option and meta key tables against the code, and the test names and links in the pages. |
| `scripts/release.sh` | `scripts/release_test.sh` and `shellcheck`. |
| `scripts/dev.sh` | `scripts/dev_test.sh` and `shellcheck`. |

A behaviour that depends on Nomad itself gets an integration test.

## Integration

Integration tests live in `tests/integration/` behind the `integration` build
tag. They run against `nomad agent -dev` with ACLs, using
`NOPS_TEST_NOMAD_ADDR` and `NOPS_TEST_NOMAD_TOKEN`; without the address they
skip. The end-to-end tests (`e2e_*_test.go`) build the real binary and run it
with [the documented Nomad token](running-nops.md#the-nomad-token), so a
missing capability fails CI. Hooks use `raw_exec` jobs, so the agent must run
on the same host as the tests.

### Nomad version

CI runs the integration tests once for each Nomad version in the matrix of
`.github/workflows/ci.yml`: the latest patch of the two most recent Nomad
minor releases. The README names the same versions, and a test fails if they
differ. A new patch replaces the entry of its minor release. A new minor
release gets an entry when it comes out. The oldest leaves the matrix in the
next minor release of Nops, with a `BREAKING CHANGE:` footer.

## Coverage

At least 80% on `engine`, `store`, `meta` and `hooks`. No target on `web` and
`cmd`.

## Writing docs

The docs follow common open source practice:

- **Structure:** [Diátaxis](https://diataxis.fr). Each page is a tutorial, a
  how-to guide, reference or explanation, and holds only that kind of content.
  The [index](README.md) groups pages the same way.
- **Style:** the [Google developer documentation style guide](https://developers.google.com/style).
  Vale checks it in CI ([commands](#commands)).
- **Content:** what a reader needs to use or change Nops. Leave out what the
  code already answers. State each fact on one page and link to it from the
  others.
- **Commits, issues and pull requests** follow
  [Conventional Commits](#commit-messages) and the repository's templates,
  and say what changes and why.

## Doc audit

Before a release, check the claims of the pages changed since the last tag
against the code and its tests. Report each claim that doesn't hold as *doc
wrong*, *code wrong?*, *untested*, or *unclear*. The maintainer decides the
fixes: doc fixes in one pull request, each behaviour fix in its own with a
failing test first.

## Security and operations audit

Before a minor or major release, review what changed since the last one, its
patches included, for how it can be attacked and how it fails. The first audit,
before `v1`, covers everything. Check against:

- **Security:** the [OWASP ASVS 5.0](https://owasp.org/www-project-application-security-verification-standard/),
  level 2 for the chapters that apply and level 3 for V8 Authorization and
  V16 Security Logging. V17 WebRTC doesn't apply.
- **Operations:** what Nops does when Nomad, git, SQLite, the OIDC provider
  or the notification webhook refuses, hangs, fails or denies; a backup and a
  restore, also in the middle of a deployment; whether the logs alone
  reconstruct a deployment; a `kill -9` in each state.

Report each finding as *vulnerable*, *fragile*, *unguarded* (right today, but
nothing keeps it so) or *to verify*. The maintainer decides the fixes, each
behaviour fix in its own pull request with a failing test first. A finding
closes with the test or lint rule that rules out its whole category, not only
the one case.

The deliberate decisions are the
[scope notes of `SECURITY.md`](../SECURITY.md#scope-notes): an audit doesn't
report them again, but checks that each still holds.

## When a piece of work is "done"

1. `go build`, `go vet`, `staticcheck`, gosec, `go test -race` and Vale pass.
2. Changes to `engine`, `hooks` or `nomadx` pass the integration tests.
3. Every behaviour change has a test.
4. The docs and `examples/` match the change.

## What to update for each change

| Change | Update |
|---|---|
| Meta key | `internal/meta` and `meta-keys.md` |
| Option or flag | `internal/config` and `configuration.md` |
| Policy behaviour | `policies.md` |
| Hook contract | `hooks.md` and `examples/` |
| State, transition, schema, recovery | `deployment-lifecycle.md` |
| Detection or apply | `architecture.md` |
| Dashboard page or login | `dashboard.md` |
| Logs or notifications | `logs-and-notifications.md` |
| Metric | `metrics.md` |
| Running on a cluster | `running-nops.md` |
| First steps | `getting-started.md` |
| Term | `glossary.md` |
| Invariant | `philosophy.md` |
| Doc page | `nav` in `mkdocs.yml` |
| Build or release | [Releasing](#releasing) |
| Nomad version | `ci.yml` and the README |

## Commands

```sh
go test -race -cover ./...
go tool staticcheck -tags integration ./...
go run github.com/securego/gosec/v2/cmd/gosec@v2.30.0 -conf .github/gosec.json -exclude=G101 -nosec-require-rules -nosec-require-justification ./...
vale sync && vale docs README.md CONTRIBUTING.md CHANGELOG.md internal/web/templates

# the docs site, previewed on http://127.0.0.1:8000
pip install -r scripts/site/requirements.txt
python3 scripts/site/stage.py   # again after each change to a page
zensical serve

# Nomad and Nops on this machine: the dashboard on http://127.0.0.1:8080,
# login admin/admin; Ctrl-C stops both
scripts/dev.sh

# integration: a dev agent with ACLs, in another terminal
printf 'acl {\n  enabled = true\n}\n' > agent.hcl
nomad agent -dev -config=agent.hcl &
export NOPS_TEST_NOMAD_ADDR=http://127.0.0.1:4646
export NOPS_TEST_NOMAD_TOKEN=$(curl -s -X POST $NOPS_TEST_NOMAD_ADDR/v1/acl/bootstrap | jq -r .SecretID)
go test -tags integration -race -count=1 ./tests/integration/...
```

## Workflow and CI

1. Pick an open issue with no branch or pull request. Settle open design
   questions in the issue first.
2. Branch from `main` as `type/short-description`.
3. Make the change with its tests and docs.
4. Open a pull request titled `type(scope): subject`. Fill in the template with
   *What changes*, *Why*, and *Notes* for open questions, and add `Closes #N`.
5. After review, push new commits. Don't amend or force-push.
6. The maintainer squash-merges and writes the final commit message.

`main` requires a pull request with these checks green:

| Check | Runs |
|---|---|
| `test` | `gofmt`, `go mod tidy`, build, `go vet`, `go test -race` |
| `lint` | `staticcheck`, gosec, `shellcheck`, the script tests, `goreleaser check`, Vale, the docs site build |
| `integration` | The integration tests against a Nomad dev agent |
| `pr-title` | The pull request title is a Conventional Commit |

`govulncheck`, CodeQL, secret scanning, and Dependabot also run. Actions are
pinned to full commit SHAs.

Issues use the forms in `.github/ISSUE_TEMPLATE/`: a plain title, the type
(`Bug`, `Feature` or `Task`), and a label for each area it touches.

## Releasing

A release is a signed `vX.Y.Z` tag: a minor or major release on `main`, a
patch on the release branch `release/X.Y.x`. Before `v1`, a minor release
may break things and a patch never does.

1. Make sure `main` is green and the [doc audit](#doc-audit) is done, and for
   a minor or major release the
   [security and operations audit](#security-and-operations-audit).
2. In a pull request, write the release's section of
   [the changelog](../CHANGELOG.md) and, for a minor or major release, move
   the image tag in [running-nops.md](running-nops.md) to the new `X.Y`. The
   script refuses to tag a final release without them, or without
   *Breaking changes* in the section when a commit breaks something. The
   section is headed `## vX.Y.Z`, with `### Breaking changes` first, then
   `### Upgrade notes`, `### Features`, `### Fixes`, and `### Other changes`,
   each only when it has an item. A breaking change says what breaks and
   what to do; *Upgrade notes* hold the numbered steps of an upgrade that
   takes several. Each item says what changes for someone running Nops,
   with its pull request.
3. Run `scripts/release.sh`. It takes the version from the first section of
   the changelog and shows the section. Once you confirm, it signs and pushes
   the tag. `--dry-run` only shows what it would tag.
4. For a patch, the script makes `release/X.Y.x` from the last tag, or
   updates it, lists the commits since then with the fixes picked,
   cherry-picks the ones you confirm with the release's section of the
   changelog, and pushes the branch. Run it again once CI on the branch is
   green to sign the tag there. A cherry-pick that conflicts stops it,
   naming the commit. The branch is never merged into `main`: every fix
   lands on `main` first.
5. Ship risky changes as a release candidate first: `scripts/release.sh --rc`
   tags the next `vX.Y.Z-rc.N` of the section's version.
6. Check the result:
   `docker run --rm ghcr.io/music-gang/nops:0.2.0 -version`.
7. Never move or delete a tag: fix forward with a patch release.

The `release` workflow builds the binary and the image with goreleaser and
publishes them to the GitHub release and `ghcr.io/music-gang/nops`. A final
release's notes are its section of the changelog, with a link to its
commits, and it publishes the docs site. A release candidate's notes are the
commit subjects, with *Breaking changes* on top, made from the
`BREAKING CHANGE:` footers. Image tags for `vX.Y.Z`
are `X.Y.Z`, `X.Y` and `latest`. The image is distroless with the binary
only. The version comes from the tag, set at build time with
`-ldflags -X github.com/music-gang/nops/internal/version.version=<tag>`.

Bump by hand: goreleaser in `release.yml` and `ci.yml`, gosec in `ci.yml` and
the [commands](#commands), Vale in `ci.yml`, `govulncheck` in `vuln.yml`, and
the Debian release of the base image.

## Commit messages

[Conventional Commits](https://www.conventionalcommits.org/) in the Angular
style:

```
<type>(<scope>): <subject>

<body: what changed and why>

<footer: BREAKING CHANGE, issue references, Co-Authored-By>
```

- **Types:** `feat`, `fix`, `docs`, `style`, `refactor`, `perf`, `test`,
  `build`, `ci`, `chore`, `revert`.
- **Subject:** imperative, lowercase, no trailing period, 72 characters at
  most. The release notes start from it, so write it for someone running
  Nops.
- **Body:** wrapped at 72 characters, plain text. Say what changed and why.
- **Breaking change:** `!` after the scope and a `BREAKING CHANGE:` footer
  that says what changed and what to do. The release's
  *Breaking changes* start from it.

## The dashboard's code

Pages are `html/template` with plain CSS and [htmx](https://htmx.org), vendored
under `/static`. Every action works as a plain form without JavaScript. The
look follows [GitHub's Primer](https://primer.style): light and dark themes,
one item per line. Deployment states use one color each: pending amber,
running blue, completed green, failed red, and rejected or superseded grey.
Static files are linked with a content hash, so a browser never mixes old and
new versions.

Requests that change state refuse cross-origin requests
(`http.CrossOriginProtection`) on top of `SameSite=Lax` cookies.

## Terms used in the code

The words of [the glossary](glossary.md), plus:

| Term | Meaning |
|---|---|
| **Nops** / **`nops`** | **Nops** is the product; **`nops`** in code font is the binary, image, module, or a name in code. |
| **store** | `internal/store`. |
| **engine** | `internal/engine`. Its loops are **detection** (also called the **reconciler**) and **apply**. |
| **runner** | `hooks.Runner`: runs one hook run to the end. |
| **sentinel error** | An exported `Err...` value checked with `errors.Is`. |
| **fake / stub** | A fake is an in-memory stand-in; a stub is an `httptest` server with canned answers. |
| **in flight** | An issue with a branch or an open pull request. |
| **decision log** | [`archive/decisions.md`](archive/decisions.md): decisions up to v0.4.0, no longer updated. |

## Go conventions

- English everywhere: code, comments, docs, commits.
- `gofmt`, `go vet`, `staticcheck` and gosec. A `#nosec` names its rule and
  why, at the end of the line it excuses.
- Short, singular package names. No `util` or `common`.
- `context.Context` first in every function that does I/O.
- Every state change goes through `Store.Transition`.
- Wrap errors with context: `fmt.Errorf("dispatch hook %s: %w", id, err)`.
  Export sentinels only when callers need them.
- Consumers define small interfaces.
- No `init()` with side effects, no global state; inject time.
- Log with `log/slog`.
- Every option is in the configuration file, never in an environment
  variable; every interval and timeout is configurable.
- Prefer an established package to writing a new library.
