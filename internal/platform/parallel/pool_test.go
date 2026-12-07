package parallel_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/parallel"
)

func TestMapPreservesOrderAndHandlesEmpty(t *testing.T) {
	empty, err := parallel.Map(context.Background(), 0, []int{}, func(_ context.Context, v int) (int, error) {
		t.Fatal("fn must not be called for empty input")
		return v, nil
	})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("Map(empty) = (%v, %v), want non-nil empty slice", empty, err)
	}

	items := []int{1, 2, 3, 4, 5, 6, 7, 8}
	got, err := parallel.Map(context.Background(), 4, items, func(_ context.Context, v int) (int, error) {
		return v * v, nil
	})
	want := []int{1, 4, 9, 16, 25, 36, 49, 64}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("Map = (%v, %v), want %v", got, err, want)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := parallel.Map(canceled, 2, items, func(_ context.Context, v int) (int, error) {
		t.Fatal("fn must not run on pre-canceled context")
		return v, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Map(canceled) = %v, want context.Canceled", err)
	}
}

func TestMapCancelsSiblingsOnError(t *testing.T) {
	boom := errors.New("boom")
	started := make(chan struct{})
	var sawCancel atomic.Bool

	out, err := parallel.Map(context.Background(), 2, []int{0, 1}, func(ctx context.Context, item int) (int, error) {
		if item == 0 {
			close(started)
			select {
			case <-ctx.Done():
				sawCancel.Store(true)
				return 0, ctx.Err()
			case <-time.After(time.Second):
				return 0, errors.New("sibling was not canceled")
			}
		}
		<-started
		return 0, boom
	})
	if !errors.Is(err, boom) || out != nil {
		t.Fatalf("Map = (%v, %v), want (nil, boom)", out, err)
	}
	if !sawCancel.Load() {
		t.Fatal("sibling worker did not observe context cancellation")
	}
}

func TestForEachVisitsAllAndPropagatesError(t *testing.T) {
	var total atomic.Int64
	err := parallel.ForEach(context.Background(), 3, []int64{10, 20, 30, 40}, func(_ context.Context, v int64) error {
		total.Add(v)
		return nil
	})
	if err != nil || total.Load() != 100 {
		t.Fatalf("ForEach sum = %d, err = %v; want 100, nil", total.Load(), err)
	}

	sentinel := errors.New("stop")
	err = parallel.ForEach(context.Background(), 2, []int{1, 2, 3}, func(_ context.Context, v int) error {
		if v == 2 {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("ForEach error = %v, want sentinel", err)
	}
}
