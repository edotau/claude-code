package pattern

import (
	"encoding/json"
	"sync"

	"github.com/edotau/claude-code/internal/core/meter"
)

// UntilFunc decides whether LoopWith should stop after round delivered res (true stops the loop).
type UntilFunc[T any] = func(round int, res Result[T]) (bool, error)

// UntilAll stops only when every non-nil condition returns true; returns false when no conditions are given.
func UntilAll[T any](conds ...UntilFunc[T]) UntilFunc[T] {
	return func(round int, res Result[T]) (bool, error) {
		checked := 0
		for _, c := range conds {
			if c == nil {
				continue
			}
			checked++
			ok, err := c(round, res)
			if err != nil || !ok {
				return false, err
			}
		}
		return checked > 0, nil
	}
}

// UntilAny stops as soon as any non-nil condition returns true.
func UntilAny[T any](conds ...UntilFunc[T]) UntilFunc[T] {
	return func(round int, res Result[T]) (bool, error) {
		for _, c := range conds {
			if c == nil {
				continue
			}
			ok, err := c(round, res)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	}
}

// UntilNot inverts cond; a nil cond never stops the loop.
func UntilNot[T any](cond UntilFunc[T]) UntilFunc[T] {
	return func(round int, res Result[T]) (bool, error) {
		if cond == nil {
			return false, nil
		}
		ok, err := cond(round, res)
		if err != nil {
			return false, err
		}
		return !ok, nil
	}
}

// UntilMatch stops when pred returns true for the round's typed output.
func UntilMatch[T any](pred func(T) bool) UntilFunc[T] {
	return func(_ int, res Result[T]) (bool, error) {
		return pred != nil && pred(res.Output), nil
	}
}

// UntilMinRounds prevents early exit until at least minRounds have completed, then evaluates cond.
func UntilMinRounds[T any](minRounds int, cond UntilFunc[T]) UntilFunc[T] {
	return func(round int, res Result[T]) (bool, error) {
		if round < minRounds || cond == nil {
			return false, nil
		}
		return cond(round, res)
	}
}

// UntilTokens stops once cumulative token usage across all leaves in res reaches or exceeds maxTokens.
// Stateless and safe to reuse across runs because LoopWith accumulates all rounds' leaves into res.Leaves.
func UntilTokens[T any](maxTokens int64) UntilFunc[T] {
	return func(_ int, res Result[T]) (bool, error) {
		if maxTokens <= 0 {
			return false, nil
		}
		var total meter.Usage
		for _, leaf := range res.Leaves {
			total = total.Add(leaf.Usage)
		}
		return total.TotalTokens() >= maxTokens, nil
	}
}

// UntilUnchanged stops when two consecutive rounds produce the same key (JSON-marshalled output when key is nil).
// Resets automatically at round 1 so a LoopWith step can be reused across sequential runs.
func UntilUnchanged[T any](key func(T) string) UntilFunc[T] {
	var mu sync.Mutex
	var prev string
	var hasPrev bool
	return func(round int, res Result[T]) (bool, error) {
		cur, err := outputKey(res.Output, key)
		if err != nil {
			return false, err
		}
		mu.Lock()
		defer mu.Unlock()
		if round <= 1 {
			prev, hasPrev = cur, true
			return false, nil
		}
		same := hasPrev && cur == prev
		prev, hasPrev = cur, true
		return same, nil
	}
}

func outputKey[T any](v T, key func(T) string) (string, error) {
	if key != nil {
		return key(v), nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
