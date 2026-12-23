package reconstruct

import (
	"errors"
	"fmt"

	"github.com/znlnzi/go-invariant-bench/pkg/ledger"
	"github.com/znlnzi/go-invariant-bench/pkg/money"
)

var (
	ErrUnsupportedSchema = errors.New("reconstruct: unsupported event schema version")
	ErrStateMismatch     = errors.New("reconstruct: reconstructed state diverges from live ledger")
)

// Record represents a historical event record from either schema v1 (flat
// transfer) or schema v2 (multi-destination weighted split with deterministic
// largest-remainder apportionment).
type Record struct {
	SchemaVersion int // 1 or 2
	Seq           uint64
	RefID         string
	From          string
	// v1 fields:
	To     string
	Amount money.Mills
	// v2 fields:
	Destinations []string
	Weights      []int64
	TotalAmount  money.Mills
	Timestamp    int64
}

type Checkpoint struct {
	AtSeq    uint64
	Balances map[string]money.Mills
}

// Rebuild replays records strictly after checkpoint.AtSeq using exact integer
// arithmetic and deterministic split apportionment for v2 records.
func Rebuild(cp Checkpoint, records []Record) (map[string]money.Mills, error) {
	state := make(map[string]money.Mills, len(cp.Balances))
	for id, bal := range cp.Balances {
		state[id] = bal
	}

	for _, rec := range records {
		if rec.Seq <= cp.AtSeq {
			continue
		}
		switch rec.SchemaVersion {
		case 1:
			if rec.Amount <= 0 {
				return nil, ledger.ErrInvalidAmount
			}
			if state[rec.From] < rec.Amount {
				return nil, fmt.Errorf("%w at seq=%d account=%s", ledger.ErrInsufficientBalance, rec.Seq, rec.From)
			}
			state[rec.From] -= rec.Amount
			nextTo, err := money.SafeAdd(state[rec.To], rec.Amount)
			if err != nil {
				return nil, err
			}
			state[rec.To] = nextTo

		case 2:
			if len(rec.Destinations) == 0 || len(rec.Destinations) != len(rec.Weights) {
				return nil, money.ErrInvalidWeights
			}
			if rec.TotalAmount <= 0 {
				return nil, ledger.ErrInvalidAmount
			}
			if state[rec.From] < rec.TotalAmount {
				return nil, fmt.Errorf("%w at seq=%d account=%s", ledger.ErrInsufficientBalance, rec.Seq, rec.From)
			}
			parts, err := money.SplitDeterministic(rec.TotalAmount, rec.Weights)
			if err != nil {
				return nil, err
			}
			state[rec.From] -= rec.TotalAmount
			for i, dst := range rec.Destinations {
				nextDst, err := money.SafeAdd(state[dst], parts[i])
				if err != nil {
					return nil, err
				}
				state[dst] = nextDst
			}

		default:
			return nil, fmt.Errorf("%w: %d", ErrUnsupportedSchema, rec.SchemaVersion)
		}
	}
	return state, nil
}

// VerifyParity asserts exact 0-mill equality between reconstructed available
// balances and a live ledger snapshot (when no funds are frozen/settled).
func VerifyParity(reconstructed map[string]money.Mills, live map[string]ledger.AccountState) error {
	if len(reconstructed) != len(live) {
		return fmt.Errorf("%w: account count reconstructed=%d live=%d", ErrStateMismatch, len(reconstructed), len(live))
	}
	for id, liveSt := range live {
		got, ok := reconstructed[id]
		if !ok {
			return fmt.Errorf("%w: missing account %s", ErrStateMismatch, id)
		}
		if got != liveSt.Available {
			return fmt.Errorf("%w: account %s reconstructed=%d live=%d delta=%d", ErrStateMismatch, id, got, liveSt.Available, got-liveSt.Available)
		}
	}
	return nil
}
