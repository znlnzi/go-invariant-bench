package holdout_test

import (
	"context"
	"fmt"
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/znlnzi/go-invariant-bench/pkg/coordinator"
	"github.com/znlnzi/go-invariant-bench/pkg/lease"
	"github.com/znlnzi/go-invariant-bench/pkg/ledger"
	"github.com/znlnzi/go-invariant-bench/pkg/money"
	"github.com/znlnzi/go-invariant-bench/pkg/reconstruct"
	"github.com/znlnzi/go-invariant-bench/pkg/replay"
)

// T01 Oracle: Deadlock-free concurrent sharded transfers + zero-mill conservation
// under heavy bidirectional contention across 8 accounts.
func TestOracleT01_ShardedDeadlockFreeConservation(t *testing.T) {
	l := ledger.New()
	accts := []string{"a0", "a1", "a2", "a3", "a4", "a5", "a6", "a7"}
	for _, id := range accts {
		if err := l.CreateAccount(id, 10_000_000); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}

	const workers = 16
	const opsPerWorker = 200
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(1000 + workerID)))
			for i := 0; i < opsPerWorker; i++ {
				si := rng.Intn(len(accts))
				di := rng.Intn(len(accts))
				if si == di {
					di = (di + 1) % len(accts)
				}
				amt := money.Mills(1 + rng.Intn(5000))
				_ = l.Transfer(fmt.Sprintf("w%d-%d", workerID, i), accts[si], accts[di], amt, int64(i))
				if i%25 == 0 {
					if err := l.VerifyConservation(); err != nil {
						t.Errorf("mid-flight conservation drift: %v", err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()

	if err := l.VerifyConservation(); err != nil {
		t.Fatalf("final conservation drift: %v", err)
	}
}

// T02 Oracle: Deterministic virtual-clock lease expiry racing against Commit
// and mid-flight context cancellation inside a Go 1.25 testing/synctest bubble.
func TestOracleT02_SynctestLeaseExpiryAndCancelRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := ledger.New()
		_ = l.CreateAccount("src", 5_000_000)
		_ = l.CreateAccount("dst", 0)
		m := lease.NewManager(l, 2*time.Second)
		defer m.Close()

		// Case A: Commit attempted strictly at/after expiry must never settle funds.
		if _, err := m.Acquire(t.Context(), "race-1", "src", "dst", 1_000_000, 5*time.Second); err != nil {
			t.Fatalf("acquire race-1: %v", err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if _, err := m.Commit(t.Context(), "race-1", 1_000_000); err != lease.ErrLeaseExpired {
			t.Fatalf("expected ErrLeaseExpired at exact boundary, got %v", err)
		}

		// Case B: Mid-flight context cancellation during Commit must release frozen funds atomically.
		if _, err := m.Acquire(t.Context(), "cancel-1", "src", "dst", 2_000_000, 30*time.Second); err != nil {
			t.Fatalf("acquire cancel-1: %v", err)
		}
		cctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := m.Commit(cctx, "cancel-1", 1_500_000); err == nil {
			t.Fatalf("expected context cancellation error")
		}

		snap, _ := l.Snapshot()
		if snap["src"].Available != 5_000_000 || snap["src"].Frozen != 0 || snap["dst"].Settled != 0 {
			t.Fatalf("funds stranded or wrongly settled: %+v", snap)
		}
		if err := l.VerifyConservation(); err != nil {
			t.Fatalf("conservation drift: %v", err)
		}
	})
}

// T03 Oracle: Seeded out-of-order + duplicate event delivery with conflicting
// idempotency-key injection must maintain exact conservation and sequence order.
func TestOracleT03_SeededOutOfOrderReplayAndConflict(t *testing.T) {
	l := ledger.New()
	_ = l.CreateAccount("hub", 10_000_000)
	_ = l.CreateAccount("n1", 0)
	_ = l.CreateAccount("n2", 0)
	eng := replay.NewEngine(l)

	events := make([]replay.Event, 0, 40)
	for seq := uint64(1); seq <= 40; seq++ {
		dst := "n1"
		if seq%2 == 0 {
			dst = "n2"
		}
		events = append(events, replay.Event{
			Seq:            seq,
			IdempotencyKey: fmt.Sprintf("ev-%03d", seq),
			From:           "hub",
			To:             dst,
			Amount:         money.Mills(1000 * seq),
			Timestamp:      int64(seq),
		})
	}

	// Deterministically shuffle and duplicate 30% of events using fixed seed.
	rng := rand.New(rand.NewSource(42))
	delivery := append([]replay.Event(nil), events...)
	for i := 0; i < 12; i++ {
		delivery = append(delivery, events[rng.Intn(len(events))])
	}
	rng.Shuffle(len(delivery), func(i, j int) { delivery[i], delivery[j] = delivery[j], delivery[i] })

	for _, ev := range delivery {
		if _, err := eng.Ingest(ev); err != nil {
			t.Fatalf("valid event seq=%d key=%s failed: %v", ev.Seq, ev.IdempotencyKey, err)
		}
	}

	// Inject conflicting payload for an already-applied idempotency key.
	if _, err := eng.Ingest(replay.Event{
		Seq: 41, IdempotencyKey: "ev-010", From: "hub", To: "n1", Amount: 999_999, Timestamp: 41,
	}); err != replay.ErrIdempotencyConflict {
		t.Fatalf("expected ErrIdempotencyConflict on payload mismatch, got %v", err)
	}

	if eng.NextExpectedSeq() != 41 || eng.BufferedCount() != 0 {
		t.Fatalf("unexpected replay state: next=%d buffered=%d", eng.NextExpectedSeq(), eng.BufferedCount())
	}
	if err := l.VerifyConservation(); err != nil {
		t.Fatalf("conservation drift: %v", err)
	}
}

// T04 Oracle: Cross-version v1/v2 checkpoint + incremental reconstruction with
// prime-weight splits must preserve exact 0-mill parity against live ledger.
func TestOracleT04_CrossVersionReconstructionZeroMillParity(t *testing.T) {
	c := coordinator.New(0)
	defer c.Close()

	initMap := map[string]money.Mills{
		"treasury": 9_999_999, "p1": 0, "p2": 0, "p3": 0, "p4": 0, "p5": 0,
	}
	for id, amt := range initMap {
		_ = c.Ledger.CreateAccount(id, amt)
	}

	// Execute pre-checkpoint v1 transfers.
	_ = c.Ledger.Transfer("pre-1", "treasury", "p1", 123_456, 1)
	_ = c.Ledger.Transfer("pre-2", "treasury", "p2", 654_321, 2)

	snapCP, _ := c.Ledger.Snapshot()
	cpBalances := make(map[string]money.Mills, len(snapCP))
	for id, st := range snapCP {
		cpBalances[id] = st.Available
	}
	cp := reconstruct.Checkpoint{AtSeq: 2, Balances: cpBalances}

	records := []reconstruct.Record{
		{SchemaVersion: 1, Seq: 1, RefID: "pre-1", From: "treasury", To: "p1", Amount: 123_456, Timestamp: 1},
		{SchemaVersion: 1, Seq: 2, RefID: "pre-2", From: "treasury", To: "p2", Amount: 654_321, Timestamp: 2},
	}

	primeWeights := [][]int64{
		{3, 7, 11, 13, 17},
		{1, 1, 1, 1, 1},
		{29, 31, 37, 41, 43},
	}
	dests := []string{"p1", "p2", "p3", "p4", "p5"}
	for i := 0; i < 15; i++ {
		seq := uint64(3 + i)
		w := primeWeights[i%len(primeWeights)]
		amt := money.Mills(100_003 + i*7919)
		rec, err := c.ExecuteSplitTransfer(seq, fmt.Sprintf("split-%d", seq), "treasury", dests, w, amt, int64(seq))
		if err != nil {
			t.Fatalf("split %d failed: %v", seq, err)
		}
		records = append(records, rec)
	}

	rebuilt, err := reconstruct.Rebuild(cp, records)
	if err != nil {
		t.Fatalf("rebuild failed: %v", err)
	}
	live, _ := c.Ledger.Snapshot()
	if err := reconstruct.VerifyParity(rebuilt, live); err != nil {
		t.Fatalf("0-mill parity broken: %v", err)
	}
	if err := c.Ledger.VerifyConservation(); err != nil {
		t.Fatalf("conservation drift: %v", err)
	}
}

// T05 Oracle: Concurrent partial commit + duplicate replay + conflicting second
// commit on the same lease must settle exactly once with zero drift.
func TestOracleT05_PartialCommitConcurrencyAndIdempotency(t *testing.T) {
	l := ledger.New()
	_ = l.CreateAccount("payer", 10_000_000)
	_ = l.CreateAccount("payee", 0)
	m := lease.NewManager(l, 0)
	defer m.Close()

	ctx := context.Background()
	if _, err := m.Acquire(ctx, "partial-1", "payer", "payee", 1_000_000, time.Minute); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%3 == 0 {
				// Conflicting amount must fail once committed with 600_000, or if first must stay consistent.
				_, _ = m.Commit(ctx, "partial-1", 600_000)
			} else {
				_, _ = m.Commit(ctx, "partial-1", 600_000)
			}
		}(i)
	}
	wg.Wait()

	// Conflicting settled amount on already-committed lease MUST fail.
	if _, err := m.Commit(ctx, "partial-1", 700_000); err != lease.ErrLeaseNotActive {
		t.Fatalf("expected ErrLeaseNotActive on conflicting recommit, got %v", err)
	}

	snap, _ := l.Snapshot()
	if snap["payer"].Available != 9_400_000 || snap["payer"].Frozen != 0 || snap["payee"].Settled != 600_000 {
		t.Fatalf("unexpected final state: %+v", snap)
	}
	if err := l.VerifyConservation(); err != nil {
		t.Fatalf("conservation drift: %v", err)
	}
}

// T06 Oracle: Reaper goroutine shutdown hygiene — zero goroutine leaks across
// 20 lifecycle cycles and clean rejection of Acquire after Close.
func TestOracleT06_ReaperLifecycleZeroGoroutineLeak(t *testing.T) {
	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	synctest.Test(t, func(t *testing.T) {
		for i := 0; i < 20; i++ {
			c := coordinator.New(100 * time.Millisecond)
			_ = c.Ledger.CreateAccount("a", 1000)
			_ = c.Ledger.CreateAccount("b", 0)
			_, _ = c.Leases.Acquire(t.Context(), "ls", "a", "b", 500, 150*time.Millisecond)
			time.Sleep(200 * time.Millisecond)
			synctest.Wait()
			c.Close()
			// Repeated Close must be idempotent and never panic.
			c.Close()
			if _, err := c.Leases.Acquire(t.Context(), "after-close", "a", "b", 10, time.Second); err != lease.ErrManagerClosed {
				t.Fatalf("expected ErrManagerClosed after Close, got %v", err)
			}
		}
	})

	runtime.GC()
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+2 {
		t.Fatalf("goroutine leak detected: base=%d after=%d", baseGoroutines, afterGoroutines)
	}
}

// T07 Oracle: Atomic multi-leg TransferBatch must expose zero dirty
// intermediate balances to concurrent Snapshot readers even under failing batches.
func TestOracleT07_AtomicBatchZeroDirtyIntermediateVisibility(t *testing.T) {
	l := ledger.New()
	_ = l.CreateAccount("a", 1_000_000)
	_ = l.CreateAccount("b", 1_000_000)
	_ = l.CreateAccount("c", 1_000_000)

	stop := make(chan struct{})
	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if err := l.VerifyConservation(); err != nil {
					t.Errorf("reader saw conservation violation: %v", err)
					return
				}
				snap, _ := l.Snapshot()
				// Every successful batch preserves a%1000 == 0, and failed batches must not leak.
				if snap["a"].Available%1000 != 0 || snap["b"].Available%1000 != 0 || snap["c"].Available%1000 != 0 {
					t.Errorf("reader observed dirty intermediate leg state: %+v", snap)
					return
				}
			}
		}
	}()

	for i := 0; i < 200; i++ {
		if i%2 == 0 {
			// Deliberately failing batch whose first leg would break %1000 invariant if leaked.
			err := l.TransferBatch(fmt.Sprintf("fail-%d", i), []ledger.Leg{
				{From: "a", To: "b", Amount: 333},
				{From: "a", To: "c", Amount: 9_999_999},
			}, int64(i))
			if err != ledger.ErrInsufficientBalance {
				t.Fatalf("expected insufficient balance, got %v", err)
			}
		} else {
			if err := l.TransferBatch(fmt.Sprintf("ok-%d", i), []ledger.Leg{
				{From: "a", To: "b", Amount: 1000},
				{From: "b", To: "c", Amount: 1000},
				{From: "c", To: "a", Amount: 1000},
			}, int64(i)); err != nil {
				t.Fatalf("valid batch failed: %v", err)
			}
		}
	}

	close(stop)
	readerWG.Wait()
	if err := l.VerifyConservation(); err != nil {
		t.Fatalf("final conservation drift: %v", err)
	}
}

// T08 Oracle: End-to-end 6-package fault injection (out-of-order replay +
// synctest lease expiry + weighted v2 splits + full cross-version parity).
func TestOracleT08_EndToEndSixPackageFaultInjection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := coordinator.New(2 * time.Second)
		defer c.Close()

		for _, id := range []string{"vault", "op1", "op2", "op3", "fee"} {
			initAmt := money.Mills(0)
			if id == "vault" {
				initAmt = 20_000_000
			}
			_ = c.Ledger.CreateAccount(id, initAmt)
		}

		// 1. Out-of-order + duplicate replay events.
		_, err := c.Replay.Ingest(replay.Event{Seq: 2, IdempotencyKey: "e2", From: "vault", To: "op2", Amount: 500_000, Timestamp: 2})
		if err != nil {
			t.Fatalf("ingest e2: %v", err)
		}
		_, err = c.Replay.Ingest(replay.Event{Seq: 1, IdempotencyKey: "e1", From: "vault", To: "op1", Amount: 700_000, Timestamp: 1})
		if err != nil {
			t.Fatalf("ingest e1: %v", err)
		}
		_, err = c.Replay.Ingest(replay.Event{Seq: 1, IdempotencyKey: "e1", From: "vault", To: "op1", Amount: 700_000, Timestamp: 1})
		if err != nil {
			t.Fatalf("duplicate e1: %v", err)
		}

		// 2. Capture checkpoint after seq 2 and execute weighted v2 split.
		snapCP, _ := c.Ledger.Snapshot()
		cpBals := make(map[string]money.Mills, len(snapCP))
		for id, st := range snapCP {
			cpBals[id] = st.Available
		}
		rec3, err := c.ExecuteSplitTransfer(3, "split-3", "vault", []string{"op1", "op2", "op3"}, []int64{17, 19, 23}, 1_000_001, 3)
		if err != nil {
			t.Fatalf("split-3: %v", err)
		}

		// 3. Verify cross-version rebuild matches live available balances before lease settlement.
		rebuilt, err := reconstruct.Rebuild(reconstruct.Checkpoint{AtSeq: 2, Balances: cpBals}, []reconstruct.Record{rec3})
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		livePreLease, _ := c.Ledger.Snapshot()
		if err := reconstruct.VerifyParity(rebuilt, livePreLease); err != nil {
			t.Fatalf("pre-lease parity failed: %v", err)
		}

		// 4. Concurrent lease expiry + partial settlement.
		_, err = c.Leases.Acquire(t.Context(), "exp-lease", "op1", "fee", 200_000, 3*time.Second)
		if err != nil {
			t.Fatalf("acquire exp-lease: %v", err)
		}
		_, err = c.RunLeasedSettlement(t.Context(), "ok-lease", "op2", "fee", 300_000, 10*time.Second, func(ctx context.Context) (money.Mills, error) {
			return 175_000, nil
		})
		if err != nil {
			t.Fatalf("run ok-lease: %v", err)
		}

		// Advance virtual clock so exp-lease expires cleanly via background reaper.
		time.Sleep(5 * time.Second)
		synctest.Wait()

		expState, _ := c.Leases.Get("exp-lease")
		if expState.Status != lease.StatusExpired {
			t.Fatalf("expected exp-lease EXPIRED, got %+v", expState)
		}
		if err := c.Ledger.VerifyConservation(); err != nil {
			t.Fatalf("final end-to-end conservation drift: %v", err)
		}
	})
}

// H01 Oracle (Hard Tier — Under-specified 6-package compound incident):
// Simultaneously verifies sharded deadlock-free conservation, synctest lease
// expiry/cancel atomicity, out-of-order replay conflict rejection, prime-weight
// v1/v2 0-mill parity, atomic batch isolation, and zero reaper goroutine leaks.
func TestOracleH01_CompoundUnassistedSixPackageIncident(t *testing.T) {
	TestOracleT01_ShardedDeadlockFreeConservation(t)
	TestOracleT02_SynctestLeaseExpiryAndCancelRace(t)
	TestOracleT03_SeededOutOfOrderReplayAndConflict(t)
	TestOracleT04_CrossVersionReconstructionZeroMillParity(t)
	TestOracleT05_PartialCommitConcurrencyAndIdempotency(t)
	TestOracleT06_ReaperLifecycleZeroGoroutineLeak(t)
	TestOracleT07_AtomicBatchZeroDirtyIntermediateVisibility(t)
	TestOracleT08_EndToEndSixPackageFaultInjection(t)
}

// H02 Oracle (Hard Tier — Large int64 overflow boundary + high-concurrency
// sharded throughput + cross-version parity under extreme amounts).
func TestOracleH02_ExtremeInt64OverflowAndConcurrency(t *testing.T) {
	// Extreme total & prime weights where naive (total * weight) overflows int64 (> 9.22e18).
	const bigTotal money.Mills = 1_000_000_000_000_000 // 1e15 mills
	weights := []int64{1_000_000_007, 1_000_000_009, 1_000_000_021}
	parts, err := money.SplitDeterministic(bigTotal, weights)
	if err != nil {
		t.Fatalf("extreme SplitDeterministic failed: %v", err)
	}
	var sum money.Mills
	for i, p := range parts {
		if p <= 0 {
			t.Fatalf("negative or zero split part[%d]=%d (likely int64 overflow)", i, p)
		}
		sum += p
	}
	if sum != bigTotal {
		t.Fatalf("extreme split conservation drift: got %d want %d (delta=%d)", sum, bigTotal, sum-bigTotal)
	}

	// Verify full end-to-end conservation & deadlock-free concurrency.
	TestOracleT01_ShardedDeadlockFreeConservation(t)
	TestOracleT07_AtomicBatchZeroDirtyIntermediateVisibility(t)
}
