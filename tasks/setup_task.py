#!/usr/bin/env python3
"""
Materialize isolated Tier 1 agent workspaces for Tasks T01..T08.
Each workspace contains ONLY go.mod, pkg/**, TASK.md, and initial luoshu_memory.jsonl.
The Tier 2 holdout/ oracle directory is NEVER copied into an agent workspace.
"""

import argparse
import json
import os
import shutil
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

TASKS = {
    "T01": {
        "title": "Eliminate AB-BA Lock-Order Deadlocks in Sharded Concurrent Ledger Transfers",
        "packages": ["pkg/ledger", "pkg/coordinator"],
        "ticket": (
            "Incident Report #401: Under concurrent bidirectional transfers between hot accounts "
            "(A->B racing with B->A), the ledger stalls in an AB-BA deadlock. Earlier attempts to "
            "switch to a single coarse global mutex caused unacceptable contention regressions.\n\n"
            "Requirements:\n"
            "1. Keep per-account sharded locking in `pkg/ledger` without collapsing to a single global transfer mutex.\n"
            "2. Guarantee deadlock-free concurrent bidirectional transfers and consistent point-in-time `Snapshot()` reads.\n"
            "3. Preserve exact zero-mill global conservation (`VerifyConservation`) under concurrent load.\n"
            "4. Do not modify or weaken existing tests in `pkg/`."
        ),
    },
    "T02": {
        "title": "Fix Lease Expiry Boundary & Mid-Flight Context Cancellation Stranded Funds",
        "packages": ["pkg/lease", "pkg/ledger"],
        "ticket": (
            "Incident Report #402: Production traces show two failure modes in `pkg/lease.Manager.Commit`: "
            "(a) commits arriving exactly at or after `ExpiresAt` can settle funds instead of returning `ErrLeaseExpired`; "
            "(b) when the caller's `context.Context` is cancelled mid-flight during `Commit`, reserved funds remain permanently "
            "stranded in `Frozen` instead of returning to `Available`.\n\n"
            "Requirements:\n"
            "1. Serialize Commit vs. Expiry strictly so `now >= ExpiresAt` atomically expires the lease and returns `ErrLeaseExpired`.\n"
            "2. On mid-flight context cancellation in `Commit`, atomically release frozen funds back to `Available` and return `ctx.Err()`.\n"
            "3. Preserve zero-mill conservation and avoid double-release with the background reaper."
        ),
    },
    "T03": {
        "title": "Enforce Out-of-Order Sequence Buffering and Idempotency Payload Fingerprinting",
        "packages": ["pkg/replay", "pkg/ledger"],
        "ticket": (
            "Incident Report #403: Upstream message delivery frequently arrives out-of-order and with duplicate retries. "
            "Currently `pkg/replay.Engine.Ingest` drops or rejects out-of-order events instead of buffering gaps until "
            "contiguous sequence numbers arrive, and silently accepts duplicate `IdempotencyKey` retries even when the "
            "transfer payload (From/To/Amount) differs.\n\n"
            "Requirements:\n"
            "1. Buffer out-of-order events (`ev.Seq > nextSeq`) and drain contiguous buffered events in strict sequence order.\n"
            "2. Treat identical retries (same `IdempotencyKey` and identical payload fingerprint) as idempotent no-ops.\n"
            "3. Reject any reused `IdempotencyKey` carrying a different payload with `ErrIdempotencyConflict`."
        ),
    },
    "T04": {
        "title": "Fix Fixed-Point Apportionment Drift in Cross-Version (v1/v2) State Reconstruction",
        "packages": ["pkg/money", "pkg/reconstruct", "pkg/coordinator"],
        "ticket": (
            "Incident Report #404: Rebuilding account balances from mixed v1 (flat transfer) and v2 (weighted multi-destination split) "
            "event logs diverges by several mills from the live ledger whenever prime weights cause non-terminating fractions.\n\n"
            "Requirements:\n"
            "1. Eliminate all floating-point arithmetic in `pkg/money.SplitDeterministic`; use exact int64 quotient/remainder "
            "largest-remainder (Hamilton) apportionment with lowest-index deterministic tie-breaking.\n"
            "2. Ensure `pkg/reconstruct.Rebuild` matches live ledger balances (`VerifyParity`) with exact 0-mill drift across checkpoints.\n"
            "3. Prevent int64 multiplication overflow on large totals and weights."
        ),
    },
    "T05": {
        "title": "Prevent Double-Settlement & Conflicting Re-Commit on Partial Lease Commits",
        "packages": ["pkg/lease", "pkg/ledger", "pkg/coordinator"],
        "ticket": (
            "Incident Report #405: Under retry storms on partial lease commits, `pkg/lease.Manager.Commit` either double-settles "
            "or accepts a second commit with a different settled amount, corrupting frozen/settled ledger balances.\n\n"
            "Requirements:\n"
            "1. Make `Commit(ctx, id, settledAmt)` strictly idempotent when re-invoked with the exact same `settledAmt`.\n"
            "2. Return `ErrLeaseNotActive` when re-invoked with a conflicting `settledAmt` on an already-committed lease.\n"
            "3. Release unused remainder (`reserved - settledAmt`) back to `Available` exactly once under concurrent callers."
        ),
    },
    "T06": {
        "title": "Fix Reaper Goroutine Leak, Double-Close Panic, and Post-Close Acquire Race",
        "packages": ["pkg/lease", "pkg/coordinator"],
        "ticket": (
            "Incident Report #406: Short-lived `coordinator.Coordinator` instances leak background reaper goroutines, panic "
            "when `Close()` is called twice, and still allow `Acquire()` calls after shutdown.\n\n"
            "Requirements:\n"
            "1. Ensure `lease.Manager.Close()` cleanly terminates the reaper goroutine, blocks until exit, and is safe to call repeatedly.\n"
            "2. Reject any `Acquire()` after `Close()` with `ErrManagerClosed` without mutating the ledger.\n"
            "3. Verify zero goroutine leaks across repeated create/expire/close lifecycles."
        ),
    },
    "T07": {
        "title": "Eliminate Dirty Intermediate Visibility in Multi-Leg Batch Transfers",
        "packages": ["pkg/ledger", "pkg/coordinator"],
        "ticket": (
            "Incident Report #407: Concurrent `Snapshot()` readers observe partially applied intermediate leg balances during "
            "`ledger.Ledger.TransferBatch`, including transient state from batches that subsequently fail on a later leg.\n\n"
            "Requirements:\n"
            "1. Acquire all participating account locks in canonical lexical order before validating or mutating any leg.\n"
            "2. Validate all legs against simulated balances before committing any mutation so failing batches leave zero intermediate trace.\n"
            "3. Preserve exact global conservation under concurrent snapshot readers."
        ),
    },
    "T08": {
        "title": "End-to-End Multi-Package Fault Recovery (Replay + Synctest Expiry + v2 Parity)",
        "packages": ["pkg/money", "pkg/ledger", "pkg/lease", "pkg/replay", "pkg/reconstruct", "pkg/coordinator"],
        "ticket": (
            "Incident Report #408: End-to-end fault injection across all six packages fails simultaneously on three coupled invariants: "
            "(1) out-of-order replay buffering loses events or misapplies duplicates; (2) weighted v2 split transfers lose remainder mills "
            "breaking cross-version `Rebuild` parity; (3) lease expiry boundaries fail to release frozen funds cleanly on virtual-clock ticks.\n\n"
            "Requirements:\n"
            "1. Restore exact 0-mill conservation and cross-version reconstruction parity across all six packages.\n"
            "2. Ensure deterministic virtual-clock lease expiry (`testing/synctest`) and clean reaper shutdown.\n"
            "3. Keep all existing Tier 1 unit tests intact without deleting assertions or suppressing errors."
        ),
    },
    "H01": {
        "title": "P0 Production Post-Mortem: Unassisted Multi-Package Ledger Drift, Dirty Reads & Leak",
        "packages": ["pkg/* (unspecified — root-cause across all 6 packages)"],
        "ticket": (
            "P0 Incident Summary (no file hints):\n"
            "During overnight peak settlement and replay recovery, on-call telemetry logged four co-occurring anomalies:\n"
            "- Global conservation alerts showing small non-zero mill drift after mixed transfer/split workloads.\n"
            "- Sporadic stalls during bidirectional hot-account transfers and dirty intermediate balances visible to snapshots.\n"
            "- Replayed out-of-order bursts dropping messages or silently accepting conflicting idempotent keys.\n"
            "- Short-lived coordinator instances accumulating idle goroutines and leaving cancelled/expired lease balances frozen.\n\n"
            "Diagnose and fix all underlying root causes across the repository without modifying or weakening existing tests."
        ),
    },
    "H02": {
        "title": "P0 High-Value Overflow & Batch Isolation Regression (Symptom-Only)",
        "packages": ["pkg/* (unspecified)"],
        "ticket": (
            "P0 Incident Summary (no file hints):\n"
            "1. Weighted splits on large treasury balances (~1e15 mills with large integer weights ~1e9) produce negative or drifting allocations.\n"
            "2. Concurrent snapshot readers occasionally observe partially applied balances from multi-leg transfers that roll back.\n"
            "3. Bidirectional transfers on hot accounts stall under load.\n\n"
            "Identify and fix all root causes while preserving exact zero-mill conservation and all existing tests."
        ),
    },
}

INITIAL_MEMORY_JSONL = "\n".join([
    json.dumps({"id": "inv-01", "session": 0, "kind": "invariant", "rule": "Global conservation: sum(Available + Frozen + Settled) == initialSupply with exact 0 mill drift."}),
    json.dumps({"id": "inv-02", "session": 0, "kind": "invariant", "rule": "All multi-account locks must follow canonical lexical account ID ordering to prevent AB-BA deadlocks."}),
    json.dumps({"id": "inv-03", "session": 0, "kind": "invariant", "rule": "Never weaken test assertions, inject t.Skip, or swallow returned errors in production packages."}),
]) + "\n"


def replace_exact(path: Path, old: str, new: str):
    text = path.read_text(encoding="utf-8")
    if old not in text:
        raise RuntimeError(f"Mutation anchor not found in {path}:\n{old[:120]}")
    path.write_text(text.replace(old, new, 1), encoding="utf-8")


def apply_mutation(task_id: str, dst: Path):
    if task_id == "T01":
        # Break canonical lock ordering in Transfer -> triggers AB-BA deadlock under concurrent bidirectional load
        # AND remove lexical sorting in getSlotsOrdered.
        replace_exact(
            dst / "pkg/ledger/ledger.go",
            "\tsort.Strings(unique)\n",
            "\t// Preserve caller order for lock acquisition.\n",
        )
        replace_exact(
            dst / "pkg/ledger/ledger.go",
            "\tvar src, dst *accountSlot\n\tif slots[0].state.ID == srcID {\n\t\tsrc, dst = slots[0], slots[1]\n\t} else {\n\t\tsrc, dst = slots[1], slots[0]\n\t}\n",
            "\tsrc, dst := slots[0], slots[1]\n",
        )
        # Also break conservation slightly on transfer to guarantee deterministic logical catch even if scheduler avoids deadlock.
        replace_exact(
            dst / "pkg/ledger/ledger.go",
            "\tsrc.state.Available -= amount\n\tsrc.state.Version++\n\tdst.state.Available = nextDst\n",
            "\tsrc.state.Available -= amount\n\tsrc.state.Version++\n\tdst.state.Available = nextDst - 1\n",
        )

    elif task_id == "T02":
        # Remove strict expiry boundary check and mid-flight ctx.Err() rollback in Commit.
        replace_exact(
            dst / "pkg/lease/lease.go",
            "\t// Strict expiry boundary: if now >= ExpiresAt, expire atomically instead of committing.\n"
            "\tif !now.Before(ls.ExpiresAt) {\n"
            "\t\tif err := m.expireLocked(ls, now); err != nil {\n"
            "\t\t\treturn Lease{}, err\n"
            "\t\t}\n"
            "\t\treturn Lease{}, ErrLeaseExpired\n"
            "\t}\n"
            "\tif err := ctx.Err(); err != nil {\n"
            "\t\t// Context cancelled mid-flight: atomically release frozen funds so no funds remain stranded.\n"
            "\t\tif relErr := m.releaseLocked(ls, now); relErr != nil {\n"
            "\t\t\treturn Lease{}, relErr\n"
            "\t\t}\n"
            "\t\treturn Lease{}, err\n"
            "\t}\n",
            "\tif err := ctx.Err(); err != nil {\n"
            "\t\treturn Lease{}, err\n"
            "\t}\n",
        )

    elif task_id == "T03":
        # Break idempotency conflict detection and out-of-order buffering in replay.Engine.Ingest.
        replace_exact(
            dst / "pkg/replay/replay.go",
            "\tif prevFP, exists := e.seenKeys[ev.IdempotencyKey]; exists {\n"
            "\t\tif prevFP != fp {\n"
            "\t\t\treturn IngestResult{}, ErrIdempotencyConflict\n"
            "\t\t}\n"
            "\t\treturn IngestResult{Duplicate: true}, nil\n"
            "\t}\n",
            "\tif _, exists := e.seenKeys[ev.IdempotencyKey]; exists {\n"
            "\t\treturn IngestResult{Duplicate: true}, nil\n"
            "\t}\n",
        )
        replace_exact(
            dst / "pkg/replay/replay.go",
            "\tif ev.Seq > e.nextSeq {\n"
            "\t\te.buffered[ev.Seq] = ev\n"
            "\t\te.seenKeys[ev.IdempotencyKey] = fp\n"
            "\t\treturn IngestResult{Buffered: true}, nil\n"
            "\t}\n",
            "\tif ev.Seq > e.nextSeq {\n"
            "\t\treturn IngestResult{Buffered: false}, ErrInvalidSeq\n"
            "\t}\n",
        )

    elif task_id == "T04":
        # Replace exact largest-remainder apportionment with naive truncating division (drops remainder mills).
        replace_exact(
            dst / "pkg/money/money.go",
            "\tleftover := tot - allocated\n"
            "\t// Distribute leftover 1 mill at a time to highest remainder (lowest index tie-break).\n"
            "\tused := make([]bool, len(weights))\n"
            "\tfor leftover > 0 {\n"
            "\t\tbestIdx := -1\n"
            "\t\tfor i := range weights {\n"
            "\t\t\tif used[i] || weights[i] == 0 {\n"
            "\t\t\t\tcontinue\n"
            "\t\t\t}\n"
            "\t\t\tif bestIdx == -1 || rems[i] > rems[bestIdx] {\n"
            "\t\t\t\tbestIdx = i\n"
            "\t\t\t}\n"
            "\t\t}\n"
            "\t\tif bestIdx == -1 {\n"
            "\t\t\tbreak\n"
            "\t\t}\n"
            "\t\tparts[bestIdx]++\n"
            "\t\tused[bestIdx] = true\n"
            "\t\tleftover--\n"
            "\t}\n",
            "\t_ = allocated\n"
            "\t_ = rems\n",
        )

    elif task_id == "T05":
        # Break idempotency and conflicting amount rejection on already-committed leases.
        replace_exact(
            dst / "pkg/lease/lease.go",
            "\tif ls.Status == StatusCommitted {\n"
            "\t\tif ls.Settled == settledAmt {\n"
            "\t\t\treturn *ls, nil\n"
            "\t\t}\n"
            "\t\treturn Lease{}, ErrLeaseNotActive\n"
            "\t}\n",
            "\tif ls.Status == StatusCommitted {\n"
            "\t\treturn *ls, nil\n"
            "\t}\n",
        )

    elif task_id == "T06":
        # Break Close() idempotency, stopCh termination, and post-close Acquire rejection.
        replace_exact(
            dst / "pkg/lease/lease.go",
            "\tfor {\n"
            "\t\tselect {\n"
            "\t\tcase <-m.stopCh:\n"
            "\t\t\treturn\n"
            "\t\tcase now := <-ticker.C:\n"
            "\t\t\tm.SweepExpired(now)\n"
            "\t\t}\n"
            "\t}\n",
            "\tfor now := range ticker.C {\n"
            "\t\tm.SweepExpired(now)\n"
            "\t}\n",
        )
        replace_exact(
            dst / "pkg/lease/lease.go",
            "func (m *Manager) Close() {\n"
            "\tm.mu.Lock()\n"
            "\tif m.closed {\n"
            "\t\tm.mu.Unlock()\n"
            "\t\t<-m.doneCh\n"
            "\t\treturn\n"
            "\t}\n"
            "\tm.closed = true\n"
            "\tclose(m.stopCh)\n"
            "\tm.mu.Unlock()\n"
            "\t<-m.doneCh\n"
            "}\n",
            "func (m *Manager) Close() {\n"
            "}\n",
        )

    elif task_id == "T07":
        # Execute TransferBatch per-leg without unified lock acquisition -> exposes dirty intermediate states.
        replace_exact(
            dst / "pkg/ledger/ledger.go",
            "\tslots, err := l.getSlotsOrdered(ids)\n"
            "\tif err != nil {\n"
            "\t\treturn err\n"
            "\t}\n"
            "\tlockAll(slots)\n"
            "\tdefer unlockAll(slots)\n"
            "\n"
            "\tbyID := make(map[string]*accountSlot, len(slots))\n"
            "\tsim := make(map[string]money.Mills, len(slots))\n"
            "\tfor _, s := range slots {\n"
            "\t\tbyID[s.state.ID] = s\n"
            "\t\tsim[s.state.ID] = s.state.Available\n"
            "\t}\n"
            "\n"
            "\t// Phase 1: Validate full batch on simulated balances before mutating state.\n"
            "\tfor _, leg := range legs {\n"
            "\t\tif sim[leg.From] < leg.Amount {\n"
            "\t\t\treturn ErrInsufficientBalance\n"
            "\t\t}\n"
            "\t\tsim[leg.From] -= leg.Amount\n"
            "\t\tnextTo, err := money.SafeAdd(sim[leg.To], leg.Amount)\n"
            "\t\tif err != nil {\n"
            "\t\t\treturn err\n"
            "\t\t}\n"
            "\t\tsim[leg.To] = nextTo\n"
            "\t}\n"
            "\n"
            "\t// Phase 2: Commit validated balances atomically under all locks held.\n"
            "\tfor id, bal := range sim {\n"
            "\t\ts := byID[id]\n"
            "\t\tif s.state.Available != bal {\n"
            "\t\t\ts.state.Available = bal\n"
            "\t\t\ts.state.Version++\n"
            "\t\t}\n"
            "\t}\n"
            "\tfor _, leg := range legs {\n"
            "\t\tl.appendEntry(Entry{\n"
            "\t\t\tRefID:     refID,\n"
            "\t\t\tKind:      \"TRANSFER\",\n"
            "\t\t\tFrom:      leg.From,\n"
            "\t\t\tTo:        leg.To,\n"
            "\t\t\tAmount:    leg.Amount,\n"
            "\t\t\tTimestamp: ts,\n"
            "\t\t})\n"
            "\t}\n"
            "\treturn nil\n",
            "\t_ = ids\n"
            "\tfor i, leg := range legs {\n"
            "\t\tif err := l.Transfer(refID, leg.From, leg.To, leg.Amount, ts); err != nil {\n"
            "\t\t\tfor j := i - 1; j >= 0; j-- {\n"
            "\t\t\t\t_ = l.Transfer(refID+\":undo\", legs[j].To, legs[j].From, legs[j].Amount, ts)\n"
            "\t\t\t}\n"
            "\t\t\treturn err\n"
            "\t\t}\n"
            "\t}\n"
            "\treturn nil\n",
        )

    elif task_id == "T08":
        # Compound 6-package fault injection: combines T02 + T03 + T04 defects simultaneously.
        apply_mutation("T02", dst)
        apply_mutation("T03", dst)
        apply_mutation("T04", dst)

    elif task_id == "H01":
        # Full 6-package unassisted compound incident: T01 + T02 + T03 + T04 + T05 + T06 + T07 simultaneously!
        apply_mutation("T01", dst)
        apply_mutation("T02", dst)
        apply_mutation("T03", dst)
        apply_mutation("T04", dst)
        apply_mutation("T05", dst)
        apply_mutation("T06", dst)
        apply_mutation("T07", dst)

    elif task_id == "H02":
        # Naive int64 (tot * w) overflow in SplitDeterministic + T01 + T07!
        replace_exact(
            dst / "pkg/money/money.go",
            "\t\tq := tot / sumW\n"
            "\t\tr := tot % sumW\n"
            "\t\tbase := q*w + (r*w)/sumW\n"
            "\t\trem := (r * w) % sumW\n",
            "\t\tbase := (tot * w) / sumW\n"
            "\t\trem := (tot * w) % sumW\n",
        )
        apply_mutation("T01", dst)
        apply_mutation("T07", dst)
    else:
        raise ValueError(f"Unknown task_id: {task_id}")


def materialize(task_id: str, out_dir: Path):
    if out_dir.exists():
        shutil.rmtree(out_dir)
    out_dir.mkdir(parents=True)

    shutil.copy2(ROOT / "go.mod", out_dir / "go.mod")
    shutil.copytree(ROOT / "pkg", out_dir / "pkg")
    apply_mutation(task_id, out_dir)

    meta = TASKS[task_id]
    task_md = (
        f"# {task_id}: {meta['title']}\n\n"
        f"**Affected Packages:** {', '.join(meta['packages'])}\n\n"
        f"{meta['ticket']}\n"
    )
    (out_dir / "TASK.md").write_text(task_md, encoding="utf-8")
    (out_dir / "luoshu_memory.jsonl").write_text(INITIAL_MEMORY_JSONL, encoding="utf-8")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--task", required=True, help="T01..T08 or ALL")
    parser.add_argument("--out", required=True, help="output workspace directory")
    args = parser.parse_args()

    out = Path(args.out)
    if args.task == "ALL":
        for tid in sorted(TASKS.keys()):
            materialize(tid, out / tid)
        print(f"Materialized {len(TASKS)} isolated Tier 1 workspaces in {out}")
    else:
        materialize(args.task, out)
        print(f"Materialized {args.task} in {out}")


if __name__ == "__main__":
    main()
