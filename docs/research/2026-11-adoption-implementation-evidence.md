# Upstream memory delivery implementation evidence

## Workspace and source provenance

- Isolated Orca workspace: `D:\software\Orca\mnemos\mnemos-adopt-upstream-memory-delivery`
- Branch: `jusda-cd-d-qinhao/mnemos-adopt-upstream-memory-delivery`
- Baseline: `refs/heads/main` at `bb5d8e051df476ab13d41a1e94f0aaff5f49a4f6`
- Original workspace: `D:\Study\mnemos`, HEAD `bb5d8e051df476ab13d41a1e94f0aaff5f49a4f6`. Read-only `git status --short --untracked-files=all` showed this change's 11 planning files all untracked, plus unrelated `.openidea/.gitignore`, `HANDOFF-2026-10-27.md`, and `docs/research/2026-11-upstream-adoption.md`. `git ls-tree -r --name-only HEAD openspec/changes/adopt-upstream-memory-delivery` returned no committed planning files.
- Copied only `openspec/changes/adopt-upstream-memory-delivery/` and its referenced research file `docs/research/2026-11-upstream-adoption.md` from that workspace. The original workspace and unrelated files were not edited.
- Upstream schema source: `polyxmedia/mnemos` commit `2c126aa0e139815a50dcd24c55f278fa809a3f2e`, fetched into a temporary checkout. Its `0001`–`0005` migration files match the fork byte-for-byte. Its `0006`–`0009` are fixed under `internal/storage/testdata/upstream_2c126aa/`.

## Schema baseline and upgrade

- `TestSchemaBaselineSamples` reconstructs disposable SQLite databases for the fork through `0012` and upstream through `0009`, checks distinguishing tables/columns, and pins full `sqlite_master` SHA-256 digests (`2e965447...` and `46ffd9e1...`). It turns the fork sample into a populated existing database and confirms a later `Open` preserves the row.
- Fork `0007`–`0009`: memory evolution, host session ID, continuity. Upstream `0007`–`0009`: session retrieval arm, native documents, cues and retrieval events. Numeric migration ledger entries cannot identify the branch.
- Appended `0013_observation_cues.sql`, `0014_native_docs.sql`, and `0015_delivery_experiment.sql`. No historical migration file was changed.
- `TestConcurrentStorageOpenFresh` checks concurrent empty-database startup. `TestAdoptedMigrationsUpgradeExistingForkConcurrently` starts from a populated `0012` database, runs four simultaneous upgrades, repeats startup, and checks all 15 ledger rows plus the original observation.
- Command: `go test ./internal/storage -run 'TestAdoptedMigrationsUpgradeExistingForkConcurrently|TestSchemaBaselineSamples|TestConcurrentStorageOpenFresh' -count=1 -v -timeout=90s` with `GOCACHE` set to an isolated temporary directory. Result: all three tests passed on Windows, 2026-11-30.

## Configuration and MCP compatibility

- `config.LoadReadOnly` accepts a pre-change TOML file and retains its search and MCP settings while defaulting retrieval to `push` and experiment/native indexing/raw collection to disabled. New relative paths resolve against the selected TOML directory.
- The nonsecret pi projection now includes retrieval mode and experiment enablement; it omits paths, raw content, and credentials. Default and option behavior is documented in `docs/CONFIGURATION.md`.
- Command: `go test ./internal/config ./internal/mcp ./cmd/mnemos -run 'TestDeliveryConfiguration|TestCoreProfileListsExactlyTaskTools|TestMaintenanceProfileRetainsExistingToolSet|TestMaintenanceProfileAddsOptionalRuminationTools|TestPiProjectionOmitsSecretsAndDoesNotProbeOrCreateStore' -count=1 -timeout=120s` with isolated `GOCACHE`. Result: all three packages passed; core remains 9 tools, maintenance remains 23 plus 4 optional rumination tools.

## Host-independent implementation and experiment

- Cue parsing, transactional binding, CLI management, title-only index composition, scoped short-ID reading, delivery events, opt-in raw input retention, stable versioned assignment, native note indexing, project resolution, and continuity owner isolation are implemented in the files next to their tests. `docs/CUES.md`, `docs/NATIVE_MEMORY.md`, `docs/PROJECT_IDENTITY.md`, and `docs/experiment.md` record the exposed behavior and local experiment protocol.
- `mnemos experiment sample` exports only unexpired, explicitly opted-in prompt inputs from the selected version/start; its blind JSON omits arm, scores and display state. The adjacent private event log is used by `experiment score`; `experiment report` reads a versioned conversation manifest and declines a winner below 40 sessions / 400 prompts per arm, below 80% hook coverage, on imbalance, or on a mixed policy window. Candidate scores are not recorded in this fork, so floor replay is omitted. A real host transcript manifest has not been produced.
- Command: `go test ./cmd/mnemos ./internal/experiment -run 'TestExperimentBlindExportAndRepeatableScore|TestBuildWindowThresholdCoverageAndVersion|TestSampleBlindAndRepeatable' -count=1 -v`. Result: all named tests passed, including byte-identical repeat export and repeat scoring.
- Command: `node --test pi/extensions/index.test.ts` with Node `v26.10.0`. Result: 15 passed, 0 failed. This verifies the pi adapter locally but is not substituted for Claude Code host acceptance.

## Final isolated checks

- Environment: Windows/amd64; Go `go1.27.4`; Node `v26.10.0`; OpenSpec `spec-driven`; isolated worktree above. `GOCACHE` pointed to a disposable `.tmp-go-cache` under that worktree. `TEMP` and `TMP` pointed to disposable `.tmp-test` in the same worktree so Windows sandbox permissions allowed tests to resolve their own temporary fixtures. Those directories were deleted after checks. Configurations and SQLite databases in the tests came from `t.TempDir`; no production host or database was used.
- Command: `go test ./... -count=1 -timeout=5m` with the isolated environment. Result: exit 0, all Go packages passed. Full package output: `docs/research/2026-11-full-go-test.log`.
- The first run with the system temporary directory failed installer tests because `filepath.EvalSymlinks` on its `t.TempDir` fixture returned `Access is denied` in this sandbox; the focused installer tests passed after moving `TEMP/TMP` into the writable worktree. The first isolated full run then exposed two new delivery-test fixtures that assumed a temp path outside a Git repository; the fixtures now derive the same knowledge project as the hook. Their focused tests passed and the final full run passed. A concurrent `dream` test timeout on the first run passed in isolation and in the final full run.
- Command: `go vet ./...` with the same isolated environment. Result: exit 0, no diagnostics.
- Command: `CGO_ENABLED=0 go build ./...` with the same isolated environment. Result: exit 0. Go printed a non-fatal `writing stat cache ... D:\\go\\pkg\\mod ... Access is denied` warning because the workstation module cache is outside this sandbox's writable roots. No CGO dependency was added.
- `git diff --check`: exit 0. `make`, `golangci-lint`, and a local race build are unavailable here; `-race` requires cgo. The related checks are left to CI, with no local race claim.

## Pending real-host acceptance

- 2.4 (cue delivery) depends on a real Claude Code model-visible hook check of safety scanning, combined budget, deduplication, cooldown and references. 3.4 (push/index startup, compaction recovery and prompt delivery) depends on the same host and real text stability check. 7.2 depends on both of those plus real retrieval and experiment data in a versioned window. These three tasks remain unchecked.
- `Get-Command claude` and `where.exe claude` found no Claude Code CLI on this machine; Orca offered Codex and pi only. The delivery owner explicitly retained Claude Code as the required host and disallowed pi as a substitute. Options are to provision an isolated Claude Code CLI/configuration here, or have the owner explicitly approve a different host criterion; until then no actual host result or winner is claimed.
- Reproduction requires an isolated Claude Code configuration directory, disposable TOML file with its own SQLite path and `[experiment]` version/start/collection settings, a dedicated native-memory root, test prompts and notes, and host transcripts plus the matching delivery event database. `docs/experiment.md` gives the offline labelling and report procedure. Keep raw input collection disabled except for the explicit test window.
