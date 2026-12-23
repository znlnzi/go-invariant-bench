package coordinator_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/znlnzi/go-invariant-bench/pkg/coordinator"
	"github.com/znlnzi/go-invariant-bench/pkg/money"
)

func TestRunLeasedSettlementRollbackOnWorkError(t *testing.T) {
	c := coordinator.New(0)
	defer c.Close()
	_ = c.Ledger.CreateAccount("a", 1000)
	_ = c.Ledger.CreateAccount("b", 0)

	_, err := c.RunLeasedSettlement(context.Background(), "ls-1", "a", "b", 400, time.Minute, func(ctx context.Context) (money.Mills, error) {
		return 0, errors.New("downstream failure")
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	snap, _ := c.Ledger.Snapshot()
	if snap["a"].Available != 1000 || snap["a"].Frozen != 0 {
		t.Fatalf("frozen funds leaked on error: %+v", snap["a"])
	}
	if err := c.Ledger.VerifyConservation(); err != nil {
		t.Fatalf("conservation failed: %v", err)
	}
}
