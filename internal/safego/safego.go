// Package safego turns a panic in a worker goroutine into an error, so one
// panic does not stop the whole process. It imports nothing from this
// module, so any package can use it without an import cycle.
package safego

import (
	"fmt"
	"runtime/debug"
)

// PanicError is a recovered panic. It has the same fields and text as
// bot.PanicError.
type PanicError struct {
	Value any // the value passed to panic, of any type
	Stack []byte
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("panic: %v\n%s", e.Value, e.Stack)
}

// Recover stores a recovered panic in *err as a *PanicError. Call it with
// defer, as defer safego.Recover(&err); recover only works in a function
// that defer calls directly. When nothing panics, *err is left alone.
func Recover(err *error) {
	if value := recover(); value != nil {
		*err = &PanicError{Value: value, Stack: debug.Stack()}
	}
}

// Call runs fn and returns its error, or a *PanicError if fn panics.
func Call(fn func() error) (err error) {
	defer Recover(&err)
	return fn()
}
