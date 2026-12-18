# Changelog

All notable changes to papurika are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

**papurika is pre-1.0.** While the major version is `0`, the Go API (packages
`papurika`, `config` and `state`) and the CLI surface may change in any minor
release.
Breaking changes are always called out under **Changed** / **Removed** with a
migration note. The `papurika.dev/result/v1` JSON output schema is versioned
separately and is intended to stay stable for scripts.

## [Unreleased]

<!--
Add entries here as you go, under these headings (drop the ones you don't use):

### Added       — new features
### Changed     — changes in existing behavior (call out anything breaking)
### Deprecated  — soon-to-be-removed features
### Removed     — removed features
### Fixed       — bug fixes
### Security    — vulnerability fixes
-->

## [0.7.0] - 2026-12-18

Stops reporting working minions as dead. On a loaded master, papurika's
2-second liveness check timed out on minions that were still running the job,
and settled them as non-responders that then finished with retcode 0. The
check now works the way salt's own CLI does -- asynchronously, on salt's own
`timeout` and `gather_job_timeout` -- needs two failed checks before it settles
a minion, and says *why* it settled one (`cause`). A check that cannot be run
is no longer taken as evidence: papurika says it cannot tell, rather than
guess.

Around that: `Watch` covers every jid it is given, `kill` stops publishing to
the whole fleet, client-side batching stops dropping minions from the result,
a bad runner call is a failure, and a user without `@jobs` no longer logs in
again on every poll.

Minor, with breaking changes to the Go API and CLI behaviour (pre-1.0): see the
migration notes under **Changed**. The `papurika.dev/result/v1` schema gains one
optional field, `cause`; nothing in it is renamed or removed.

### Changed

- **A minion is reported as not responding only on evidence, and on the
  master's own terms.** papurika asks quiet minions whether they are still
  running the job (`saltutil.find_job`). That check was a synchronous call
  hard-limited to 2 seconds; a single missed answer settled a minion as
  `noresponse`, and a check that *failed* settled every pending minion. On a
  loaded production master (load 25, `timeout: 60`) this reported minions as
  non-responders that went on to finish with retcode 0. Now:
  - the check is sent asynchronously and its answers are read off the event
    bus, waiting `gather_job_timeout` for them (salt's default 10s), after
    `timeout` of quiet (5s) -- the same two settings, with the same meanings,
    as salt's own CLI;
  - a minion is settled only after failing **two consecutive** checks. A dead
    minion is therefore reported after roughly 2 x (5s + 10s) with the
    defaults, where it used to take ~19s (15s of quiet plus a ~4s check);
  - a check that cannot be run is not evidence. Twice in a row (or refused
    outright), and the run stops with the new reason `liveness_unavailable`
    and an error that wraps the cause; the minions stay `pending` and the
    result still names the jid.

  **Migration:** `WithSaltTimeout` / `WithGatherTimeout` (`--salt-timeout` /
  `--gather-timeout`) now mean salt's `timeout` and `gather_job_timeout`:
  the quiet period before a check, and how long a check waits for answers.
  `WithGatherTimeout` used to be the quiet period between checks. If your
  master raises its timeouts, set the same values: client-wide with the new
  `WithLivenessTimeouts`, or in the profile as `salt_timeout` /
  `gather_job_timeout`. Or opt in to reading them from the master with
  `WithMasterLivenessTimeouts` / `master_timeouts = true` / `--master-timeouts`.
  Reading them needs the wheel client, so the opt-in is strict: if they cannot
  be read, the command fails before it submits anything, rather than fall back
  to defaults that would make the same command behave differently per user.
  `papurika server` now warns when papurika's timings are shorter than the
  master's.
- **`Result.NonResponders()` no longer includes pending minions.** It lists the
  minions papurika concluded will not return. The new `Result.Pending()` lists
  those with no outcome yet -- after a deadline, the ones that may still be
  running the job. **Migration:** if you relied on the old union, use
  `append(res.NonResponders(), res.Pending()...)`.
- **`Watch` watches every jid at once and returns an entry for each.** It used
  to watch them one after another and return at the first jid to hit the
  deadline, so later jids were missing from the map and one slow jid used up
  the time for the rest. Each entry's `Reason` now says how its watch ended.
- **`Client.Kill` sends `saltutil.kill_job` only to the job's pending
  minions**, as an async list-targeted job, instead of a synchronous publish to
  `*`. It looks the job up first, and returns an error rather than guessing a
  target if it cannot. `WithKillOnCancel` likewise kills only the pending
  minions, fire-and-forget, under its own 10s bound: a Ctrl-C on a one-host job
  no longer publishes to the whole fleet, or holds the CLI for the master's
  full gather time. `Kill` gains optional `RunOption`s.
- **`ExecAsync` accepts the commands `Runner()` and `Wheel()` build**, running
  them as `runner_async` / `wheel_async`, instead of rejecting them with
  `ErrUnsupported`.
- **A runner called with invalid arguments is a failed command.** salt returns
  its usage text with `success: true`. The new `CommandResult.OK()` treats that
  (and `success: false`) as a failure, and the v1 `outcome` and the CLI exit
  code follow it: `outcome: failed`, exit 1. `Success` still says exactly what
  salt said.
- **The config search follows the XDG spec:** `~/.config/papurika/config.toml`
  is read only when `XDG_CONFIG_HOME` is unset. The legacy `~/.papurika.toml` is
  still read; use `--config` to isolate completely.

### Added

- **`MinionResult.Cause`, and `cause` in the v1 schema and NDJSON `minion`
  lines**, saying why a minion is `noresponse`: `missing` (absent when the job
  was published), `unreachable` (did not answer two checks), `lost` (up, but
  not running the job and no return recorded -- whether it ran is unknown), or
  `not_sent` (client-side batching never sent it the job). Pretty output says
  it in words. A new optional field: existing v1 consumers are unaffected.
- `Result.Minion(id)` for one minion's outcome, `Result.Pending()`,
  `CommandResult.OK()`, `WithLivenessTimeouts`, `WithMasterLivenessTimeouts`,
  `DefaultSaltTimeout` / `DefaultGatherJobTimeout`, and the reason
  `ReasonLivenessUnavailable`.
- Research captures `27` (the async check, async `kill_job`) and `28` (what an
  eauth user without `@jobs` can do), and the production write-up in
  `research/minion-status-and-liveness.md` §7.

### Fixed

- **Client-side batching no longer drops minions from the result.** A minion
  that did not answer the discovery ping was left out entirely, so a caller
  counting failures saw a smaller fleet rather than failed hosts; it is now
  `noresponse` with cause `not_sent`. A chunk whose submit failed vanished too,
  and its error was swallowed: its minions are now kept (`not_sent`, or
  `pending` under that chunk's jid if it may have landed), and the error is
  returned.
- **`Watch(…, WatchJobDone)` waited for every minion** unless the first
  snapshot already had a return; it now stops at the first return that
  arrives while watching.
- **A user without `@jobs` no longer triggers a fresh login on every job
  poll.** salt refuses `GET /jobs` to such a user with a 401 worded
  `Authentication failure of type "token" occurred for user <name>` -- a
  permission refusal, but papurika read it as an expired token and logged in
  again (a PAM authentication on the master) each time: 5 logins in one
  verified run. It is now `ErrAuthDenied` with no re-login. And if a token
  minted moments ago is refused in words papurika does not recognise, that is
  reported as a denial too, rather than looping.
- **A failed submit's result names the jid when the job may exist**, so `Run`
  never returns an error that mentions a jid without carrying it.
- **`Run` and `ExecAsync` now honour the caller's deadline while the shared
  event stream is opening.** The stream is opened with a context detached from
  the caller's, so that one job finishing cannot close it under the others --
  but the login and `GET /events` that open it ran under that detached context
  too. Against a master that accepts connections and never answers (a silently
  dropped route), the first job therefore waited out the HTTP timeout and
  every retry instead of failing at its deadline. The open is now cancelled
  when the caller's context ends, after which the job falls back to polling
  as it does when the stream is unavailable; once open, the stream still
  outlives the job that opened it.

  The same held for every *other* job started while the first was opening
  the stream: they waited for it under a lock, with no deadline of their
  own. Opening is now single-flight -- one caller opens, the rest wait under
  their own contexts; if the opener gives up, a waiting caller takes the open
  over, and if the open fails, every waiter falls back to polling at once.

## [0.6.0] - 2026-12-07

Answers two questions papurika could already have answered and didn't: *what
did this job actually run?* and *what is a fleet-wide gather going to cost me
on this master?* Both were cases of papurika holding the information and
throwing it away — salt returns a job's arguments, target and user on
`GET /jobs/<jid>`, and the master will report its own `timeout` and
`gather_job_timeout` through the wheel client.

The same theme produced a correction: the docs and `--help` had been quoting
"~15s" as the cost of a gather, which is only true of a master running salt's
defaults. A production master measured ~72s. Nothing quotes a number as fact
any more.

Also fixes pkg.go.dev, which was refusing to render the package documentation
because the root `LICENSE` pointer file could not be classified.

### Added

- **`papurika job <jid>` now shows what was actually run.** salt records the
  arguments, target, user and start time of every job and returns them on
  `GET /jobs/<jid>`; papurika decoded them and then discarded them, so a job
  could be reported as `cmd.run` with no way to see *which* command — the first
  thing anyone wants from a jid they do not recognize. The pretty output now
  renders the call (`cmd.run 'systemctl restart nginx'`) and a dim
  `user … · target … · started …` line beneath it.

  **Schema (additive, v1):** `arguments`, `target`, `tgt_type`, `user` and
  `start_time` on a command, and `papurika.CommandResult.Meta` in the library.
  All are present only for a job read from the master's cache (`job`, `watch`);
  a live `run` leaves them unset rather than synthesizing a record salt never
  sent.

- **`papurika server` now reports what a fleet-wide gather costs**, reading
  the master's `timeout` and `gather_job_timeout` and showing their sum:
  `gather:  timeout 5s + gather_job_timeout 10s = 15s per non-answering
  minion on a fleet-wide gather`. That sum is the number everyone assumes is
  15s and often is not, so being able to ask is better than guessing.

  Best-effort: it needs `wheel config.values`, so a disabled or denied wheel
  client leaves `timeout`/`gather_job_timeout` absent with `timeout_error`
  explaining why, and the rest of the report is unaffected. `config.values`
  returns the master's *entire* configuration — which can include
  `cluster_secret` and `cluster_key_pass` — so papurika extracts the two
  integers and discards the rest: nothing else is stored on `ServerInfo`,
  rendered, or logged. Ask for the full config explicitly with
  `papurika wheel config.values` if you want it.

  Library: `papurika.ServerInfo.Timeout`, `.GatherJobTimeout`, `.TimeoutErr`.

### Changed

- **Stopped quoting "~15s" as the cost of a fleet-wide gather.** The cost is
  the *master's* `timeout` + `gather_job_timeout`; 15s is merely what salt's
  defaults add up to, and it had leaked into the `jobs --active` warning, its
  `--help`, several library doc comments and the design docs because every
  local harness runs those defaults. A production master measured **~72s** for
  the same call — and being told "~15s" while waiting 72s reads as a broken
  tool rather than a slow master. All of that text now names the formula, and
  any number it quotes is attributed to salt's defaults. A test keeps it that
  way. The `--help` also now says what the levers are: `--timeout` bounds how
  long papurika waits, and deleting a stale accepted key removes the cost at
  source.

- **Renamed the root `LICENSE` pointer file to `COPYRIGHT`** so pkg.go.dev will
  render the package documentation. The licensing itself is unchanged —
  `MIT OR Apache-2.0`, with the full texts in `LICENSE-MIT` and
  `LICENSE-APACHE` as before. pkg.go.dev runs `github.com/google/licensecheck`
  over every license-named file at the module root, treats any file whose
  matched coverage is under **75%** as `UNKNOWN`, and then requires *every*
  such file to be redistributable. Our `LICENSE` was a pointer to the other two
  plus the contribution clause; it scored **8.7%**, classified as `UNKNOWN`,
  and sank the whole module into "Documentation not displayed due to license
  restrictions" even though `LICENSE-MIT` and `LICENSE-APACHE` scan at 98.8%
  and 100%. `COPYRIGHT` is not in pkg.go.dev's recognized-filename list, so it
  is skipped and the two real license files are what get classified. The
  release tarballs and deb/rpm ship `COPYRIGHT` in place of `LICENSE`.

## [0.5.0] - 2026-10-23

Hardens the never-lose-a-jid guarantee and turns the JSON output into a real,
importable contract. Most of this came out of an external review of 0.4.0,
which found the guarantee broken in four places: SIGTERM produced no output at
all, a timeout mid-request exited 69 instead of 124, `papurika job` reported a
still-running job as failed, and `--output json` wrote zero bytes on a failure.

**Breaking:** `--batch` and `JobSpec.Batch` now batch **client-side**, because
salt's server-side batching returns no jid at all — `--batch 10` silently
discarded the one thing papurika exists to keep. Opt back in with
`--batch-mode server` / `WithServerBatch()`; `WithClientBatch` is removed, and
the low-level subcommands no longer take the batching flags.

Also new: the public `schema` package and `papurika schema`, which print a
JSON Schema for papurika's own output, so an installed binary describes itself.

### Added

- **`papurika jobs --active`** — list only jobs running right now (runner
  `jobs.active`), with the minions still working and their pids. The job cache
  that plain `jobs` lists holds finished jobs too, so "what is running" was not
  answerable from it. The design documented this flag; it was never built.
- **`papurika.Client.ActiveJobs`** — the library equivalent, folding salt's
  `Running: [{"m2": 19816}, {"m1": 19815}]` list-of-single-key-maps into a
  `map[string]int` of minion to pid.
- **`papurika.Client.ExecAsync`** — run a master-side command (`runner_async` /
  `wheel_async`) and gather its return off the event bus, with a `/jobs/<jid>`
  poll as backstop, instead of holding a synchronous connection open. Returns
  the same `*Result` sync `Exec` does. `jobs --active` now uses it, so a
  fleet-wide runner no longer pins a cherrypy worker for the duration.
- **`papurika server`** / **`papurika.Client.ServerInfo`** — report which
  salt-api the current profile points at: netapi module (rest_cherrypy vs
  rest_tornado), the master's salt version, and the netapi client types it has
  enabled. Behavior differs enough between salt versions and between the two
  modules that this is worth checking directly, especially across masters that
  are not all on the same release. Everything but the version comes from an
  unauthenticated request, so it works before credentials exist.
- **`papurika.JobError`** — an error carrying the jid of the job it concerns,
  for methods whose success type (a map, a slice) has nowhere to put one. The
  jid is included in `Error()`, so even a caller that only prints the error
  keeps it.
- **`papurika.RunnerFailed`** — detects salt's invalid-arguments runner return,
  which cannot be detected from `success`: a runner called with missing
  arguments reports `success: true` and puts the usage text in its return
  value.
- **`schema` package** (`github.com/cstrahan/papurika/schema`) — the
  `papurika.dev/result/v1` output document, now importable. A Go consumer can
  unmarshal papurika's own `--output json` without hand-writing the types:
  `schema.Result`, `Summary`, `Command`, `Minion` and `Error` (which implements
  `error`), plus `schema.Version` and string constants for every status,
  outcome and error kind. `schema.Minion.OK()` is the documented per-minion ok
  rule (`responded` with a zero *or absent* retcode), so nobody has to
  reimplement the half that is easy to get wrong.

  The document previously lived as unexported structs inside the CLI binary:
  not importable, with the version string duplicated per emit site, and guarded
  by nothing but code review. `schema.FromResult` is now the only thing that
  builds one, and a test pins the exact JSON field set — adding a field is a
  reviewable diff, renaming or removing one fails. No output changed: the
  rendered bytes are identical before and after, verified across json/yaml/
  ndjson for normal, failing, no-match, runner, error and batched runs.

  Note NDJSON is **not** this schema. It is a separate streaming shape that
  embeds `schema.Summary` in its trailing line and is versioned only by the CLI.
- **`papurika schema`** — print the JSON Schema (draft 2020-12) describing
  `papurika.dev/result/v1`. No network and no credentials, like `papurika
  profiles`, so an installed binary describes its own output and a consumer
  validates against what that binary actually emits. `--output yaml` renders
  it as YAML.

  It is generated from the same descriptor that pins the field set, which the
  tests cross-check against the Go structs in both directions; the rendered
  schema is committed at `schema/testdata/result-v1.schema.json` and compared
  on every test run (`go test ./schema -update` to regenerate), so a contract
  change is a reviewable diff. Verified: every output shape papurika produces
  — exec, failing exec, highstate, runner, wheel, no-match, client- and
  server-batched, grains, a pending job, and both error envelopes — validates
  against it with a real Draft 2020-12 implementation.

  The schema is permissive in the two ways v1 is: `additionalProperties` is
  unconstrained, and the `status`/`outcome`/`error.kind` vocabularies appear
  as `examples` rather than `enum`, so a document from a newer papurika still
  validates against an older copy of the schema. (NDJSON is a different,
  streaming shape and is not described.)
- **`papurika jobs --limit N` and `--since DUR|TIME`** — bound a listing that is
  otherwise the master's *entire* job cache. Both are **opt-in**: the default
  is still to list everything, because a default cap would silently answer a
  narrower question than the one asked. Anything either flag drops is reported
  on stderr rather than silently omitted, since a truncated listing otherwise
  reads as "there are no more jobs". Both filter client-side: `GET /jobs` takes
  no query parameters, and the `jobs.list_jobs` runner applies `start_time`
  only after materializing the whole cache — and skips the filter entirely,
  logging only on the master, when python-dateutil is missing there. `--since`
  compares the jid's fixed-width UTC timestamp prefix, which is how salt mints
  them.

  `--since` accepts **either** a duration back from now (`2h`, `90m`) **or** an
  absolute ISO 8601 instant (`2026-10-23`, `2026-10-23T14:30`,
  `2026-10-23T14:30:00Z`, `2026-10-23T14:30:00+02:00`). A timestamp with **no
  zone is read as UTC**, matching what salt mints jids in and what the
  `StartTime` column prints, so a timestamp copied out of the listing means
  what it looks like; the stderr report echoes the resolved UTC cutoff either
  way. A negative duration is rejected rather than silently hiding every job.
- **`error` object in the `papurika.dev/result/v1` schema** — `{kind, message}`,
  present whenever a run ended in a request-level failure. `kind` is a stable
  vocabulary (`timeout`, `interrupted`, `auth_failure`, `auth_denied`,
  `malformed`, `server_error`, `job_not_found`, `not_found`, `unsupported`,
  `transport`, `error`). Additive: existing consumers are unaffected.
- **`summary.pending` in the result schema** — minions with no terminal outcome
  yet, kept separate from `summary.noresponse`. See **Fixed**, below.
- **`papurika.APIError.Cause`** — the underlying failure (the `net/url` error,
  or the context error) behind a sentinel. `Unwrap` now returns both it and
  `Kind`, so `errors.Is(err, context.DeadlineExceeded)` works on a timed-out
  request.

### Changed

- **`--batch N` now batches client-side by default** (was: salt's server-side
  `local_batch`). Server-side batching returns **no jid at all** — salt-api
  buffers the whole response and the sync reply carries none — so `--batch 10`,
  the most pepper-like invocation a migrating user can type, silently discarded
  the one thing papurika exists to keep. Client-side batching keeps a
  recoverable jid per chunk and streams live progress.

  This now holds in the **library** too, not just the CLI: `JobSpec.Batch`
  batches client-side in both `Run` and `Submit`, and the new
  `WithServerBatch()` opts into `local_batch`. `JobSpec.Batch` is the batch
  *size* in either mode — it is no longer a verbatim copy of salt's lowstate
  `batch` key, a role that belongs to `Command.Batch`, which `Exec` still sends
  untouched. An earlier revision of this change flipped only the CLI; that left
  every non-CLI caller with the footgun and no stderr to warn them, since a
  library has none.

  **Migration:** pass `--batch-mode server` (CLI) or `WithServerBatch()`
  (library) to restore the old behavior. It is
  still the right choice for a very large fleet or an unattended run that must
  survive the client process, because client-side batching resolves the target
  up front, orchestrates from this process, and costs N× API calls — it now
  prints what you are giving up on stderr. `--batch-mode` is also now a real
  flag (the design had always specified it); `--client-batch` is a hidden,
  deprecated no-op alias that warns.
- **`WithClientBatch(size)` is removed.** Client-side batching is the default,
  so the option was redundant with `JobSpec.Batch`, which carries the size in
  both modes. **Migration:** `Run(ctx, spec, WithClientBatch("10"))` becomes
  `spec.Batch = "10"; Run(ctx, spec)`. `WithBatchConcurrency` is unchanged and
  still applies to client-side batching only.
- **The low-level `local`/`local-async`/`local-subset`/`ssh` subcommands no
  longer accept `--batch`, `--batch-mode` or `--batch-concurrency`**, and
  `local-batch` accepts only a plain `--batch`. Those flags never did anything
  on most of them; the low-level tier maps one client to one salt client with
  no smart defaults, and client-side batching is an engine behavior the
  high-level verbs compose.
- **`papurika job <jid>` on a job that is still running now exits 0**, reporting
  `outcome: pending`, instead of exiting 1 with `outcome: failed`. See **Fixed**.

### Deprecated

- **`--client-batch`** — client-side batching is now the default, so the flag is
  a no-op. It is hidden from `--help`, warns when used, and will be removed in a
  future 0.x. Use `--batch-mode server` if you wanted the *other* behavior.

### Fixed

- **`--output json` HTML-escaped `<`, `>` and `&`**, rendering a `cmd.run`
  return of `<tag a=1 & b=2>` as `\u003ctag a=1 \u0026 b=2\u003e`. That is
  `encoding/json`'s default, meant for embedding a document in a `<script>`
  block; papurika writes to stdout and to files, where it only obscured the
  payloads most worth reading — command output with redirects, XML, HTML, SQL.
  It also made `--output json` and `--output yaml` disagree about identical
  data, because the YAML path decodes the escapes on its way through. Now off
  for every user-facing document: json, ndjson, the `events` stream, `jobs`,
  `profiles`, `server`, and the `papurika schema` output. **This changes bytes,
  not meaning** — both forms parse to the same string — and a consumer
  embedding the output in HTML must escape it itself, as for any other tool.
- **`Client.Submit` silently discarded `JobSpec.Batch` and published one job to
  the entire target.** It branched only on the client-batch option, so a spec
  carrying a batch size fell through to a single `local_async` — with `batch`
  riding along in the lowstate, where salt accepts it on that client and
  ignores it (verified directly against the API: `{"client":"local_async",
  "tgt":"*","batch":"1"}` returns one jid naming every minion). The caller
  asked to limit the blast radius and got the opposite, with nothing on any
  stream to say so, and the same spec batched correctly under `Run`. `Submit`
  now batches client-side, and rejects `WithServerBatch()` with an error
  wrapping `ErrUnsupported` (the CLI catches `submit --batch-mode server` at
  flag-validation time instead, exiting 64 — it is an impossible combination,
  not a runtime failure) — `local_batch` is synchronous and returns no jid,
  so there is nothing for a fire-and-forget call to hand back.
- **A client-side-batched `run` reported only the first chunk's jid.**
  `runClientBatch` merges every chunk into one unified `CommandResult`, but
  recorded just one jid in it, so an interrupted batched run handed back one
  recoverable job out of N — the never-lose-a-jid rule, broken on what is now
  the default batching path. The merged result now carries the rest in
  `CommandResult.ExtraJIDs` (sorted, so the order does not depend on which
  chunk finished first); `Result.JIDs()` unions both, and the CLI names every
  jid in the pretty header, the `resume:` line, `summary.jids`, and one ndjson
  `submitted` line per chunk. **Schema:** `extra_jids` is a new optional
  per-command field; `summary.jids` was always meant to be complete and now is.
- **SIGTERM produced no output at all — no partial result, no jid, nothing.**
  Only SIGINT was handled, so anything running papurika under `timeout(1)`, a
  CI job, or a supervisor got zero bytes and lost the jid of a job that was
  still running on the master: the exact failure the engine exists to prevent.
  SIGTERM now takes the same drain path as SIGINT (partial result + jid on
  stdout, one terse stderr line) and exits **143**. Relatedly, a *second*
  interrupt now really does exit immediately: `signal.NotifyContext` leaves
  itself installed after the first signal, so the documented "second Ctrl-C
  exits 130 without draining" had never worked.
- **`--output json` wrote zero bytes on a request-level failure**, so
  `json.load()` raised instead of reporting the failure, on exactly the runs a
  script most needs to inspect. json/yaml now emit a well-formed
  `papurika.dev/result/v1` document with `summary.outcome: "error"`, empty
  `commands`, and the new `error` object; ndjson emits an `error` line plus a
  summary line. `pretty` and `raw` still emit nothing to stdout, and the
  message stays on stderr in every mode.
- **`papurika runner` / `papurika wheel` did not say where their output lands.**
  A master-side payload is a single value at `commands[0].value`, not a
  per-minion map at `commands[0].minions[]`, so a consumer handling both shapes
  needs two code paths. `--help` now says so (`summary.targeted` is 0 for a
  master-side command, which is the cheapest discriminator).
- **`papurika job <jid>` reported a still-running job as failed.** Minions that
  had not answered yet were synthesized as `noresponse` — indistinguishable
  from a dead minion — giving `outcome: failed` and exit 1 for a perfectly
  healthy long job, at the moment the command exists to reassure an operator.
  A job-cache read carries no evidence about *why* a minion is missing, so it
  now reports `pending`; only the gather, which probes with
  `saltutil.find_job`, promotes that to `noresponse`. `pending` counts against
  the exit policy only when a gather *ended* with minions still pending (a jid
  that aged out mid-run), because those will never return. The pretty footer
  reports pending in its own bucket instead of contradicting the
  `(pending)` lines above it.
- **A deadline or a Ctrl-C that landed mid-request exited 69, not 124/130.**
  The transport built its cancellation error as a bare `ErrTransport`,
  discarding `ctx.Err()`, so `--timeout` gave 124 when the *gather* ran out of
  clock but 69 when the initial POST did — the same clock, two exit codes — and
  the message was an unhelpful bare `transport error`. The context error is now
  preserved through `APIError.Cause` and reaches both `errors.Is` and the
  message (`transport error: context deadline exceeded`).
- **`papurika jobs` and `papurika job <jid>` failed with "malformed request" on
  any master that had ever run a list-targeted job.** Salt types the `Target`
  field as a string for most tgt_types but as a **list** for `tgt_type: list`,
  and papurika decoded it as a string, failing the entire response. papurika
  creates such jobs itself — every `saltutil.find_job` liveness probe is
  list-targeted — so this degraded on its own after the first `run`. It also
  broke `/jobs/<jid>`, which `watch` and the gather's reconciliation depend on,
  silently falling back to events only. An unrecognized `Target` shape now
  degrades to its raw text rather than failing the listing.
- **`papurika jobs` ignored `--output`**, always printing JSON. It now renders
  in the selected mode like every other command.
- **Runner and wheel commands silently dropped positional arguments.**
  `Runner("salt.cmd").WithArg("test.version")` built a lowstate with no `arg`,
  so salt received a call with its required argument missing. salt-api does
  accept `arg` for these clients; only papurika's builder withheld it. Nastier
  than a normal bug because salt reports an invalid runner call as
  `success: true` with its usage text as the return value, so the failure
  arrives looking like a result.
- **`Module` marshalled to JSON as a bare integer**, which tells a consumer
  nothing. It now marshals by name (`"rest_cherrypy"`).
- **Interrupting `jobs --active` lost the jid**, reporting a bare "context
  canceled" for a runner that was still going on the master — a violation of
  the never-lose-a-jid rule introduced with the command. The jid now rides out
  on a `JobError`, and the CLI says to look it up **once the runner finishes**:
  unlike a local job, a runner is written to the job cache only on completion,
  so `papurika job <jid>` reports not-found for as long as it is running.
- **`jobs --active` looked like it hung.** It is a live fan-out to every
  minion, and any minion that does not answer costs the master's full
  `timeout` + `gather_job_timeout` (~15s), so on a fleet with a dead host it
  always pays that — while papurika sat silent for up to its 120s HTTP
  timeout. It now says what it is doing before blocking, and `--timeout` is
  passed to salt-api as the runner's own timeout so the master stops waiting
  when you do, with a hint explaining the resulting 504.

## [0.4.0] - 2026-10-23

Adds `papurika profiles`, so "what can this install connect to, and which
endpoint am I about to hit" is answerable without reading TOML by hand — and
without printing any password. **One breaking change:** the last-resort profile
name is now `default` rather than `main`.

### Added

- **`papurika profiles`** — lists the configured profiles, which one the current
  invocation would use (and whether that came from `--profile`,
  `PAPURIKA_PROFILE`, `default_profile`, or the fallback to `main`), and where
  each profile's password comes from. **No password value is ever printed**, so
  the output is safe to log or pipe; a plaintext password in the config file is
  reported as present and warned about on stderr, never shown. Reads only the
  config file — no network, no credentials — so it works before any login.
  Machine-readable under `--output json|yaml` as `papurika.dev/profiles/v1`.
- **`config.Config.SourcePath`** — the file a `Config` was loaded from, so
  callers can report which config is in effect.
- **`config.Config.SelectProfile`** — reports which profile a given explicit
  choice resolves to and why. `Resolve` now uses it, so anything reporting the
  selection agrees with what actually runs.
- **`config.DefaultProfileName`** — the profile name used when nothing else
  selects one.

### Changed

- **The last-resort profile name is now `default`, was `main`** (breaking).
  Follows the convention the AWS CLI established: a lone profile called
  `default` just works, with no config key pointing at it. Note the ordering is
  unchanged — an explicit `default_profile` still outranks it, so a config with
  both `default_profile = "prod"` and a `[profiles.default]` section uses
  `prod`.

  *Migration:* rename `[profiles.main]` to `[profiles.default]`, or set
  `default_profile = "main"` explicitly. Only affects configs that relied on
  the fallback; anything naming its profile explicitly is unaffected.

## [0.3.0] - 2026-10-21

Makes a lost submit recoverable rather than ambiguous, and stops `/events`
connections scaling with in-flight jobs. **Two breaking API changes** — a rename
and a signature change, each with a migration note under *Changed* — plus one
behavior change to how event streams are opened.

### Added

- **Submit reconciliation.** `Run`/`Submit` now mint the job id themselves and
  submit under it, so a submit whose response is lost is still answerable. On an
  ambiguous failure the engine asks `/jobs/<jid>` what actually happened and
  either **adopts** the running job or **re-sends** it. This is exact, not
  heuristic: the master writes the job-cache entry strictly before publishing to
  minions, so `ErrJobNotFound` *proves* nothing executed — such a job is re-sent
  even when it is wildly non-idempotent.
- **`Command.ResendOnUnknown` / `JobSpec.ResendOnUnknown`** — allows papurika to
  send a command again when it cannot determine whether the first attempt
  executed. Consulted **only** where reconciliation cannot answer: a client type
  that carries no jid (`runner`, `wheel`), or a master too unreachable to ask.
  The zero value is the careful one: if papurika cannot tell whether a command
  ran, it does not run it again, and the error carries the jid.
- **`Command.JID`** — submit under a jid you choose. The async engine sets this
  itself; set it by hand only when tracking jids yourself. Validated against
  salt's shape (20 digits, optional `_suffix`) before sending, because nothing
  on salt's publish path validates it and a malformed jid silently degrades
  `StartTime` and jid-ordered listings.

### Changed

- **One `/events` connection per `Client`, not per job.** Gathers now share a
  single refcounted SSE stream, opened on first use and closed when the last
  in-flight job finishes. Previously every concurrent job opened its own, so a
  50-host deploy held 50 connections — each pinning a cherrypy worker thread and
  each carrying the same unfiltered event firehose. The `/jobs` backfill that a
  reconnect triggers is now jittered, since one blip wakes every job at once.

- **`EventStream.Reconnects()` now returns `(<-chan struct{}, func())`**
  (breaking) — the second value unregisters the listener, matching `Subscribe`.

  *Migration:* `ch := es.Reconnects()` becomes `ch, stop := es.Reconnects()`;
  call `stop()` when done. Required now that a stream outlives the jobs using
  it: a listener left registered leaks for the life of the `Client`.

- **`WithRetryNonIdempotent()` is renamed `WithResendOnUnknown()`** (breaking).
  Its meaning narrowed when reconciliation landed: it no longer governs
  "ambiguous failures" broadly — most of those now get a definite answer from
  the job cache — but specifically the residue where no answer is available.
  The old name also read as a licence to retry anything, which it never was.

  *Migration:* rename the call. Behavior is otherwise unchanged.

### Fixed

- `tokencache.MemStore` was not safe for concurrent use — its map was unguarded,
  while `Client` is documented as safe for concurrent use and reaches the store
  from every in-flight request, so concurrent `Run` calls on one `Client` could
  race on it. Found by the shared-event-stream tests, which were the first to
  drive concurrent jobs through a single `Client`.

## [0.2.0] - 2026-10-21

Adds a typed decoder for state returns and makes command-POST retry safe by
default. **Two behavior changes to check before upgrading** — see *Changed*.

### Added

- **`state` package** — a typed decoder for `state.apply` / highstate returns:
  `state.ParseMinion(m)` (or `state.Parse(v)`) yields per-state entries in salt's
  execution order, each classified as clean / changed / failed / skipped /
  would-change. A run that never started is reported as a typed
  `*state.ConflictError` (another state run holds the minion's lock, with its
  jid) or `*state.CompileError` — never as an empty result, which is what makes
  a refused run look like a successful one. `Result.OK()` prefers the minion's
  retcode, salt's own verdict, over re-deriving one by scanning sub-states.

- **`WithRetryNonIdempotent()`** — opts a `Client` into retrying command POSTs on
  *ambiguous* failures too (500/502/503/504, read timeouts). Use it only when
  every command sent through that `Client` is safe to run more than once; for a
  mixed workload, use two `Client`s.
- **`ErrServerError`** — a new sentinel for HTTP 500, distinct from
  `ErrMalformed`. papurika now validates the rendered lowstate (`client`, `fun`,
  `tgt`) before sending, which rules out salt's own missing-field cause, so a 500
  can honestly be attributed to the server. An invalid lowstate fails fast with
  `ErrMalformed` naming the missing field and never reaches the wire.

### Changed

- **Command POSTs are now retried on failures that prove salt never acted on
  them** — connection-establishment errors (DNS, `ECONNREFUSED`, host/net
  unreachable) and HTTP 429. Previously they were never retried at all. They are
  still sent exactly once on every *ambiguous* failure, which now includes 503:
  salt raises it for `SaltReqTimeoutError` as well as `SaltDaemonNotRunning`, so
  a congested master is indistinguishable from an absent one and the request may
  have been published.
- **Breaking:** a 500 now surfaces as `ErrServerError` rather than
  `ErrMalformed`, and the CLI exits 69 (unavailable) rather than 65 (data error)
  for it.

  *Migration:* code matching `errors.Is(err, papurika.ErrMalformed)` to catch a
  server failure must add (or switch to) `papurika.ErrServerError`. The two now
  mean different things — `ErrMalformed` is "your request was wrong", and after
  this release it is raised client-side, before sending, naming the missing
  field. Scripts keying off the CLI's exit 65 for a 500 should expect 69.
- The CLI's highstate renderer now consumes the public `state` package instead of
  keeping a private copy of the model. Rendering is unchanged.

## [0.1.0] - 2026-10-21

First public release. Pre-1.0: expect breaking changes while the design settles.

### Added

- **Go library** (`github.com/cstrahan/papurika`) — a `Client` over salt-api's
  `rest_cherrypy` with one normalized `Result` / `MinionResult` model, so callers
  never parse salt's per-client-type response envelopes themselves. Raw bytes are
  preserved on every result (`RawValue`), so normalization never loses data.
- **Async-first execution.** `Run` submits `local_async` and gathers over
  `/events` with `/jobs` reconciliation, so a long command never pins a cherrypy
  worker. `Submit` is fire-and-forget; `Watch` re-attaches to existing jids.
- **Job ids are never lost.** Every return path — success, deadline, `Ctrl-C`,
  `context.Canceled` — yields the jid(s) plus whatever partial results were
  gathered.
- **Honest classification.** HTTP 200 is not treated as success: request-level
  failures are typed Go errors (`ErrAuthDenied`, `ErrJobNotFound`, …), while
  per-minion and per-command outcomes are an explicit `Status` + `Retcode` on the
  result rather than a parsed English string.
- **Computed minion liveness.** Non-responders are derived as
  `targeted − returned` and re-checked with `saltutil.find_job` before being
  settled, rather than trusting `manage.status` (broken on Salt 3008).
- **CLI** (`papurika`) — high-level `run`, `state`, `ping`, `submit`, `watch`,
  `job`, `jobs`, `kill`, `events`, `key`, plus low-level one-subcommand-per-client
  escape hatches (`local`, `local-async`, `local-batch`, `local-subset`, `runner`,
  `runner-async`, `wheel`, `wheel-async`, `ssh`, `lowstate`).
- **Output modes** `--output pretty|json|yaml|ndjson|raw`, defaulting to pretty on
  a TTY and json when piped. Results go to stdout; progress and diagnostics go to
  stderr. The json schema is the versioned `papurika.dev/result/v1`.
- **Exit-code policy** reflecting *all* minions and commands, via
  `--fail any|all|none` and `--allow-noresponse`.
- **Targeting selectors** mirroring the `salt` CLI: `-L -E -G --grain-pcre -I
  --pillar-pcre -R -C -N`, plus `--subset`.
- **Client-side batching** (`--client-batch`) with configurable concurrency,
  giving streaming progress and recoverable jids — unlike server-side `--batch`,
  which salt-api buffers in full and which surfaces no jid.
- **Config and credentials** — TOML profiles at XDG paths, precedence
  flags > env (`PAPURIKA_*`) > config > defaults, secrets via an exec
  `password_command` (keychain, `pass`, GPG, …) instead of a plaintext password,
  and a session-token cache keyed by `master_url | user | eauth` so profiles
  can't cross-contaminate.
- **`papurika version`** (and `--version`), stamped at release time with the
  version, commit and build date.

### Fixed

- A hard deadline (`--timeout` / `WithDeadline`) that expired *during* the
  `saltutil.find_job` liveness probe was misreported: the cut-short probe was
  read as "nobody is running the job", so still-pending minions were settled as
  **no-response** and the run reported a normal completion instead of the
  deadline (exit 124). An unanswered probe is no longer taken as evidence that a
  minion is down.

[Unreleased]: https://github.com/cstrahan/papurika/compare/v0.7.0...HEAD
[0.7.0]: https://github.com/cstrahan/papurika/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/cstrahan/papurika/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/cstrahan/papurika/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/cstrahan/papurika/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/cstrahan/papurika/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/cstrahan/papurika/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/cstrahan/papurika/releases/tag/v0.1.0
