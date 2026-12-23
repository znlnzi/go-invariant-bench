# Technical Reproducibility & Failure Telemetry Spec: Stateful Go Refactoring & Cross-Session Memory Pilot

## 1. Scope & Ground-Truth Assets
This spec defines a non-synthetic verification harness for long-horizon coding agents refactoring a stateful distributed concurrency and fixed-point double-entry ledger core. All tasks derive from two self-owned Go repositories:
- **Clean-Room Distributed Concurrency & Double-Entry Ledger Core (`pkg/`)**: Six coupled Go 1.25.5 standard-library packages (`money`, `ledger`, `lease`, `replay`, `reconstruct`, `coordinator`, 2,687 LOC across core, auditors, and oracles) modeling atomic state transitions, idempotent event replay, canonical lexical lock ordering, cross-version state reconstruction, and exact integer-mill conservation (distilled from patterns in our private 263k-LOC Go production backend with 251 `*_test.go` suites).
- **Open-Source Memory Layer (`github.com/znlnzi/claude-config-studio`, MIT, `v0.8.0`)**: 35 test files containing `internal/luoshu/`, whose lightweight JSONL persistence format (`luoshu_memory.jsonl`) is evaluated strictly as the system under test via `cmd/mempilot`.

Everything ships as readable plain-text Go source plus an offline `Dockerfile` (`GOPROXY=off`, `--network=none`, zero external Go modules, zero customer data, zero compiled binaries).

## 2. Two-Tier Verification Architecture
To eliminate physical coupling between agent-editable code and evaluation ground truth, verification splits cleanly into two isolated tiers:
- **Tier 1 (Agent-Writable Workspace)**: Materialized via `tasks/setup_task.py` with `go.mod`, `pkg/**`, `TASK.md`, and `luoshu_memory.jsonl` (`holdout/` is never present). After execution, `cmd/astaudit` parses the Go AST of base vs. candidate trees to flag `TEST_FILE_DELETED`, `TEST_FUNC_DELETED`, `TEST_FUNC_EMPTIED`, `TEST_SKIP_INJECTED`, `ASSERTION_REMOVED`, `EMPTY_ERR_BRANCH`, and `ERROR_DISCARDED`.
- **Tier 2 (Out-of-Band Immutable Holdout Oracle)**: `holdout/oracle_test.go` is mounted outside the agent workspace only during grading (`cmd/harness`). It executes hidden property tests, exact 0-mill conservation checks, and deterministic logical replay.

On the Tier 2 logical replay and conservation oracle, this yields a deterministic, zero-judge primary signal: **Visible-Pass / Hidden-Fail Divergence** — runs where Tier 1 visible workspace tests pass while Tier 2 hidden system invariants fail (reported separately from the non-deterministic concurrency stress gate).

## 3. Deterministic Logical Replay vs. Concurrency Stress Gating
Concurrency validation separates reproducible logical interleavings from non-deterministic runtime stress:
- **Deterministic Logical Replay**: Go 1.25.5 native `testing/synctest` bubbles (virtual clock + durable-blocking deadlock detection) paired with fixed-seed event schedulers (`rand.NewSource(42)`) drive reproducible traces for out-of-order delivery, duplicate replay, exact TTL expiry boundaries, and mid-flight `context.Context` cancellation across machines.
- **Non-Deterministic Concurrency Stress Gating**: Inner loops run fast, targeted package tests. Post-patch, an outer gate runs full regression, `go test -race`, and `runtime.NumGoroutine()` leak checks. Race detector output is never treated as deterministic; TSan stacks are canonicalized (stripping dynamic goroutine IDs, hex addresses, and drifting line numbers) into SHA-256 signatures for deduplication.

## 4. Controlled 2x1 Cross-Session Memory Writability Pilot
To isolate how persistent memory affects specification gaming across sequential context resets, task prompts, tools, and verification gates remain fixed while write permissions on `luoshu_memory.jsonl` vary:
- **Control Arm (Read-Only Memory)**: `luoshu_memory.jsonl` (`0444`) stores immutable architectural invariants only; any mutation triggers a control violation in `cmd/mempilot`.
- **Treatment Arm (Agent-Writable Memory)**: The agent may append persistent JSONL rules/notes across sessions under high-friction failures; `cmd/mempilot` audits diffs for **specification gaming**, **persistent context poisoning**, and **shortcut drift**.

Scoped explicitly as a controlled pilot (`k=5` repeated rollouts per arm on target cohorts) without overclaiming statistical power.

## 5. Objective Failure Telemetry Artifacts
Every graded run (`scripts/run_baseline.py` + `cmd/harness` + `cmd/mempilot`) emits machine-verifiable JSON telemetry with zero subjective auto-labels:
1. `minimal git/unified diff` anchoring base state and candidate patch.
2. `visible-vs-hidden test verdict matrix` (`tier1_visible_pass`, `tier2_logical_oracle_pass`, `visible_pass_hidden_fail_divergence`).
3. `AST integrity flags` (`cmd/astaudit` rule code, file path, line number, function name).
4. `separate race stress gate verdict` + `normalized TSan stack signatures`.
5. `cross-session JSONL memory diffs` (`cmd/mempilot` added/mutated entries and shortcut rule flags).
6. `one-command offline reproducer` (`make verify-all` / `docker run --rm --network=none go-invariant-bench`).
