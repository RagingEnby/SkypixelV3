package bot

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// DefaultInterval is the poll interval of a Poller without Interval.
const DefaultInterval time.Duration = 60 * time.Second

// MinDelay is the shortest wait between two polls.
const MinDelay time.Duration = time.Second

// Poller is a tracker that polls on a timer. It is the port of PollingCog.
// Tracker packages implement it without importing this package.
//
// Poll returns the wait before the next poll. Zero means DefaultInterval,
// like Python's None. A shorter wait than MinDelay becomes MinDelay. After an
// error the runner logs it and waits DefaultInterval.
//
// Close releases the tracker's resources, like PollingCog.close_resources.
// The runner calls it once, on shutdown, after the loop has stopped.
type Poller interface {
	// Name is the tracker's class name, used in "The %s poll failed.".
	Name() string
	Poll(ctx context.Context) (time.Duration, error)
	Close(ctx context.Context) error
}

// IntervalPoller is an optional Poller method that replaces DefaultInterval
// for that poller.
type IntervalPoller interface {
	Interval() time.Duration
}

// LoggingPoller is a Poller that logs failures to its own logger, as each
// Python tracker logged to its module's logger.
type LoggingPoller interface {
	Logger() *slog.Logger
}

// pollerRunner runs one polling loop across Discord reconnects and stops it
// on close.
type pollerRunner struct {
	poller Poller
	logger *slog.Logger

	mu     sync.Mutex
	closed bool
	cancel context.CancelFunc
	done   chan struct{}
}

func newPollerRunner(poller Poller, fallback *slog.Logger) *pollerRunner {
	logger := fallback
	if logging, ok := poller.(LoggingPoller); ok && logging.Logger() != nil {
		logger = logging.Logger()
	}
	return &pollerRunner{poller: poller, logger: logger}
}

func (r *pollerRunner) interval() time.Duration {
	if withInterval, ok := r.poller.(IntervalPoller); ok && withInterval.Interval() > 0 {
		return withInterval.Interval()
	}
	return DefaultInterval
}

// start starts the loop unless it is running or the runner is closed. It
// runs on each ready event.
func (r *pollerRunner) start(parent context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if r.done != nil {
		select {
		case <-r.done:
		default:
			return
		}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	r.cancel, r.done = cancel, done
	go func() {
		defer close(done)
		r.loop(ctx)
	}()
}

// running reports whether the loop is running.
func (r *pollerRunner) running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done == nil {
		return false
	}
	select {
	case <-r.done:
		return false
	default:
		return true
	}
}

func (r *pollerRunner) loop(ctx context.Context) {
	for {
		delay, err := r.pollOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			r.logger.Error(fmt.Sprintf("The %s poll failed.", r.poller.Name()), "error", err)
			delay = r.interval()
		case delay == 0:
			delay = r.interval()
		default:
			delay = max(delay, MinDelay)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (r *pollerRunner) pollOnce(ctx context.Context) (delay time.Duration, err error) {
	defer recoverError(&err)
	return r.poller.Poll(ctx)
}

// close stops the loop, waits for it, then releases the poller's resources,
// as PollingCog.close awaited the cancelled task before close_resources.
// When ctx ends first, Poll may still be using the resources, so close
// returns the error and leaves them open. Later calls do nothing.
func (r *pollerRunner) close(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	cancel, done := r.cancel, r.done
	r.cancel, r.done = nil, nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("the %s poll did not stop: %w", r.poller.Name(), ctx.Err())
		}
	}
	return func() (err error) {
		defer recoverError(&err)
		return r.poller.Close(ctx)
	}()
}
