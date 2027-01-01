package store

import (
	"context"
	"fmt"
	"reflect"
	"sync"
)

type expectMode int

const (
	expectAny expectMode = iota
	expectMissing
	expectValue
)

// Expect is a condition on a key's current value for SetAndSave and
// RemoveAndSave. The zero value is AnyValue.
type Expect[V any] struct {
	mode  expectMode
	value V
}

// AnyValue skips the check, like Python's ANY_VALUE.
func AnyValue[V any]() Expect[V] { return Expect[V]{} }

// Missing requires the key to be absent, like Python's MISSING.
func Missing[V any]() Expect[V] { return Expect[V]{mode: expectMissing} }

// Holding requires the key to hold a value deeply equal to value.
func Holding[V any](value V) Expect[V] { return Expect[V]{mode: expectValue, value: value} }

// State is one tracker's state, kept in memory and saved to the database,
// like Python's TrackerState. The in-memory copy changes only after a save
// commits, so a failed save leaves the tracker on its old state and the
// next poll tries again.
//
// V is the type of each value. Use json.RawMessage for free-form JSON.
// State is safe for concurrent use. Saves run one at a time.
type State[V any] struct {
	db      *DB
	tracker string
	saveMu  sync.Mutex
	mu      sync.RWMutex
	data    *Map[V]
	exists  bool
}

// NewState loads the tracker's saved state. A tracker with no row starts
// empty, and Exists reports false until its first save.
func NewState[V any](ctx context.Context, db *DB, tracker string) (*State[V], error) {
	document, exists, err := db.LoadState(ctx, tracker)
	if err != nil {
		return nil, err
	}
	data := NewMap[V](0)
	if exists {
		if err := data.UnmarshalJSON(document); err != nil {
			return nil, fmt.Errorf("decode %s state: %w", tracker, err)
		}
	}
	return &State[V]{db: db, tracker: tracker, data: data, exists: exists}, nil
}

// Tracker returns the state row's name.
func (s *State[V]) Tracker() string { return s.tracker }

// Exists reports whether the tracker had saved state when it loaded, or has
// saved since. Trackers use it to tell a first run from an empty state.
func (s *State[V]) Exists() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.exists
}

// Data returns the current state. The map is shared and read-only: a save
// replaces it with a new map instead of changing it. Clone it to edit.
func (s *State[V]) Data() *Map[V] {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data
}

// Get returns the value for key.
func (s *State[V]) Get(key string) (V, bool) { return s.Data().Get(key) }

// Has reports whether key is present.
func (s *State[V]) Has(key string) bool { return s.Data().Has(key) }

// Len returns the number of keys.
func (s *State[V]) Len() int { return s.Data().Len() }

// SetLocal changes one key in memory without saving, like assigning to a
// Python TrackerState key.
//
// Call SetLocal only during setup, before any other goroutine can use the
// State. It does not take saveMu, so a save running at the same time (such
// as SetAndSave) can copy the data before the change and then replace it,
// and the change is lost.
func (s *State[V]) SetLocal(key string, value V) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := s.data.Clone()
	data.Set(key, value)
	s.data = data
}

// ResetLocal replaces the in-memory state without saving. The State owns
// data afterwards.
func (s *State[V]) ResetLocal(data *Map[V]) {
	if data == nil {
		data = NewMap[V](0)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = data
}

// Replace saves new state and the alerts it caused in one transaction. The
// State owns data afterwards; do not change it.
func (s *State[V]) Replace(ctx context.Context, data *Map[V], alerts []Alert) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	return s.replace(ctx, data, alerts)
}

// SetOptions are the conditions for SetAndSave.
type SetOptions[V any] struct {
	// Expected skips the write unless the key matches it.
	Expected Expect[V]
	// MaxSize, when above 0, skips adding a new key once the state holds
	// that many keys.
	MaxSize int
}

// SetAndSave saves one key and reports whether it was written. The
// conditions are checked under the save lock, so a concurrent remove or add
// cannot slip in between the check and the write.
func (s *State[V]) SetAndSave(ctx context.Context, key string, value V, options SetOptions[V]) (bool, error) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	current := s.Data()
	if !holds(current, key, options.Expected) {
		return false, nil
	}
	if options.MaxSize > 0 && !current.Has(key) && current.Len() >= options.MaxSize {
		return false, nil
	}
	data := current.Clone()
	data.Set(key, value)
	if err := s.replace(ctx, data, nil); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveAndSave removes one key and reports whether it was removed. expected
// skips the removal unless the key still matches it.
func (s *State[V]) RemoveAndSave(ctx context.Context, key string, expected Expect[V]) (bool, error) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	current := s.Data()
	if !current.Has(key) || !holds(current, key, expected) {
		return false, nil
	}
	data := current.Clone()
	data.Delete(key)
	if err := s.replace(ctx, data, nil); err != nil {
		return false, err
	}
	return true, nil
}

func holds[V any](data *Map[V], key string, expected Expect[V]) bool {
	switch expected.mode {
	case expectMissing:
		return !data.Has(key)
	case expectValue:
		value, ok := data.Get(key)
		return ok && reflect.DeepEqual(value, expected.value)
	default:
		return true
	}
}

func (s *State[V]) replace(ctx context.Context, data *Map[V], alerts []Alert) error {
	if data == nil {
		data = NewMap[V](0)
	}
	if err := s.db.Commit(ctx, s.tracker, data, alerts); err != nil {
		return err
	}
	s.mu.Lock()
	s.data = data
	s.exists = true
	s.mu.Unlock()
	s.db.logger.Debug(fmt.Sprintf("Saved %s state.", s.tracker))
	return nil
}
