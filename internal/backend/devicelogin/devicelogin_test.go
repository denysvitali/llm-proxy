package devicelogin

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// fakeClock advances only when the loop waits, so tests are instant and
// record every wait duration.
type fakeClock struct {
	t     time.Time
	waits []time.Duration
}

func (c *fakeClock) now() time.Time { return c.t }

func (c *fakeClock) wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.waits = append(c.waits, d)
	c.t = c.t.Add(d)
	return nil
}

func newLoop(clock *fakeClock, order Order, deadline time.Duration) Loop {
	return Loop{
		Order: order, Interval: time.Second, SlowDown: 5 * time.Second,
		Deadline: clock.t.Add(deadline), Expired: errors.New("expired"),
		now: clock.now, wait: clock.wait,
	}
}

func scripted(results ...error) (func(context.Context) error, *int) {
	calls := 0
	return func(context.Context) error {
		err := results[calls]
		calls++
		return err
	}, &calls
}

func TestRunPendingSlowDownSuccess(t *testing.T) {
	for _, tc := range []struct {
		order Order
		waits []time.Duration
	}{
		// Poll-first waits only after pending polls.
		{PollFirst, []time.Duration{time.Second, 6 * time.Second}},
		// Wait-first waits before every poll, using the grown interval.
		{WaitFirst, []time.Duration{time.Second, time.Second, 6 * time.Second}},
	} {
		clock := &fakeClock{t: time.Unix(1000, 0)}
		poll, calls := scripted(ErrPending, ErrSlowDown, nil)
		if err := newLoop(clock, tc.order, time.Minute).Run(t.Context(), poll); err != nil {
			t.Fatalf("order %d: Run() = %v", tc.order, err)
		}
		if *calls != 3 {
			t.Errorf("order %d: polls = %d, want 3", tc.order, *calls)
		}
		if !reflect.DeepEqual(clock.waits, tc.waits) {
			t.Errorf("order %d: waits = %v, want %v", tc.order, clock.waits, tc.waits)
		}
	}
}

func TestRunExpires(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	loop := newLoop(clock, PollFirst, 3*time.Second)
	calls := 0
	err := loop.Run(t.Context(), func(context.Context) error { calls++; return ErrPending })
	if err != loop.Expired {
		t.Fatalf("Run() = %v, want Expired", err)
	}
	if calls != 3 {
		t.Errorf("polls = %d, want 3 (one per second before the deadline)", calls)
	}
}

func TestRunPastDeadlineNeverPolls(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	loop := newLoop(clock, WaitFirst, 0)
	err := loop.Run(t.Context(), func(context.Context) error { t.Fatal("polled"); return nil })
	if err != loop.Expired {
		t.Fatalf("Run() = %v, want Expired", err)
	}
}

func TestRunReturnsPollFailureUnchanged(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	failure := errors.New("access denied")
	poll, _ := scripted(ErrPending, failure)
	if err := newLoop(clock, PollFirst, time.Minute).Run(t.Context(), poll); err != failure {
		t.Fatalf("Run() = %v, want %v", err, failure)
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	err := newLoop(clock, PollFirst, time.Minute).Run(ctx, func(context.Context) error {
		calls++
		cancel()
		return ErrPending
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("Run() = %v after %d polls, want context.Canceled after 1", err, calls)
	}
}

func TestRunRealTimer(t *testing.T) {
	poll, calls := scripted(ErrPending, nil)
	loop := Loop{Interval: time.Millisecond, Deadline: time.Now().Add(time.Minute)}
	if err := loop.Run(t.Context(), poll); err != nil || *calls != 2 {
		t.Fatalf("Run() = %v after %d polls", err, *calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Wait(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait() = %v, want context.Canceled", err)
	}
}
