# Offline session archival with preserved work

`ao-maintenance` is a separate, explicitly invoked maintenance executable. It
archives already reconciled board records while the normal AO daemon remains
stopped. It does not assemble an AO daemon, HTTP API, provider, session manager,
workspace manager, recovery controller, retention service, SCM observer, review
controller, or telemetry client.

This capability exists because the ordinary `ao session kill` command requires
a running daemon and includes provider/workspace cleanup. A normal daemon
restart can also recover native turns and resume SCM/review work before the
operator can archive records. Neither path provides this maintenance contract.

## Qualified scope

The first implementation is intentionally limited to the primary Windows
installation with these source/schema identities:

| Identity | Qualified value |
| --- | --- |
| Base source commit | `9c994970b035f32e453b0e89b01b7cad22bbabcf` |
| Latest applied migration | `20261130152106924` |
| Full schema, trigger, and migration-history SHA-256 | `c2170d87177d6cb18b33b5e4c7f528aa3f4e818ed2bd73ffeb62ef43fa201c8f` |
| Runtime platform | Windows with working OS file locks and identifiable unique files |
| Write scope | Explicit sessions from one explicit project in one existing data directory |

The fingerprint covers ordered `sqlite_schema` entries and ordered applied
migration-history records. It matched both a database generated from the base
source and the independently preserved primary database. The executable embeds
this fingerprint; the command line cannot override it.

The secondary installation has schema `20261205090000000`, based on a newer
source plus a separately identified historical index migration. This build
refuses it. A matching latest version alone never establishes compatibility.
Secondary writes require a separately compiled and qualified implementation
that hashes its complete generated rows and understands its actual triggers.

The recorded association between the original primary executable and the base
source is release evidence, not a reproducible-build attestation. Qualification
records the new implementation commit and built executable SHA-256 separately.

## Preservation and ownership contract

Before opening a writable connection, the service requires an existing,
canonical data directory and `ao.db`; both link aliases and hard links are
refused. It acquires the same `daemon.lock` OS lock that normal AO startup uses.
It validates the held file handle and original directory against their current
filesystem identities, including a unique link count. An unsupported lock is a
hard failure. There is no TTL, lock stealing, PID-text ownership, or unlocked
fallback.

The database file's persistent identity is part of the reviewed request. The
service checks that identity, the held lock, the schema fingerprint, the full
unarchived scope, and native process ownership before each operation. Database
and journal identity changes cause a hold.

An AO data-directory lock does **not** stop detached native providers. A request
also needs a complete, reviewed native-owner inventory and a separately durable
launcher-fence receipt. The initial observation must be no older than five
minutes. A fresh Windows process census runs for each operation. Live owned
processes, inaccessible relevant identities, and unknown relevant processes
hold the operation. Other installations and the user's tools need explicit
unrelated-owner exclusions, bound to PID, creation time, and executable path.
The tool never stops, restarts, or signals them.

The census monitors AO, Codex, Claude, OpenCode, Amp and Node executable names,
plus names of the inventoried owned processes. The operator is responsible for
the completeness of that inventory and the continued launcher fence. It is not
a machine-wide sandbox against arbitrary same-user database writes or manual
provider launches. Unknown ownership remains a hold, not an invitation to stop
unrelated applications.

The guard remains alive across commands. EOF, an output failure, or a failed
initial status check does not release ownership. The guard object stays reachable
even during forced garbage collection. An explicit `release` ends the token;
a crash or OS process termination also ends it. No durable receipt can continue
an OS lock after the owning process exits, so the independent launcher fence
must remain effective during recovery.

## What an archive changes

One operation targets one reviewed session. Inside one SQLite transaction the
store compares the complete raw-row snapshot, project, revision, runtime launch
identity, pending turns, and eligibility facts. It refuses stale state and does
not retry against a newer revision.

The first generated CAS writes only `is_terminated`, `activity_state`,
`activity_last_at`, and `updated_at`. AO's existing retention trigger then sets
`terminated_at`. A second generated revision-CAS writes only `terminated_at`,
binding it to the durable intent's exact timestamp. This keeps the native
trigger intact and makes replay and rollback deterministic. The qualified
schema records two monotonically increasing revisions and one terminal CDC
event for the transaction. No trigger is disabled, replaced, or migrated.

The store hashes every other raw generated session column before and after the
operation. Raw-row hashes retain exact string bytes, including legacy text that
is not valid UTF-8. JSON is not used to normalize those raw values. A preservation
failure rolls the entire transaction back, including its audit side effects.

The service does not change prompts, goals, native IDs, authentication, account
bindings, provider launch options, review/CI policies, native histories,
conversation messages, generated instructions, skills, artifacts, worktree
paths, Git indexes, branches, worktree locks, or uncommitted/ignored files.
It neither creates cleanup facts nor calls workspace destruction, retention,
restoration, or native startup methods.

Archival changes board visibility. It is not physical deletion. A later normal
AO restart can still act on existing cleanup/retention policies; keep the
launcher fence in place and use the separate reviewed retirement/preservation
procedure before releasing maintenance ownership. This executable does not
authorize a normal restart or installation cleanup.

## Eligibility and durable evidence

Every selected session must have an explicit `accepted-main` disposition,
an accepted main commit, and a hash-bound representation receipt. A clean
worktree, an ancestor relationship, a candidate PR, or a native agent's own
completion message is insufficient. The operator must review the original
goal/task and preserve its source and native state before preparing the request.

The tool validates evidence-file identity and hash binding; it does not fetch
GitHub or independently decide whether a task is complete. The reviewed
representation receipt is the operator's evidence for that decision. It must
identify the session and accepted work clearly enough for independent review.

The complete request scope includes all currently unarchived sessions in the
data directory. It binds each session's native ID, runtime launch ID, and
workspace path. A genuinely absent native ID needs an explicit
`nativeIdentityAbsent: true`; it is never inferred from an omitted field.

Default eligibility refuses every queued/running worker or reviewer turn,
session-worktree/restore row, pending workspace cleanup fact, cloud move, active
interface transition, and recovery-required interface transition. It does not
clear these markers to make a session eligible.

Preservation receipts must exist for both source and native state. Credentials,
databases, private requests and native histories stay outside the source
repository. The journal must be an existing private directory outside the
source data directory and any later purge destination. Windows DACL checks
allow only the current user, SYSTEM and Administrators, with an inheritance-only
CREATOR OWNER template where applicable. Both existing and newly created
records are checked; `0600` alone is not treated as a Windows ACL.

Each plan is content-addressed. A durable, exclusively created and flushed
intent precedes the database change, followed by an immutable result receipt.
An operation ID cannot be rebound to another plan or session. Partial JSON,
oversized input, changed permissions, changed evidence, or a conflicting receipt
holds the operation. Intents and rollback targets are rebound to the original
plan before use, including after a guard restart.

## The one reviewed queued duplicate

This release exposes exactly one queue reconciliation, for the previously
reviewed unstarted duplicate in `mjobs-74`. It binds the turn, conversation,
message, original request SHA-256, message revision, external review IDs and
reviewed source commit. No other queue item can use this command.

The external proof must say `cancel-unstarted-duplicate` and must not claim an
agent turn completed. It must bind the existing external-review receipt and
accepted-main representation. The store checks the original raw request and
undispatched state in the same transaction as the existing one-turn cancellation
primitive. It changes the state to `cancelled`, retains the original request and
all sibling history, and never manufactures an assistant response. Its result
is `DUPLICATE_CANCELLED_NOT_COMPLETED`.

Cancellation is separate from archival. An archive rollback does not requeue
that request. The normal storage API still uses the same cancellation SQL and
writer lock; only its implementation was factored into a shared primitive.

## Command surface

The executable has no default source, all-sessions shortcut, force switch,
arbitrary SQL, generic shell command, provider control, or network listener.

```text
ao-maintenance version
ao-maintenance inspect --data-dir <existing-data-directory>
ao-maintenance inspect-processes
ao-maintenance hold --request <private-reviewed-request.json> --journal-dir <private-directory>
```

`inspect` returns only schema and filesystem identity metadata. `inspect-processes`
returns relevant process identities without command lines, tokens, histories or
working directories; it does not classify those processes as safe to exclude.
Use its precise creation times when preparing exclusions.

The held guard accepts one bounded JSON command per input line:

| Method | Required selection | Effect |
| --- | --- | --- |
| `status` | None | Fresh ownership, identity and scope checks |
| `plan` | `sessionIds` | Save an eligible, immutable plan |
| `archive` | `planId`, `sessionId`, `operationId` | Apply or replay one exact terminal transition |
| `verify` / `recover` | `operationId` | Compare a durable intent against current state; no new archive |
| `rollback` | `operationId` | Restore the original terminal facts only if exact post-state remains |
| `plan-exact-duplicate` | `proof` evidence reference | Plan only the explicitly authorized duplicate cancellation |
| `cancel-exact-duplicate` | `planId`, `operationId` | Perform or replay that cancellation |
| `release` | None | End this store and OS ownership token; launchers remain independently fenced |

Example command shapes (IDs are illustrative):

```json
{"method":"plan","sessionIds":["project-1"]}
{"method":"archive","planId":"<returned-64-character-plan-id>","sessionId":"project-1","operationId":"reviewed-archive-project-1"}
{"method":"verify","operationId":"reviewed-archive-project-1"}
{"method":"rollback","operationId":"reviewed-archive-project-1"}
```

A new guard may refresh its quiescence census while retaining the exact same
source/file/project/scope/preservation authorization. It can then verify an old
intent and perform an exact rollback. An old guard's plan cannot authorize a
new archive write; prepare a new plan. A missing result receipt is recovered
only when the original immutable intent fully explains the observed state.
An already archived session by itself is never claimed as this tool's work.

Rollback keeps the newly added audit revisions/CDC history. It restores only
the original terminal facts, and refuses any changed raw row or pending work.
It does not restore a whole database or relaunch a session. Partial fleet
progress is represented by separate per-session receipts.

## Build and qualification

Generate the SQLC file through the existing pinned generator whenever its query
source changes. Do not edit generated SQL directly.

```text
cd backend
go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate
go test ./internal/datadirlock ./internal/storage/sqlite ./internal/storage/sqlite/store ./internal/service/sessionarchive ./cmd/ao-maintenance
go build -trimpath -ldflags "-X main.implementationCommit=<exact-implementation-commit>" -o <private-build-output>/ao-maintenance.exe ./cmd/ao-maintenance
```

`hold` refuses an uncommitted/unqualified default build identity. Source commit,
executable SHA-256, schema fingerprint, test logs and preservation receipts
belong in the separate qualification record. A committed build identity is not
itself approval to apply against a live source.

Synthetic qualification covers stale revisions and same-revision raw changes,
invalid UTF-8 preservation, pending work, unexpected trigger side effects,
exact cancellation, rollback, receipt loss, intent tampering, operation replay,
concurrent replay, malformed/oversized input, actual private ACL checks, real
process lock contention, pathname/hard-link aliases, and guard lifetime after
EOF or initial status failure under forced GC. All-table checks include every
nonallowed session column and the retained conversation data.

The opt-in copied-primary test accepts only a deliberately named private copy
with a pristine SHA and persistent file-identity marker. It exercises all 106
preserved current primary records, exact duplicate cancellation, and rollback.
Its synthetic eligibility and substituted process census are expressly not
live goal-completion or native-owner qualification. The real OS data lock,
store, schema, file identity, ACL and journal are exercised. Independent raw
logical-table comparison preserves old CDC rows and distinguishes raw invalid
UTF-8 TEXT from BLOB data. No source path referenced inside that copy is walked
or changed.

Private database fixtures and evidence must never be committed or uploaded to
GitHub. Only source, synthetic tests and this contract belong on the backup
branch. Normal AO main, live daemons/providers and installation directories
remain outside this qualification's mutation scope.
