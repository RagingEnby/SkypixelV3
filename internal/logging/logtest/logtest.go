// Package logtest records log lines in tests, like Python's assertLogs.
package logtest

import (
	"context"
	"log/slog"
	"sync"
)

// Line is one recorded log line.
type Line struct {
	Level   slog.Level
	Message string
	// Error is the "error" attribute, or nil.
	Error error
}

// Recorder is a slog handler that keeps every line logged through it.
type Recorder struct {
	mu    sync.Mutex
	lines []Line
}

// New returns a Recorder and a logger that writes to it.
func New() (*Recorder, *slog.Logger) {
	recorder := &Recorder{}
	return recorder, slog.New(recorder)
}

// Enabled reports true for every level.
func (r *Recorder) Enabled(context.Context, slog.Level) bool { return true }

// Handle records one line.
func (r *Recorder) Handle(_ context.Context, record slog.Record) error {
	line := Line{Level: record.Level, Message: record.Message}
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "error" {
			if err, ok := attr.Value.Any().(error); ok {
				line.Error = err
			}
		}
		return true
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	return nil
}

// WithAttrs returns the same recorder. Tests check messages, not attributes.
func (r *Recorder) WithAttrs([]slog.Attr) slog.Handler { return r }

// WithGroup returns the same recorder.
func (r *Recorder) WithGroup(string) slog.Handler { return r }

// Lines returns the recorded lines at or above level.
func (r *Recorder) Lines(level slog.Level) []Line {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Line
	for _, line := range r.lines {
		if line.Level >= level {
			out = append(out, line)
		}
	}
	return out
}

// Messages returns the messages of the recorded lines at or above level.
func (r *Recorder) Messages(level slog.Level) []string {
	var out []string
	for _, line := range r.Lines(level) {
		out = append(out, line.Message)
	}
	return out
}

// Reset forgets every recorded line.
func (r *Recorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = nil
}
