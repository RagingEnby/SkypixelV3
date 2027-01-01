package firesale

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

// poller is the tracker contract internal/bot runs.
type poller interface {
	Name() string
	Poll(ctx context.Context) (time.Duration, error)
	Close(ctx context.Context) error
	Interval() time.Duration
	Logger() *slog.Logger
}

var _ poller = (*Tracker)(nil)

// test_trackers.py: test_poll_intervals_match_the_existing_bot
func TestNameAndInterval(t *testing.T) {
	tracker, _ := newTracker(t, openDB(t), channels)
	if tracker.Name() != "FireSaleTrackerCog" || tracker.Interval() != 120*time.Second {
		t.Fatalf("%s %s", tracker.Name(), tracker.Interval())
	}
}
