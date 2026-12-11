package mojang

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/safego"
)

func TestSharedRequestsShareOneCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := NewSharedRequests[string]("test")
		release := make(chan struct{})
		var calls atomic.Int32
		fetch := func(context.Context) (string, error) {
			calls.Add(1)
			<-release
			return "value", nil
		}
		results := make(chan string, 2)
		for range 2 {
			go func() {
				value, err := shared.Run(t.Context(), "key", fetch)
				if err != nil {
					t.Errorf("Run: %v", err)
				}
				results <- value
			}()
		}
		synctest.Wait()
		if got := shared.Len(); got != 1 {
			t.Fatalf("Len = %d while the call runs, want 1", got)
		}
		close(release)
		for range 2 {
			if value := <-results; value != "value" {
				t.Errorf("value = %q, want %q", value, "value")
			}
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("fetch ran %d times, want 1", got)
		}
		if got := shared.Len(); got != 0 {
			t.Errorf("Len = %d after the call, want 0", got)
		}
	})
}

func TestSharedRequestsKeepKeysApart(t *testing.T) {
	shared := NewSharedRequests[string]("test")
	for _, key := range []string{"a", "b"} {
		value, err := shared.Run(t.Context(), key, func(context.Context) (string, error) { return key, nil })
		if err != nil || value != key {
			t.Errorf("Run(%q) = %q, %v", key, value, err)
		}
	}
	if shared.Name() != "test" {
		t.Errorf("Name = %q", shared.Name())
	}
}

func TestSharedRequestsShareTheError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := NewSharedRequests[string]("test")
		release := make(chan struct{})
		failure := errors.New("failed")
		fetch := func(context.Context) (string, error) {
			<-release
			return "", failure
		}
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := shared.Run(t.Context(), "key", fetch)
				errs <- err
			}()
		}
		synctest.Wait()
		close(release)
		for range 2 {
			if err := <-errs; !errors.Is(err, failure) {
				t.Errorf("err = %v, want %v", err, failure)
			}
		}
		// A failed call is not kept, so the next caller runs a new one.
		value, err := shared.Run(t.Context(), "key", func(context.Context) (string, error) { return "again", nil })
		if err != nil || value != "again" {
			t.Errorf("Run after a failure = %q, %v", value, err)
		}
	})
}

func TestSharedRequestsSharePanicsAsErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := NewSharedRequests[string]("test")
		release := make(chan struct{})
		fetch := func(context.Context) (string, error) {
			<-release
			panic("fetch failed")
		}
		type result struct {
			value string
			err   error
		}
		results := make(chan result, 2)
		for range 2 {
			go func() {
				value, err := shared.Run(t.Context(), "key", fetch)
				results <- result{value, err}
			}()
		}
		synctest.Wait()
		close(release)
		for range 2 {
			got := <-results
			var panicked *safego.PanicError
			if !errors.As(got.err, &panicked) || panicked.Value != "fetch failed" {
				t.Errorf("err = %v, want the panic", got.err)
			}
			if got.value != "" {
				t.Errorf("value = %q, want empty", got.value)
			}
		}
		if got := shared.Len(); got != 0 {
			t.Errorf("Len = %d after the panic, want 0", got)
		}
		// The panicked call is not kept, so the next caller runs a new one.
		value, err := shared.Run(t.Context(), "key", func(context.Context) (string, error) { return "again", nil })
		if err != nil || value != "again" {
			t.Errorf("Run after a panic = %q, %v", value, err)
		}
	})
}

func TestSharedRequestsCancelledCallerLeavesTheCallRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := NewSharedRequests[string]("test")
		release := make(chan struct{})
		var calls atomic.Int32
		fetch := func(ctx context.Context) (string, error) {
			calls.Add(1)
			select {
			case <-release:
				return "value", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		firstCtx, cancelFirst := context.WithCancel(t.Context())
		firstErr := make(chan error, 1)
		go func() {
			_, err := shared.Run(firstCtx, "key", fetch)
			firstErr <- err
		}()
		second := make(chan string, 1)
		go func() {
			value, err := shared.Run(t.Context(), "key", fetch)
			if err != nil {
				t.Errorf("second Run: %v", err)
			}
			second <- value
		}()
		synctest.Wait()
		cancelFirst()
		if err := <-firstErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("first err = %v, want context.Canceled", err)
		}
		close(release)
		if value := <-second; value != "value" {
			t.Errorf("second value = %q, want %q", value, "value")
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("fetch ran %d times, want 1", got)
		}
	})
}

func TestSharedRequestsCloseCancelsAndWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := NewSharedRequests[string]("test")
		var stopped atomic.Bool
		fetch := func(ctx context.Context) (string, error) {
			<-ctx.Done()
			// Close must wait for this to finish.
			time.Sleep(time.Second)
			stopped.Store(true)
			return "", ctx.Err()
		}
		callerCtx, cancelCaller := context.WithCancel(t.Context())
		callerErr := make(chan error, 1)
		go func() {
			_, err := shared.Run(callerCtx, "key", fetch)
			callerErr <- err
		}()
		synctest.Wait()
		cancelCaller()
		if err := <-callerErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller err = %v, want context.Canceled", err)
		}
		if stopped.Load() {
			t.Fatal("the call stopped when its caller was cancelled")
		}
		for range 2 {
			if err := shared.Close(t.Context()); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}
		if !stopped.Load() {
			t.Error("Close returned before the call stopped")
		}
		if got := shared.Len(); got != 0 {
			t.Errorf("Len = %d after Close, want 0", got)
		}
		// The group works again after Close.
		value, err := shared.Run(t.Context(), "key", func(context.Context) (string, error) { return "new", nil })
		if err != nil || value != "new" {
			t.Errorf("Run after Close = %q, %v", value, err)
		}
	})
}

func TestSharedRequestsCloseStopsWaitingWhenItsContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := NewSharedRequests[string]("test")
		release := make(chan struct{})
		go func() {
			// This call ignores cancellation.
			_, _ = shared.Run(context.Background(), "key", func(context.Context) (string, error) {
				<-release
				return "", nil
			})
		}()
		synctest.Wait()
		closeCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := shared.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close = %v, want context.DeadlineExceeded", err)
		}
		close(release)
	})
}
