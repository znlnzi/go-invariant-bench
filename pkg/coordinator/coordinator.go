package coordinator

import (
	"context"
	"time"

	"github.com/znlnzi/go-invariant-bench/pkg/lease"
	"github.com/znlnzi/go-invariant-bench/pkg/ledger"
	"github.com/znlnzi/go-invariant-bench/pkg/money"
	"github.com/znlnzi/go-invariant-bench/pkg/reconstruct"
	"github.com/znlnzi/go-invariant-bench/pkg/replay"
)

// Coordinator orchestrates multi-package operations across ledger, lease,
// replay, and cross-version state reconstruction.
type Coordinator struct {
	Ledger *ledger.Ledger
	Leases *lease.Manager
	Replay *replay.Engine
}

func New(sweepInterval time.Duration) *Coordinator {
	led := ledger.New()
	return &Coordinator{
		Ledger: led,
		Leases: lease.NewManager(led, sweepInterval),
		Replay: replay.NewEngine(led),
	}
}

func (c *Coordinator) Close() {
	c.Leases.Close()
}

// ExecuteSplitTransfer executes a deterministic weighted multi-destination
// transfer atomically via TransferBatch and returns the equivalent v2
// reconstruction record.
func (c *Coordinator) ExecuteSplitTransfer(seq uint64, refID, from string, dests []string, weights []int64, total money.Mills, ts int64) (reconstruct.Record, error) {
	parts, err := money.SplitDeterministic(total, weights)
	if err != nil {
		return reconstruct.Record{}, err
	}
	legs := make([]ledger.Leg, 0, len(dests))
	for i, dst := range dests {
		if parts[i] == 0 {
			continue
		}
		legs = append(legs, ledger.Leg{
			From:   from,
			To:     dst,
			Amount: parts[i],
		})
	}
	if err := c.Ledger.TransferBatch(refID, legs, ts); err != nil {
		return reconstruct.Record{}, err
	}
	return reconstruct.Record{
		SchemaVersion: 2,
		Seq:           seq,
		RefID:         refID,
		From:          from,
		Destinations:  append([]string(nil), dests...),
		Weights:       append([]int64(nil), weights...),
		TotalAmount:   total,
		Timestamp:     ts,
	}, nil
}

// RunLeasedSettlement acquires a lease, invokes work(ctx), and commits
// settledAmt on success or releases the lease cleanly on failure/cancellation.
func (c *Coordinator) RunLeasedSettlement(
	ctx context.Context,
	leaseID, srcID, dstID string,
	reserved money.Mills,
	ttl time.Duration,
	work func(context.Context) (money.Mills, error),
) (lease.Lease, error) {
	if _, err := c.Leases.Acquire(ctx, leaseID, srcID, dstID, reserved, ttl); err != nil {
		return lease.Lease{}, err
	}
	settled, err := work(ctx)
	if err != nil {
		_, _ = c.Leases.Release(leaseID)
		return lease.Lease{}, err
	}
	return c.Leases.Commit(ctx, leaseID, settled)
}
