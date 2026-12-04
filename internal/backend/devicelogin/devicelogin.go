// Package devicelogin runs the polling half of device-code style sign-in
// flows shared by subscription backends. Providers keep their endpoints,
// payloads, interval defaults and error vocabulary; this package owns the
// loop: interval waits, slow_down backoff, the deadline and cancellation.
package devicelogin

import (
	"context"
	"errors"
	"time"
)

// Poll results other than success and failure. A Poll function returns nil
// once the sign-in completed (it has stored or captured the credentials),
// one of these sentinels to keep polling, or any other error to abort.
var (
	// ErrPending means the user has not finished authorizing yet.
	ErrPending = errors.New("device authorization pending")
	// ErrSlowDown means the server asked to poll less often; the interval
	// grows by Loop.SlowDown before the next poll.
	ErrSlowDown = errors.New("device authorization slow_down")
)

// Order selects whether the loop waits one interval before each poll or
// polls first and waits afterwards.
//
//	PollFirst: deadline? poll, wait, deadline? poll, wait, ...
//	WaitFirst: deadline? wait, poll, deadline? wait, poll, ...
type Order int

const (
	// PollFirst polls immediately and waits after each pending poll.
	PollFirst Order = iota
	// WaitFirst waits one interval before every poll, including the first.
	WaitFirst
)

// Loop describes one polling session.
type Loop struct {
	Order Order
	// Interval is the wait between polls. Providers normalize server
	// values (defaults, floors) before setting it.
	Interval time.Duration
	// SlowDown is added to Interval each time Poll returns ErrSlowDown.
	SlowDown time.Duration
	// Deadline ends polling; no poll starts at or after it.
	Deadline time.Time
	// Expired is returned when the deadline passes without completion.
	Expired error

	// now and wait are test seams; nil uses the real clock and timer.
	now  func() time.Time
	wait func(context.Context, time.Duration) error
}

// Run polls until poll returns nil (Run returns nil), a non-sentinel error
// (returned unchanged), the deadline passes (Expired) or ctx is cancelled
// during a wait (ctx.Err()).
func (l Loop) Run(ctx context.Context, poll func(context.Context) error) error {
	now, wait := l.now, l.wait
	if now == nil {
		now = time.Now
	}
	if wait == nil {
		wait = Wait
	}
	interval := l.Interval
	for now().Before(l.Deadline) {
		if l.Order == WaitFirst {
			if err := wait(ctx, interval); err != nil {
				return err
			}
		}
		err := poll(ctx)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, ErrSlowDown):
			interval += l.SlowDown
		case !errors.Is(err, ErrPending):
			return err
		}
		if l.Order == PollFirst {
			if err := wait(ctx, interval); err != nil {
				return err
			}
		}
	}
	return l.Expired
}

// Wait blocks for d or until ctx is done, returning ctx.Err() in that case.
func Wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
