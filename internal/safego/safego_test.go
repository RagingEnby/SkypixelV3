package safego

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestCallReturnsAPanicAsAnError(t *testing.T) {
	err := Call(func() error { panic("boom") })
	var panicked *PanicError
	if !errors.As(err, &panicked) {
		t.Fatalf("got %v, want a *PanicError", err)
	}
	if panicked.Value != "boom" {
		t.Errorf("Value = %v, want boom", panicked.Value)
	}
	if !strings.Contains(string(panicked.Stack), "safego_test.go") {
		t.Errorf("the stack does not show where the panic happened:\n%s", panicked.Stack)
	}
	if text := err.Error(); !strings.HasPrefix(text, "panic: boom\n") {
		t.Errorf("Error() = %q, want it to start with the panic value", text)
	}
}

func TestCallPassesThroughTheError(t *testing.T) {
	want := errors.New("failed")
	if err := Call(func() error { return want }); err != want {
		t.Errorf("got %v, want %v", err, want)
	}
	if err := Call(func() error { return nil }); err != nil {
		t.Errorf("got %v, want nil", err)
	}
}

func TestCallRecoversAPanicWithNil(t *testing.T) {
	var panicked *PanicError
	if err := Call(func() error { panic(nil) }); !errors.As(err, &panicked) {
		t.Fatalf("got %v, want a *PanicError", err)
	}
}

// A panic in another goroutine is the case this package exists for: without
// Recover it would stop the test binary.
func TestRecoverInAGoroutine(t *testing.T) {
	var wg sync.WaitGroup
	var err error
	wg.Go(func() {
		defer Recover(&err)
		panic(errors.New("worker failed"))
	})
	wg.Wait()
	var panicked *PanicError
	if !errors.As(err, &panicked) {
		t.Fatalf("got %v, want a *PanicError", err)
	}
	if inner, ok := panicked.Value.(error); !ok || inner.Error() != "worker failed" {
		t.Errorf("Value = %v, want the panicked error", panicked.Value)
	}
}

func TestRecoverKeepsTheErrorWhenNothingPanics(t *testing.T) {
	want := errors.New("failed")
	err := func() (err error) {
		defer Recover(&err)
		return want
	}()
	if err != want {
		t.Errorf("got %v, want %v", err, want)
	}
}
