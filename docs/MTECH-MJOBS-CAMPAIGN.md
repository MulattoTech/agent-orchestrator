# M-TechLabs MJobs campaign board — source recovery and build
This branch preserves the exact custom backend and renderer source used for the December 6, 2026 dynamic-fleet v2 deployment. It is a source-only recovery branch, not an upstream nightly or a signed release.
 
## Immutable references
- Original archived upstream source: 5b87673288dd2f11c0e40ae7c6f4f98d0f2b205e
- Prior locally qualified campaign baseline: 0ad9cf79e0723d5802b9c244f9ceddb4bd9c5539
- Reconstructed upstream source snapshot: 682bd14eb1e243ac8b6cc7957fa35fe5c7c16d47
- Cumulative customization commit: c09dc19c42766b51de768fe64a83120e5a8eaa2f
- Exact customized source tree: f1a67f89c8b77f18da63c48ed0ec46f02ef88ac9
- Live v2 backend binary SHA-256: 96D387C2BB50CE4EAA701C7A7897336FFA2ADD4DC90419B4947A987576EED125
- Live v2 renderer index SHA-256: F4B19295EBE5713CCE30B509DCF8A1C9E3A94B9D2DBB50D6764C37B9CD013632

The original archived commits are not reachable from the current public fork/main. The reconstruction uses the exact archived source tree, but not the original shallow commit ancestry. The customization commit contains all cumulative campaign code changes (73 paths) including initial paused-first campaign lifecycle, native goals, adoption and guarded recovery, account admission, unrestricted mode, project-aware board, release controls, dynamic demand, GitHub checks, durable release receipts and whole-fleet goal inventory. The prior live focused backend tests and 11 renderer tests passed; a new installer has not been qualified by this archival operation.

## Build this pinned version (Windows)
Install Git, Node.js 24, the Go version in backend/go.mod (1.27.4 for this pin), and the usual Windows native build prerequisites for Electron. Clone this source branch into a **separate development directory**:
 
    git clone --single-branch --branch backup/mtech-mjobs-campaign-v2-20261206 https://github.com/MulattoTech/agent-orchestrator.git AO-MJobs
    cd AO-MJobs
    pwsh -NoProfile -File scripts/mtech-campaign-build.ps1

The script installs lockfile dependencies, regenerates the API contract, runs the targeted backend/renderer regression tests, and invokes the normal Electron Forge packaging build. Use -Installer to invoke the normal maker instead. Use -TestOnly to skip packaging. No credentials, release publishing, automatic installation, or live process changes are performed.

## Apply the customizations to a later nightly source
First fetch the verified source ref associated with the desired nightly into this clone (upstream release tag/commit, not an installed binary). Supply the resolved ref or SHA; the helper creates a separate detached worktree and applies the cumulative customization commit:

    pwsh -NoProfile -File scripts/mtech-campaign-build.ps1 -NightlyRef <verified-source-ref> -OutputWorktree H:\DEV\AO-MJobs-Nightly

Conflicting changes stop the process; no conflict is automatically resolved or silently dropped. The worktree is retained for manual review. Subsequent source changes must be committed/reviewed in that worktree before packaging. This is a repeatable porting procedure, not a guarantee of compatibility with arbitrary future nightlies.

## Private profile and deployment boundaries
This public branch deliberately excludes session databases, native goals database, auth files, API keys, credentials and their hashes, runtime checkpoints, local policy JSON, active process state, and installed binaries. The existing Windows private profile remains on the original machine. Current policy intentionally scopes special admission behavior to the isolated MJobs profile; merely starting this build against a fresh profile will not create the required adopted plan or account binding. Preserve those local files with a separate encrypted backup and use the existing isolated launcher for a qualified cutover. Do not point a new build at live state until migration and continuity gates pass. Normal installations must retain ordinary behavior.
 
Known limitations: release requests delegate provisioning/recovery decisions to Hydrogen; a busy leader holds delivery, ambiguous acknowledgements remain fenced, and GitHub demand is polled rather than fully event-driven. The existing nine-worker native nudge mutation scope is not replaced with unrestricted automatic blocked-goal writes; project-wide reconciliation independently observes goals and reports recovery candidates. The source backup does not claim new production verification or nightly integration.
## December 6 leadership and throughput follow-up
Source commit: 9c994970b035f32e453b0e89b01b7cad22bbabcf

Includes the guarded sole-leader Hydrogen to Luna Medium handoff, leader-aware releases, definite composer-refusal retry, bounded GitHub inventory cache and backoff, SCM log and review cooldowns, and persistent sampled board transition evidence. This preserves the old overlay commit as well as the follow-up; nightly ports apply both in order. Focused backend campaign/daemon/HTTP tests, SCM observer full package tests and 11 renderer tests passed. Full daemon suite had Windows cleanup, symlink, line-ending, and credential-fixture failures; not a full qualification. No private profile state is included. Do not infer merge readiness from cached inventory or assume every board transition was captured between samples.
