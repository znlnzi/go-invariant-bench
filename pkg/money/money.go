package money

import (
	"errors"
	"math"
)

// Mills represents fixed-point currency units (1 major unit = 1_000_000 mills).
// All accounting logic strictly uses int64 arithmetic to prohibit float drift.
type Mills int64

var (
	ErrOverflow        = errors.New("money: int64 arithmetic overflow")
	ErrNegativeAmount  = errors.New("money: negative amount not permitted")
	ErrInvalidWeights  = errors.New("money: split weights must be non-empty and sum > 0")
)

// SafeAdd adds two Mills values with signed int64 overflow detection.
func SafeAdd(a, b Mills) (Mills, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, ErrOverflow
	}
	return a + b, nil
}

// SafeSub subtracts b from a with signed int64 overflow detection.
func SafeSub(a, b Mills) (Mills, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, ErrOverflow
	}
	return a - b, nil
}

// SplitDeterministic allocates total across weights using deterministic
// largest-remainder (Hamilton) apportionment so sum(parts) == total exactly.
// Ties are broken deterministically by lowest index.
func SplitDeterministic(total Mills, weights []int64) ([]Mills, error) {
	if total < 0 {
		return nil, ErrNegativeAmount
	}
	if len(weights) == 0 {
		return nil, ErrInvalidWeights
	}
	var sumW int64
	for _, w := range weights {
		if w < 0 {
			return nil, ErrInvalidWeights
		}
		if w > math.MaxInt64-sumW {
			return nil, ErrOverflow
		}
		sumW += w
	}
	if sumW <= 0 {
		return nil, ErrInvalidWeights
	}

	parts := make([]Mills, len(weights))
	rems := make([]int64, len(weights))
	var allocated int64
	tot := int64(total)

	for i, w := range weights {
		// Use quotient/remainder decomposition to avoid (tot * w) int64 overflow:
		// tot = q*sumW + r -> (tot * w) / sumW = q*w + (r*w)/sumW
		q := tot / sumW
		r := tot % sumW
		base := q*w + (r*w)/sumW
		rem := (r * w) % sumW
		parts[i] = Mills(base)
		rems[i] = rem
		allocated += base
	}

	leftover := tot - allocated
	// Distribute leftover 1 mill at a time to highest remainder (lowest index tie-break).
	used := make([]bool, len(weights))
	for leftover > 0 {
		bestIdx := -1
		for i := range weights {
			if used[i] || weights[i] == 0 {
				continue
			}
			if bestIdx == -1 || rems[i] > rems[bestIdx] {
				bestIdx = i
			}
		}
		if bestIdx == -1 {
			break
		}
		parts[bestIdx]++
		used[bestIdx] = true
		leftover--
	}

	return parts, nil
}
