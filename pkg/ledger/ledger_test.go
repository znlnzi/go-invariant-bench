package ledger_test

import (
	"sync"
	"testing"

	"github.com/znlnzi/go-invariant-bench/pkg/ledger"
)

func TestTransferBidirectionalConcurrent(t *testing.T) {
	l := ledger.New()
	if err := l.CreateAccount("acct-a", 1_000_000); err != nil {
		t.Fatalf("create acct-a: %v", err)
	}
	if err := l.CreateAccount("acct-b", 1_000_000); err != nil {
		t.Fatalf("create acct-b: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			if err := l.Transfer("ab", "acct-a", "acct-b", 100, int64(idx)); err != nil {
				t.Errorf("ab transfer failed: %v", err)
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			if err := l.Transfer("ba", "acct-b", "acct-a", 100, int64(idx)); err != nil {
				t.Errorf("ba transfer failed: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if err := l.VerifyConservation(); err != nil {
		t.Fatalf("conservation failed: %v", err)
	}
}

func TestTransferBatchRollbackOnInsufficient(t *testing.T) {
	l := ledger.New()
	_ = l.CreateAccount("a", 500)
	_ = l.CreateAccount("b", 500)
	_ = l.CreateAccount("c", 0)

	err := l.TransferBatch("batch-1", []ledger.Leg{
		{From: "a", To: "c", Amount: 300},
		{From: "a", To: "b", Amount: 400}, // exceeds remaining 200
	}, 1)
	if err != ledger.ErrInsufficientBalance {
		t.Fatalf("expected ErrInsufficientBalance, got %v", err)
	}
	snap, _ := l.Snapshot()
	if snap["a"].Available != 500 || snap["b"].Available != 500 || snap["c"].Available != 0 {
		t.Fatalf("partial state leaked after failed batch: %+v", snap)
	}
	if err := l.VerifyConservation(); err != nil {
		t.Fatalf("conservation failed: %v", err)
	}
}
