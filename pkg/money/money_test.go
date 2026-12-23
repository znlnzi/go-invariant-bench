package money_test

import (
	"math"
	"testing"

	"github.com/znlnzi/go-invariant-bench/pkg/money"
)

func TestSafeAddOverflow(t *testing.T) {
	if _, err := money.SafeAdd(math.MaxInt64, 1); err != money.ErrOverflow {
		t.Fatalf("expected ErrOverflow, got %v", err)
	}
	got, err := money.SafeAdd(100, 250)
	if err != nil || got != 350 {
		t.Fatalf("expected 350, got %d (err=%v)", got, err)
	}
}

func TestSplitDeterministicConservation(t *testing.T) {
	parts, err := money.SplitDeterministic(100, []int64{1, 1, 1})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(parts) != 3 {
		t.Fatalf("expected 3 parts, got %d", len(parts))
	}
	var sum money.Mills
	for _, p := range parts {
		sum += p
	}
	if sum != 100 {
		t.Fatalf("sum conservation broken: got %d want 100", sum)
	}
	if parts[0] != 34 || parts[1] != 33 || parts[2] != 33 {
		t.Fatalf("deterministic lowest-index tie-break broken: got %v", parts)
	}
}
