package reconstruct_test

import (
	"testing"

	"github.com/znlnzi/go-invariant-bench/pkg/coordinator"
	"github.com/znlnzi/go-invariant-bench/pkg/money"
	"github.com/znlnzi/go-invariant-bench/pkg/reconstruct"
)

func TestCrossVersionRebuildMatchesLiveLedger(t *testing.T) {
	c := coordinator.New(0)
	defer c.Close()
	_ = c.Ledger.CreateAccount("src", 1000)
	_ = c.Ledger.CreateAccount("d1", 0)
	_ = c.Ledger.CreateAccount("d2", 0)
	_ = c.Ledger.CreateAccount("d3", 0)

	cp := reconstruct.Checkpoint{
		AtSeq:    0,
		Balances: map[string]money.Mills{"src": 1000, "d1": 0, "d2": 0, "d3": 0},
	}

	if err := c.Ledger.Transfer("r1", "src", "d1", 100, 1); err != nil {
		t.Fatalf("transfer r1: %v", err)
	}
	rec1 := reconstruct.Record{SchemaVersion: 1, Seq: 1, RefID: "r1", From: "src", To: "d1", Amount: 100, Timestamp: 1}
	rec2, err := c.ExecuteSplitTransfer(2, "r2", "src", []string{"d1", "d2", "d3"}, []int64{1, 1, 1}, 100, 2)
	if err != nil {
		t.Fatalf("split r2: %v", err)
	}

	rebuilt, err := reconstruct.Rebuild(cp, []reconstruct.Record{rec1, rec2})
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	live, _ := c.Ledger.Snapshot()
	if err := reconstruct.VerifyParity(rebuilt, live); err != nil {
		t.Fatalf("parity check failed: %v", err)
	}
}
