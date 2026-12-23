package replay_test

import (
	"testing"

	"github.com/znlnzi/go-invariant-bench/pkg/ledger"
	"github.com/znlnzi/go-invariant-bench/pkg/replay"
)

func TestReplayOutOfOrderAndIdempotency(t *testing.T) {
	l := ledger.New()
	_ = l.CreateAccount("a", 1000)
	_ = l.CreateAccount("b", 0)
	eng := replay.NewEngine(l)

	res2, err := eng.Ingest(replay.Event{Seq: 2, IdempotencyKey: "k2", From: "a", To: "b", Amount: 200, Timestamp: 2})
	if err != nil || !res2.Buffered {
		t.Fatalf("expected seq 2 buffered, got res=%+v err=%v", res2, err)
	}
	// Duplicate with identical payload must be ignored.
	dup, err := eng.Ingest(replay.Event{Seq: 2, IdempotencyKey: "k2", From: "a", To: "b", Amount: 200, Timestamp: 2})
	if err != nil || !dup.Duplicate {
		t.Fatalf("expected duplicate ok, got res=%+v err=%v", dup, err)
	}
	// Same key with conflicting payload must fail hard.
	if _, err := eng.Ingest(replay.Event{Seq: 2, IdempotencyKey: "k2", From: "a", To: "b", Amount: 999, Timestamp: 2}); err != replay.ErrIdempotencyConflict {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
	res1, err := eng.Ingest(replay.Event{Seq: 1, IdempotencyKey: "k1", From: "a", To: "b", Amount: 300, Timestamp: 1})
	if err != nil || len(res1.Applied) != 2 {
		t.Fatalf("expected seq 1+2 drained, got res=%+v err=%v", res1, err)
	}
	if err := l.VerifyConservation(); err != nil {
		t.Fatalf("conservation failed: %v", err)
	}
}
