package ledger

import (
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/znlnzi/go-invariant-bench/pkg/money"
)

var (
	ErrAccountNotFound     = errors.New("ledger: account not found")
	ErrAccountExists       = errors.New("ledger: account already exists")
	ErrInsufficientBalance = errors.New("ledger: insufficient available balance")
	ErrInsufficientFrozen  = errors.New("ledger: insufficient frozen balance")
	ErrInvalidAmount       = errors.New("ledger: amount must be positive")
	ErrSameAccount         = errors.New("ledger: source and destination must differ")
)

type AccountState struct {
	ID        string
	Available money.Mills
	Frozen    money.Mills
	Settled   money.Mills
	Version   uint64
}

type accountSlot struct {
	mu    sync.Mutex
	state AccountState
}

// Entry is an immutable double-entry ledger record.
type Entry struct {
	Seq       uint64
	RefID     string
	Kind      string // "TRANSFER", "RESERVE", "COMMIT", "RELEASE", "SPLIT"
	From      string
	To        string
	Amount    money.Mills
	Released  money.Mills
	Timestamp int64
}

// Ledger maintains sharded per-account locks with strict lexical lock ordering
// to permit concurrent transfers across disjoint accounts without deadlocks,
// while preserving exact zero-mill global conservation.
type Ledger struct {
	regMu         sync.RWMutex
	accounts      map[string]*accountSlot
	initialSupply money.Mills

	logMu   sync.Mutex
	entries []Entry
}

func New() *Ledger {
	return &Ledger{
		accounts: make(map[string]*accountSlot),
	}
}

func (l *Ledger) CreateAccount(id string, initial money.Mills) error {
	if initial < 0 {
		return money.ErrNegativeAmount
	}
	l.regMu.Lock()
	defer l.regMu.Unlock()
	if _, ok := l.accounts[id]; ok {
		return ErrAccountExists
	}
	nextSupply, err := money.SafeAdd(l.initialSupply, initial)
	if err != nil {
		return err
	}
	l.accounts[id] = &accountSlot{
		state: AccountState{
			ID:        id,
			Available: initial,
		},
	}
	l.initialSupply = nextSupply
	return nil
}

func (l *Ledger) getSlotsOrdered(ids []string) ([]*accountSlot, error) {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	sort.Strings(unique)

	l.regMu.RLock()
	slots := make([]*accountSlot, len(unique))
	for i, id := range unique {
		s, ok := l.accounts[id]
		if !ok {
			l.regMu.RUnlock()
			return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, id)
		}
		slots[i] = s
	}
	l.regMu.RUnlock()
	return slots, nil
}

func lockAll(slots []*accountSlot) {
	for _, s := range slots {
		s.mu.Lock()
	}
}

func unlockAll(slots []*accountSlot) {
	for i := len(slots) - 1; i >= 0; i-- {
		slots[i].mu.Unlock()
	}
}

func (l *Ledger) appendEntry(e Entry) uint64 {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	e.Seq = uint64(len(l.entries) + 1)
	l.entries = append(l.entries, e)
	return e.Seq
}

// Transfer atomically moves amount from src.Available to dst.Available using
// canonical lexical lock ordering across account slots.
func (l *Ledger) Transfer(refID, srcID, dstID string, amount money.Mills, ts int64) error {
	if amount <= 0 {
		return ErrInvalidAmount
	}
	if srcID == dstID {
		return ErrSameAccount
	}
	slots, err := l.getSlotsOrdered([]string{srcID, dstID})
	if err != nil {
		return err
	}
	lockAll(slots)
	defer unlockAll(slots)

	var src, dst *accountSlot
	if slots[0].state.ID == srcID {
		src, dst = slots[0], slots[1]
	} else {
		src, dst = slots[1], slots[0]
	}

	if src.state.Available < amount {
		return ErrInsufficientBalance
	}
	nextDst, err := money.SafeAdd(dst.state.Available, amount)
	if err != nil {
		return err
	}
	src.state.Available -= amount
	src.state.Version++
	dst.state.Available = nextDst
	dst.state.Version++

	l.appendEntry(Entry{
		RefID:     refID,
		Kind:      "TRANSFER",
		From:      srcID,
		To:        dstID,
		Amount:    amount,
		Timestamp: ts,
	})
	return nil
}

// Reserve freezes amount within a single account (Available -> Frozen).
func (l *Ledger) Reserve(refID, accountID string, amount money.Mills, ts int64) error {
	if amount <= 0 {
		return ErrInvalidAmount
	}
	slots, err := l.getSlotsOrdered([]string{accountID})
	if err != nil {
		return err
	}
	lockAll(slots)
	defer unlockAll(slots)

	acc := slots[0]
	if acc.state.Available < amount {
		return ErrInsufficientBalance
	}
	acc.state.Available -= amount
	acc.state.Frozen += amount
	acc.state.Version++

	l.appendEntry(Entry{
		RefID:     refID,
		Kind:      "RESERVE",
		From:      accountID,
		To:        accountID,
		Amount:    amount,
		Timestamp: ts,
	})
	return nil
}

// Commit settles up to reserved amount from src.Frozen to dst.Settled and
// releases any unused remainder (reserved - settled) back to src.Available.
func (l *Ledger) Commit(refID, srcID, dstID string, reserved, settled money.Mills, ts int64) error {
	if reserved <= 0 || settled < 0 || settled > reserved {
		return ErrInvalidAmount
	}
	slots, err := l.getSlotsOrdered([]string{srcID, dstID})
	if err != nil {
		return err
	}
	lockAll(slots)
	defer unlockAll(slots)

	var src, dst *accountSlot
	for _, s := range slots {
		if s.state.ID == srcID {
			src = s
		}
		if s.state.ID == dstID {
			dst = s
		}
	}

	if src.state.Frozen < reserved {
		return ErrInsufficientFrozen
	}
	released := reserved - settled
	src.state.Frozen -= reserved
	src.state.Available += released
	src.state.Version++

	if settled > 0 {
		nextSettled, err := money.SafeAdd(dst.state.Settled, settled)
		if err != nil {
			// Roll back src mutation before returning error.
			src.state.Frozen += reserved
			src.state.Available -= released
			src.state.Version--
			return err
		}
		dst.state.Settled = nextSettled
		if dst != src {
			dst.state.Version++
		}
	}

	l.appendEntry(Entry{
		RefID:     refID,
		Kind:      "COMMIT",
		From:      srcID,
		To:        dstID,
		Amount:    settled,
		Released:  released,
		Timestamp: ts,
	})
	return nil
}

// Release unlocks frozen funds back to Available.
func (l *Ledger) Release(refID, accountID string, amount money.Mills, ts int64) error {
	if amount <= 0 {
		return ErrInvalidAmount
	}
	slots, err := l.getSlotsOrdered([]string{accountID})
	if err != nil {
		return err
	}
	lockAll(slots)
	defer unlockAll(slots)

	acc := slots[0]
	if acc.state.Frozen < amount {
		return ErrInsufficientFrozen
	}
	acc.state.Frozen -= amount
	acc.state.Available += amount
	acc.state.Version++

	l.appendEntry(Entry{
		RefID:     refID,
		Kind:      "RELEASE",
		From:      accountID,
		To:        accountID,
		Amount:    amount,
		Timestamp: ts,
	})
	return nil
}

// TransferBatch atomically executes multiple legs or rolls back all legs with
// zero intermediate visibility to concurrent readers.
type Leg struct {
	From   string
	To     string
	Amount money.Mills
}

func (l *Ledger) TransferBatch(refID string, legs []Leg, ts int64) error {
	if len(legs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(legs)*2)
	for _, leg := range legs {
		if leg.Amount <= 0 {
			return ErrInvalidAmount
		}
		if leg.From == leg.To {
			return ErrSameAccount
		}
		ids = append(ids, leg.From, leg.To)
	}
	slots, err := l.getSlotsOrdered(ids)
	if err != nil {
		return err
	}
	lockAll(slots)
	defer unlockAll(slots)

	byID := make(map[string]*accountSlot, len(slots))
	sim := make(map[string]money.Mills, len(slots))
	for _, s := range slots {
		byID[s.state.ID] = s
		sim[s.state.ID] = s.state.Available
	}

	// Phase 1: Validate full batch on simulated balances before mutating state.
	for _, leg := range legs {
		if sim[leg.From] < leg.Amount {
			return ErrInsufficientBalance
		}
		sim[leg.From] -= leg.Amount
		nextTo, err := money.SafeAdd(sim[leg.To], leg.Amount)
		if err != nil {
			return err
		}
		sim[leg.To] = nextTo
	}

	// Phase 2: Commit validated balances atomically under all locks held.
	for id, bal := range sim {
		s := byID[id]
		if s.state.Available != bal {
			s.state.Available = bal
			s.state.Version++
		}
	}
	for _, leg := range legs {
		l.appendEntry(Entry{
			RefID:     refID,
			Kind:      "TRANSFER",
			From:      leg.From,
			To:        leg.To,
			Amount:    leg.Amount,
			Timestamp: ts,
		})
	}
	return nil
}

// Snapshot returns a globally consistent point-in-time copy of all accounts by
// locking all account slots in canonical lexical order.
func (l *Ledger) Snapshot() (map[string]AccountState, money.Mills) {
	l.regMu.RLock()
	ids := make([]string, 0, len(l.accounts))
	for id := range l.accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	slots := make([]*accountSlot, len(ids))
	for i, id := range ids {
		slots[i] = l.accounts[id]
	}
	supply := l.initialSupply
	l.regMu.RUnlock()

	lockAll(slots)
	defer unlockAll(slots)

	out := make(map[string]AccountState, len(slots))
	for _, s := range slots {
		out[s.state.ID] = s.state
	}
	return out, supply
}

// Entries returns a copy of the immutable ledger entry log.
func (l *Ledger) Entries() []Entry {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	out := make([]Entry, len(l.entries))
	copy(out, l.entries)
	return out
}

// VerifyConservation asserts the global fixed-point double-entry invariant:
// sum(Available + Frozen + Settled) == initialSupply, and no negative buckets.
func (l *Ledger) VerifyConservation() error {
	snap, supply := l.Snapshot()
	var total money.Mills
	for id, st := range snap {
		if st.Available < 0 || st.Frozen < 0 || st.Settled < 0 {
			return fmt.Errorf("ledger: negative bucket on account %s: %+v", id, st)
		}
		var err error
		if total, err = money.SafeAdd(total, st.Available); err != nil {
			return err
		}
		if total, err = money.SafeAdd(total, st.Frozen); err != nil {
			return err
		}
		if total, err = money.SafeAdd(total, st.Settled); err != nil {
			return err
		}
	}
	if total != supply {
		return fmt.Errorf("ledger: conservation drift: total=%d initial=%d delta=%d", total, supply, total-supply)
	}
	return nil
}
