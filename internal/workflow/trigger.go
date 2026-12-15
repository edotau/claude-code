package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TriggerRule defines when a DAG node becomes eligible to run based on its upstream parent states.
type TriggerRule string

const (
	TriggerNoneFailed              TriggerRule = "none_failed"
	TriggerAllSuccess              TriggerRule = "all_success"
	TriggerNoneFailedMinOneSuccess TriggerRule = "none_failed_min_one_success"
	TriggerAllDone                 TriggerRule = "all_done"
	TriggerOneFailed               TriggerRule = "one_failed"
	TriggerOneFailedEager          TriggerRule = "one_failed_eager"
	TriggerFirstSuccess            TriggerRule = "first_success"
	TriggerQuorum                  TriggerRule = "quorum"
)

const (
	triggerWait uint8 = iota
	triggerRun
	triggerSkip
	triggerBlock
)

const (
	maxTaskRetries    = 5
	defaultRetryDelay = 500 * time.Millisecond
	maxRetryDelay     = 30 * time.Second
)

// ParseTriggerRule normalizes and validates a DAG node trigger rule; empty defaults to TriggerNoneFailed.
func ParseTriggerRule(raw string) (TriggerRule, error) {
	switch TriggerRule(strings.ToLower(strings.TrimSpace(raw))) {
	case "", TriggerNoneFailed:
		return TriggerNoneFailed, nil
	case TriggerAllSuccess:
		return TriggerAllSuccess, nil
	case TriggerNoneFailedMinOneSuccess:
		return TriggerNoneFailedMinOneSuccess, nil
	case TriggerAllDone:
		return TriggerAllDone, nil
	case TriggerOneFailed:
		return TriggerOneFailed, nil
	case TriggerOneFailedEager:
		return TriggerOneFailedEager, nil
	case TriggerFirstSuccess:
		return TriggerFirstSuccess, nil
	case TriggerQuorum:
		return TriggerQuorum, nil
	default:
		return "", fmt.Errorf("invalid trigger_rule %q (want none_failed|all_success|none_failed_min_one_success|all_done|one_failed|one_failed_eager|first_success|quorum)", raw)
	}
}

func evalTrigger(rule TriggerRule, parents []int, states []uint8) uint8 {
	return evalTriggerQuorum(rule, 0, parents, states)
}

func evalTriggerQuorum(rule TriggerRule, quorum int, parents []int, states []uint8) uint8 {
	if len(parents) == 0 {
		if rule == TriggerOneFailed || rule == TriggerOneFailedEager {
			return triggerSkip
		}
		return triggerRun
	}
	var passed, skipped, failed, pending int
	for _, p := range parents {
		switch states[p] {
		case nodePending, nodeRunning:
			pending++
		case nodePassed:
			passed++
		case nodeSkipped:
			skipped++
		default:
			failed++
		}
	}
	return decideTrigger(rule, quorum, passed, skipped, failed, pending)
}

func decideTrigger(rule TriggerRule, quorum, passed, skipped, failed, pending int) uint8 {
	switch rule {
	case "", TriggerNoneFailed:
		return decideNoneFailed(failed, pending)
	case TriggerAllSuccess:
		return decideAllSuccess(failed, pending, skipped)
	case TriggerNoneFailedMinOneSuccess:
		return decideMinOneSuccess(failed, pending, passed)
	case TriggerAllDone:
		if pending > 0 {
			return triggerWait
		}
		return triggerRun
	case TriggerOneFailed:
		return decideOneFailed(failed, pending, false)
	case TriggerOneFailedEager:
		return decideOneFailed(failed, pending, true)
	case TriggerFirstSuccess:
		return decideQuorum(1, passed, pending)
	case TriggerQuorum:
		return decideQuorum(max(1, quorum), passed, pending)
	default:
		return triggerBlock
	}
}

func decideOneFailed(failed, pending int, eager bool) uint8 {
	if eager && failed > 0 {
		return triggerRun
	}
	if pending > 0 {
		return triggerWait
	}
	if failed > 0 {
		return triggerRun
	}
	return triggerSkip
}

func decideQuorum(need, passed, pending int) uint8 {
	if passed >= need {
		return triggerRun
	}
	if passed+pending < need {
		return triggerBlock
	}
	return triggerWait
}

func decideNoneFailed(failed, pending int) uint8 {
	if failed > 0 {
		return triggerBlock
	}
	if pending > 0 {
		return triggerWait
	}
	return triggerRun
}

func decideAllSuccess(failed, pending, skipped int) uint8 {
	if failed > 0 {
		return triggerBlock
	}
	if pending > 0 {
		return triggerWait
	}
	if skipped > 0 {
		return triggerSkip
	}
	return triggerRun
}

func decideMinOneSuccess(failed, pending, passed int) uint8 {
	if failed > 0 {
		return triggerBlock
	}
	if pending > 0 {
		return triggerWait
	}
	if passed == 0 {
		return triggerSkip
	}
	return triggerRun
}

func runWithRetries[S any](
	ctx context.Context, retries int, delay time.Duration, fn func() (S, error),
) (S, int, error) {
	capped := min(max(0, retries), maxTaskRetries)
	base := cmp.Or(delay, defaultRetryDelay)
	if base < 0 {
		base = 0
	}
	base = min(base, maxRetryDelay)
	var out S
	var err error
	for attempt := 1; attempt <= capped+1; attempt++ {
		out, err = fn()
		if err == nil || errors.Is(err, ErrEarlyExit) || attempt == capped+1 || ctx.Err() != nil {
			return out, attempt, err
		}
		wait := min(base<<(attempt-1), maxRetryDelay)
		if wait <= 0 {
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return out, attempt, ctx.Err()
		}
	}
	return out, capped + 1, err
}
