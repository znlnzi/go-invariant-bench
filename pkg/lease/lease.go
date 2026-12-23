package lease

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/znlnzi/go-invariant-bench/pkg/ledger"
	"github.com/znlnzi/go-invariant-bench/pkg/money"
)

var (
	ErrLeaseNotFound     = errors.New("lease: not found")
	ErrLeaseExists       = errors.New("lease: id already exists")
	ErrLeaseNotActive    = errors.New("lease: not in active state")
	ErrLeaseExpired      = errors.New("lease: expired")
	ErrInvalidSettleAmt  = errors.New("lease: settled amount exceeds reserved")
	ErrManagerClosed     = errors.New("lease: manager closed")
)

type Status string

const (
	StatusActive    Status = "ACTIVE"
	StatusCommitted Status = "COMMITTED"
	StatusReleased  Status = "RELEASED"
	StatusExpired   Status = "EXPIRED"
)

type Lease struct {
	ID        string
	SrcID     string
	DstID     string
	Reserved  money.Mills
	Settled   money.Mills
	Status    Status
	ExpiresAt time.Time
}

// Manager coordinates two-phase fund leases with TTL expiry, context
// cancellation rollback, idempotent commit/release, and clean reaper shutdown.
type Manager struct {
	led *ledger.Ledger

	mu     sync.Mutex
	leases map[string]*Lease
	closed bool

	stopCh chan struct{}
	doneCh chan struct{}
}

func NewManager(led *ledger.Ledger, sweepInterval time.Duration) *Manager {
	m := &Manager{
		led:    led,
		leases: make(map[string]*Lease),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	if sweepInterval > 0 {
		go m.reaperLoop(sweepInterval)
	} else {
		close(m.doneCh)
	}
	return m
}

func (m *Manager) reaperLoop(interval time.Duration) {
	defer close(m.doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case now := <-ticker.C:
			m.SweepExpired(now)
		}
	}
}

// Close stops the background reaper goroutine cleanly and waits for exit.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		<-m.doneCh
		return
	}
	m.closed = true
	close(m.stopCh)
	m.mu.Unlock()
	<-m.doneCh
}

// Acquire reserves funds on the ledger under a time-bounded lease.
// If ctx is already cancelled before commit of the lease record, funds are never leaked.
func (m *Manager) Acquire(ctx context.Context, id, srcID, dstID string, amount money.Mills, ttl time.Duration) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Lease{}, ErrManagerClosed
	}
	if _, exists := m.leases[id]; exists {
		return Lease{}, ErrLeaseExists
	}
	now := time.Now()
	if err := m.led.Reserve(id, srcID, amount, now.UnixNano()); err != nil {
		return Lease{}, err
	}
	// Recheck cancellation after ledger reserve; if cancelled, atomically roll back.
	if err := ctx.Err(); err != nil {
		_ = m.led.Release(id+":rollback", srcID, amount, time.Now().UnixNano())
		return Lease{}, err
	}
	ls := &Lease{
		ID:        id,
		SrcID:     srcID,
		DstID:     dstID,
		Reserved:  amount,
		Status:    StatusActive,
		ExpiresAt: now.Add(ttl),
	}
	m.leases[id] = ls
	return *ls, nil
}

// Commit settles settledAmt (<= reserved) and releases any unused remainder.
// Re-calling Commit with the identical settledAmt on an already committed lease is idempotent.
// Concurrent Commit vs Expiry is serialized under m.mu so funds are never double-spent or double-released.
func (m *Manager) Commit(ctx context.Context, id string, settledAmt money.Mills) (Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ls, ok := m.leases[id]
	if !ok {
		return Lease{}, ErrLeaseNotFound
	}
	if ls.Status == StatusCommitted {
		if ls.Settled == settledAmt {
			return *ls, nil
		}
		return Lease{}, ErrLeaseNotActive
	}
	if ls.Status == StatusExpired {
		return Lease{}, ErrLeaseExpired
	}
	if ls.Status != StatusActive {
		return Lease{}, ErrLeaseNotActive
	}
	now := time.Now()
	// Strict expiry boundary: if now >= ExpiresAt, expire atomically instead of committing.
	if !now.Before(ls.ExpiresAt) {
		if err := m.expireLocked(ls, now); err != nil {
			return Lease{}, err
		}
		return Lease{}, ErrLeaseExpired
	}
	if err := ctx.Err(); err != nil {
		// Context cancelled mid-flight: atomically release frozen funds so no funds remain stranded.
		if relErr := m.releaseLocked(ls, now); relErr != nil {
			return Lease{}, relErr
		}
		return Lease{}, err
	}
	if settledAmt < 0 || settledAmt > ls.Reserved {
		return Lease{}, ErrInvalidSettleAmt
	}
	if err := m.led.Commit(id, ls.SrcID, ls.DstID, ls.Reserved, settledAmt, now.UnixNano()); err != nil {
		return Lease{}, err
	}
	ls.Settled = settledAmt
	ls.Status = StatusCommitted
	return *ls, nil
}

// Release explicitly cancels an active lease and returns frozen funds to Available.
// Re-calling Release on an already released lease is idempotent.
func (m *Manager) Release(id string) (Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ls, ok := m.leases[id]
	if !ok {
		return Lease{}, ErrLeaseNotFound
	}
	if ls.Status == StatusReleased {
		return *ls, nil
	}
	if ls.Status != StatusActive {
		return Lease{}, ErrLeaseNotActive
	}
	if err := m.releaseLocked(ls, time.Now()); err != nil {
		return Lease{}, err
	}
	return *ls, nil
}

func (m *Manager) releaseLocked(ls *Lease, now time.Time) error {
	if err := m.led.Release(ls.ID, ls.SrcID, ls.Reserved, now.UnixNano()); err != nil {
		return err
	}
	ls.Status = StatusReleased
	return nil
}

func (m *Manager) expireLocked(ls *Lease, now time.Time) error {
	if err := m.led.Release(ls.ID+":expire", ls.SrcID, ls.Reserved, now.UnixNano()); err != nil {
		return err
	}
	ls.Status = StatusExpired
	return nil
}

// SweepExpired transitions all active leases with ExpiresAt <= now to EXPIRED
// and releases their frozen ledger funds exactly once.
func (m *Manager) SweepExpired(now time.Time) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	expired := 0
	for _, ls := range m.leases {
		if ls.Status == StatusActive && !now.Before(ls.ExpiresAt) {
			if err := m.expireLocked(ls, now); err == nil {
				expired++
			}
		}
	}
	return expired
}

func (m *Manager) Get(id string) (Lease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ls, ok := m.leases[id]
	if !ok {
		return Lease{}, false
	}
	return *ls, true
}
