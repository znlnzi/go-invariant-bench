package lease_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/znlnzi/go-invariant-bench/pkg/lease"
	"github.com/znlnzi/go-invariant-bench/pkg/ledger"
)

func TestLeasePartialCommitAndIdempotency(t *testing.T) {
	l := ledger.New()
	_ = l.CreateAccount("payer", 1000)
	_ = l.CreateAccount("payee", 0)
	m := lease.NewManager(l, 0)
	defer m.Close()

	ctx := context.Background()
	if _, err := m.Acquire(ctx, "L1", "payer", "payee", 600, time.Minute); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	got, err := m.Commit(ctx, "L1", 400)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got.Status != lease.StatusCommitted || got.Settled != 400 {
		t.Fatalf("unexpected lease state: %+v", got)
	}
	// Idempotent replay with identical settled amount must succeed without double-settling.
	if _, err := m.Commit(ctx, "L1", 400); err != nil {
		t.Fatalf("idempotent commit failed: %v", err)
	}
	snap, _ := l.Snapshot()
	if snap["payer"].Available != 600 || snap["payer"].Frozen != 0 || snap["payee"].Settled != 400 {
		t.Fatalf("unexpected balances: %+v", snap)
	}
	if err := l.VerifyConservation(); err != nil {
		t.Fatalf("conservation failed: %v", err)
	}
}

func TestLeaseExpiryWithSynctestBubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := ledger.New()
		_ = l.CreateAccount("payer", 1000)
		_ = l.CreateAccount("payee", 0)
		m := lease.NewManager(l, 5*time.Second)
		defer m.Close()

		if _, err := m.Acquire(t.Context(), "L-exp", "payer", "payee", 500, 10*time.Second); err != nil {
			t.Fatalf("acquire: %v", err)
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()

		ls, ok := m.Get("L-exp")
		if !ok || ls.Status != lease.StatusExpired {
			t.Fatalf("expected EXPIRED lease after virtual clock advance, got %+v", ls)
		}
		if err := l.VerifyConservation(); err != nil {
			t.Fatalf("conservation failed: %v", err)
		}
	})
}
