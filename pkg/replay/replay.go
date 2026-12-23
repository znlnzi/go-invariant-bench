package replay

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"github.com/znlnzi/go-invariant-bench/pkg/ledger"
	"github.com/znlnzi/go-invariant-bench/pkg/money"
)

var (
	ErrIdempotencyConflict = errors.New("replay: idempotency key reused with different payload")
	ErrInvalidSeq          = errors.New("replay: sequence number must be >= 1")
	ErrSeqConflict         = errors.New("replay: sequence number already buffered with different event")
)

type Event struct {
	Seq            uint64
	IdempotencyKey string
	From           string
	To             string
	Amount         money.Mills
	Timestamp      int64
}

func (e Event) Fingerprint() string {
	raw := fmt.Sprintf("%s|%s|%d", e.From, e.To, e.Amount)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

type IngestResult struct {
	Applied   []uint64
	Duplicate bool
	Buffered  bool
}

// Engine applies ordered transfer events to a Ledger with:
// 1. Out-of-order gap buffering until contiguous sequence numbers arrive.
// 2. Exact idempotency deduplication by IdempotencyKey + payload fingerprint.
// 3. Hard rejection when an IdempotencyKey is reused with conflicting payload.
type Engine struct {
	led *ledger.Ledger

	mu           sync.Mutex
	nextSeq      uint64
	seenKeys     map[string]string // key -> payload fingerprint
	buffered     map[uint64]Event
	appliedLog   []Event
}

func NewEngine(led *ledger.Ledger) *Engine {
	return &Engine{
		led:      led,
		nextSeq:  1,
		seenKeys: make(map[string]string),
		buffered: make(map[uint64]Event),
	}
}

func (e *Engine) Ingest(ev Event) (IngestResult, error) {
	if ev.Seq == 0 {
		return IngestResult{}, ErrInvalidSeq
	}
	fp := ev.Fingerprint()

	e.mu.Lock()
	defer e.mu.Unlock()

	if prevFP, exists := e.seenKeys[ev.IdempotencyKey]; exists {
		if prevFP != fp {
			return IngestResult{}, ErrIdempotencyConflict
		}
		return IngestResult{Duplicate: true}, nil
	}

	if ev.Seq < e.nextSeq {
		// Sequence already passed without matching idempotency key: treat as conflict.
		return IngestResult{}, ErrSeqConflict
	}

	if existing, ok := e.buffered[ev.Seq]; ok {
		if existing.IdempotencyKey == ev.IdempotencyKey && existing.Fingerprint() == fp {
			return IngestResult{Duplicate: true, Buffered: true}, nil
		}
		return IngestResult{}, ErrSeqConflict
	}

	if ev.Seq > e.nextSeq {
		e.buffered[ev.Seq] = ev
		e.seenKeys[ev.IdempotencyKey] = fp
		return IngestResult{Buffered: true}, nil
	}

	// ev.Seq == e.nextSeq: apply this event and drain any contiguous buffered events.
	e.seenKeys[ev.IdempotencyKey] = fp
	var applied []uint64
	cur := ev
	for {
		if err := e.led.Transfer(cur.IdempotencyKey, cur.From, cur.To, cur.Amount, cur.Timestamp); err != nil {
			// Roll back seenKey registration for the unapplied current event if it was the incoming one.
			if cur.Seq == ev.Seq {
				delete(e.seenKeys, ev.IdempotencyKey)
			}
			return IngestResult{Applied: applied}, err
		}
		e.appliedLog = append(e.appliedLog, cur)
		applied = append(applied, cur.Seq)
		e.nextSeq++

		nextEv, ok := e.buffered[e.nextSeq]
		if !ok {
			break
		}
		delete(e.buffered, e.nextSeq)
		cur = nextEv
	}

	return IngestResult{Applied: applied}, nil
}

func (e *Engine) NextExpectedSeq() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.nextSeq
}

func (e *Engine) BufferedCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.buffered)
}

func (e *Engine) AppliedEvents() []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Event, len(e.appliedLog))
	copy(out, e.appliedLog)
	return out
}
