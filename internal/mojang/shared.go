package mojang

import (
	"context"
	"errors"
	"sync"
)

var errInterrupted = errors.New("the shared request did not finish")

// SharedRequests runs one request per key and shares its result with every
// caller that asks for the same key while it runs.
//
// A caller whose context is cancelled stops waiting, but the request goes on
// for the other callers. Only Close cancels a running request.
type SharedRequests[T any] struct {
	name string

	mu     sync.Mutex
	calls  map[string]*sharedCall[T]
	ctx    context.Context
	cancel context.CancelFunc
}

type sharedCall[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// NewSharedRequests returns an empty group. name labels the group for logs.
func NewSharedRequests[T any](name string) *SharedRequests[T] {
	ctx, cancel := context.WithCancel(context.Background())
	return &SharedRequests[T]{
		name:   name,
		calls:  make(map[string]*sharedCall[T]),
		ctx:    ctx,
		cancel: cancel,
	}
}

// Name returns the label given to NewSharedRequests.
func (s *SharedRequests[T]) Name() string { return s.name }

// Len returns the number of requests in flight.
func (s *SharedRequests[T]) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

// Run returns the result of fn for key. If a request for key is already in
// flight, Run waits for that one and does not call fn.
//
// fn gets the group's context, not ctx, so that one caller giving up does not
// stop the request for the others. Run returns ctx.Err() when ctx ends first.
func (s *SharedRequests[T]) Run(
	ctx context.Context, key string, fn func(ctx context.Context) (T, error),
) (T, error) {
	s.mu.Lock()
	call, running := s.calls[key]
	if !running {
		call = &sharedCall[T]{done: make(chan struct{})}
		s.calls[key] = call
		go s.run(s.ctx, key, call, fn)
	}
	s.mu.Unlock()

	select {
	case <-call.done:
		return call.value, call.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func (s *SharedRequests[T]) run(
	ctx context.Context, key string, call *sharedCall[T], fn func(ctx context.Context) (T, error),
) {
	// The deferred calls also run when fn panics, so no waiter is left
	// blocked while the panic unwinds.
	defer close(call.done)
	defer func() {
		s.mu.Lock()
		if s.calls[key] == call {
			delete(s.calls, key)
		}
		s.mu.Unlock()
	}()
	// A waiter that wakes up while a panic in fn unwinds sees this error
	// instead of a zero value with no error.
	call.err = errInterrupted
	call.value, call.err = fn(ctx)
}

// Close cancels every request in flight and waits for them to return. It
// returns ctx.Err() if ctx ends before they do. The group can be used again
// after Close.
func (s *SharedRequests[T]) Close(ctx context.Context) error {
	s.mu.Lock()
	running := make([]*sharedCall[T], 0, len(s.calls))
	for _, call := range s.calls {
		running = append(running, call)
	}
	s.cancel()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.mu.Unlock()

	for _, call := range running {
		select {
		case <-call.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
