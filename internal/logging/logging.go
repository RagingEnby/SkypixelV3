// Package logging sets up the bot's log files: skypixel.log for the bot,
// disnake.log for the Discord library, and the console. Every line has the
// Python bot's layout, and secrets are replaced with [redacted].
package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
)

// NameKey is the attribute that names a logger, like a Python logger name.
// The handler prints it in the name slot instead of as an attribute.
const NameKey string = "logger"

// DefaultName is printed when a record has no NameKey attribute.
const DefaultName string = "skypixel"

// DiscordName is the logger name for records from discordgo. Python used
// the disnake logger, so the file keeps the name disnake.log.
const DiscordName string = "disnake"

const (
	// MaxBytes is the size at which a log file rotates.
	MaxBytes int64 = 10_000_000
	// BackupCount is how many rotated files are kept, as name.1 to name.3.
	BackupCount int = 3
	// Redacted replaces each secret in a log line.
	Redacted string = "[redacted]"
)

// Named returns a logger whose records carry name in the name slot.
func Named(logger *slog.Logger, name string) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}
	return logger.With(slog.String(NameKey, name))
}

// Discord puts short-lived credentials in the URL path. Network errors and
// retry logs can contain that URL even when the request body is omitted.
var discordToken = regexp.MustCompile(`(/(?:interactions|webhooks)/[0-9]+/)[^/?#\s"\\]+`)

// Redact removes Discord URL tokens and every non-empty configured secret.
func Redact(text string, secrets []string) string {
	if strings.Contains(text, "/interactions/") || strings.Contains(text, "/webhooks/") {
		text = discordToken.ReplaceAllString(text, "${1}"+Redacted)
	}
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, Redacted)
		}
	}
	return text
}

// ErrorInbox is the optional host-local error reporter. Python imported a
// gitignored error_inbox_client module when it existed. In Go, a host-local
// file in cmd/skypixel can set one. Install returns a handler that receives
// every record from the bot and Discord loggers, as the Python module
// received records from the root and disnake loggers.
type ErrorInbox interface {
	Install(app string, projectRoot string, secrets []string) (slog.Handler, error)
}

// Options configures Configure.
type Options struct {
	// Secrets are replaced with [redacted] in every line.
	Secrets []string
	// Console receives INFO and above. It defaults to os.Stdout.
	Console io.Writer
	// Extra handlers receive every record from both loggers, such as the
	// error inbox. They apply their own level checks.
	Extra []slog.Handler
}

// Logs holds the configured loggers and their files.
type Logs struct {
	// Bot logs DEBUG and above to skypixel.log and INFO and above to the
	// console.
	Bot *slog.Logger
	// Discord logs INFO and above to disnake.log only, like the disnake
	// logger with propagate turned off.
	Discord *slog.Logger
	files   []*RotatingFile
}

// Configure creates the storage folder and opens the log files in it.
func Configure(storageDir string, opts Options) (*Logs, error) {
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create the storage folder: %w", err)
	}
	console := opts.Console
	if console == nil {
		console = os.Stdout
	}
	botFile, err := OpenRotating(filepath.Join(storageDir, "skypixel.log"), MaxBytes, BackupCount)
	if err != nil {
		return nil, err
	}
	discordFile, err := OpenRotating(filepath.Join(storageDir, "disnake.log"), MaxBytes, BackupCount)
	if err != nil {
		_ = botFile.Close()
		return nil, err
	}
	// Only the bot's own records go to DEBUG. Python set the root logger to
	// INFO and the skypixel logger to DEBUG, so library chatter stayed out.
	bot := NewHandler(DefaultName, opts.Secrets,
		Output{Writer: botFile, Level: slog.LevelDebug},
		Output{Writer: console, Level: slog.LevelInfo},
	)
	discord := NewHandler(DiscordName, opts.Secrets,
		Output{Writer: discordFile, Level: slog.LevelInfo},
	)
	return &Logs{
		Bot:     slog.New(withExtra(bot, opts.Extra)),
		Discord: slog.New(withExtra(discord, opts.Extra)),
		files:   []*RotatingFile{botFile, discordFile},
	}, nil
}

// Close closes the log files.
func (l *Logs) Close() error {
	var errs []error
	for _, file := range l.files {
		errs = append(errs, file.Close())
	}
	return errors.Join(errs...)
}

// DiscordgoLogger returns a function for discordgo.Logger that sends the
// library's messages to logger at the matching level.
func DiscordgoLogger(logger *slog.Logger) func(msgL, caller int, format string, a ...any) {
	return func(msgL, caller int, format string, a ...any) {
		level := slog.LevelDebug
		switch msgL {
		case discordgo.LogError:
			level = slog.LevelError
		case discordgo.LogWarning:
			level = slog.LevelWarn
		case discordgo.LogInformational:
			level = slog.LevelInfo
		}
		ctx := context.Background()
		if !logger.Enabled(ctx, level) {
			return
		}
		var pcs [1]uintptr
		// discordgo's msglog passes the frame count from itself to the call
		// site. Add runtime.Callers and this function.
		runtime.Callers(caller+2, pcs[:])
		record := slog.NewRecord(time.Now(), level, fmt.Sprintf(format, a...), pcs[0])
		_ = logger.Handler().Handle(ctx, record)
	}
}

// Output is one destination of a Handler with its own minimum level.
type Output struct {
	Writer io.Writer
	Level  slog.Level
}

// Handler formats records as the Python bot did:
//
//	[2026-12-10 12:00:00,123:INFO:skypixel.storage.database:42] message
//
// Attributes other than the logger name follow the message as key=value.
// The whole line, attributes included, is redacted.
type Handler struct {
	name    string
	secrets []string
	outputs []Output
	// attrs is the preformatted " key=value" text from WithAttrs.
	attrs  string
	group  string
	writeM *sync.Mutex
}

// NewHandler returns a handler that writes to each output whose level the
// record meets. name is used when a record has no NameKey attribute.
func NewHandler(name string, secrets []string, outputs ...Output) *Handler {
	return &Handler{
		name:    name,
		secrets: secrets,
		outputs: outputs,
		writeM:  &sync.Mutex{},
	}
}

// Enabled reports whether any output takes the level.
func (h *Handler) Enabled(_ context.Context, level slog.Level) bool {
	for _, output := range h.outputs {
		if level >= output.Level {
			return true
		}
	}
	return false
}

// Handle formats and writes the record.
func (h *Handler) Handle(_ context.Context, record slog.Record) error {
	line := h.Format(record)
	h.writeM.Lock()
	defer h.writeM.Unlock()
	var errs []error
	for _, output := range h.outputs {
		if record.Level >= output.Level {
			if _, err := io.WriteString(output.Writer, line); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Format returns the redacted line for the record, with a trailing newline.
func (h *Handler) Format(record slog.Record) string {
	name := h.name
	var attrs strings.Builder
	attrs.WriteString(h.attrs)
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == NameKey && h.group == "" {
			name = attr.Value.String()
			return true
		}
		appendAttr(&attrs, h.group, attr)
		return true
	})
	line := 0
	if record.PC != 0 {
		frames := runtime.CallersFrames([]uintptr{record.PC})
		frame, _ := frames.Next()
		line = frame.Line
	}
	var text strings.Builder
	text.WriteByte('[')
	text.WriteString(pythonTime(record.Time))
	text.WriteByte(':')
	text.WriteString(levelName(record.Level))
	text.WriteByte(':')
	text.WriteString(name)
	text.WriteByte(':')
	text.WriteString(strconv.Itoa(line))
	text.WriteString("] ")
	text.WriteString(record.Message)
	text.WriteString(attrs.String())
	text.WriteByte('\n')
	return Redact(text.String(), h.secrets)
}

// WithAttrs returns a handler that adds the attributes to every record.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	var text strings.Builder
	text.WriteString(h.attrs)
	for _, attr := range attrs {
		if attr.Key == NameKey && h.group == "" {
			clone.name = attr.Value.String()
			continue
		}
		appendAttr(&text, h.group, attr)
	}
	clone.attrs = text.String()
	return &clone
}

// WithGroup returns a handler that prefixes later attribute keys.
func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := *h
	if clone.group != "" {
		clone.group += "." + name
	} else {
		clone.group = name
	}
	return &clone
}

func appendAttr(text *strings.Builder, group string, attr slog.Attr) {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return
	}
	key := attr.Key
	if group != "" {
		key = group + "." + key
	}
	if attr.Value.Kind() == slog.KindGroup {
		for _, inner := range attr.Value.Group() {
			appendAttr(text, key, inner)
		}
		return
	}
	text.WriteByte(' ')
	text.WriteString(key)
	text.WriteByte('=')
	value := attr.Value.String()
	if value == "" || strings.ContainsAny(value, " \t\n\"=") {
		value = strconv.Quote(value)
	}
	text.WriteString(value)
}

// pythonTime formats t like logging.Formatter's default asctime.
func pythonTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}
	return t.Format("2006-01-02 15:04:05") + "," + fmt.Sprintf("%03d", t.Nanosecond()/int(time.Millisecond))
}

func levelName(level slog.Level) string {
	switch {
	case level >= slog.LevelError+4:
		return "CRITICAL"
	case level >= slog.LevelError:
		return "ERROR"
	case level >= slog.LevelWarn:
		return "WARNING"
	case level >= slog.LevelInfo:
		return "INFO"
	default:
		return "DEBUG"
	}
}

// fanout sends each record to the main handler and to the extra handlers.
type fanout struct {
	handlers []slog.Handler
}

func withExtra(main slog.Handler, extra []slog.Handler) slog.Handler {
	if len(extra) == 0 {
		return main
	}
	return &fanout{handlers: append([]slog.Handler{main}, extra...)}
}

func (f *fanout) Enabled(ctx context.Context, level slog.Level) bool {
	for _, handler := range f.handlers {
		if handler.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

// Extra handlers receive structured records before Handler.Format runs.
func safeAttrs(attrs []slog.Attr) []slog.Attr {
	result := make([]slog.Attr, len(attrs))
	for i, attr := range attrs {
		result[i] = safeAttr(attr)
	}
	return result
}

func safeAttr(attr slog.Attr) slog.Attr {
	v := attr.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		attr.Value = slog.GroupValue(safeAttrs(v.Group())...)
	} else if text := v.String(); discordToken.MatchString(text) {
		attr.Value = slog.StringValue(Redact(text, nil))
	}
	return attr
}

func (f *fanout) Handle(ctx context.Context, record slog.Record) error {
	safe := slog.NewRecord(record.Time, record.Level, Redact(record.Message, nil), record.PC)
	record.Attrs(func(attr slog.Attr) bool { safe.AddAttrs(safeAttr(attr)); return true })
	var errs []error
	for _, handler := range f.handlers {
		if handler.Enabled(ctx, record.Level) {
			errs = append(errs, handler.Handle(ctx, safe.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (f *fanout) WithAttrs(attrs []slog.Attr) slog.Handler {
	handlers := make([]slog.Handler, len(f.handlers))
	for i, handler := range f.handlers {
		handlers[i] = handler.WithAttrs(safeAttrs(attrs))
	}
	return &fanout{handlers: handlers}
}

func (f *fanout) WithGroup(name string) slog.Handler {
	handlers := make([]slog.Handler, len(f.handlers))
	for i, handler := range f.handlers {
		handlers[i] = handler.WithGroup(name)
	}
	return &fanout{handlers: handlers}
}

// RotatingFile is an append-only file that rotates like Python's
// RotatingFileHandler: before a write that would reach maxBytes, name.2
// becomes name.3, name.1 becomes name.2, and name becomes name.1.
//
// A failed open or rotation drops that one write and reports it on stderr,
// as Python's handleError does, and leaves the file closed. The next write
// opens the file again, so a passing problem such as a full disk does not
// stop file logging for good.
type RotatingFile struct {
	mu          sync.Mutex
	path        string
	maxBytes    int64
	backupCount int
	file        *os.File
	size        int64
	closed      bool
	// errOut receives write errors. Tests replace it.
	errOut io.Writer
}

// OpenRotating opens path for appending.
func OpenRotating(path string, maxBytes int64, backupCount int) (*RotatingFile, error) {
	r := &RotatingFile{path: path, maxBytes: maxBytes, backupCount: backupCount, errOut: os.Stderr}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *RotatingFile) open() error {
	file, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("stat log file: %w", err)
	}
	r.file = file
	r.size = info.Size()
	return nil
}

// Write appends p, rotating first when p would take the file to maxBytes.
// After Close it returns os.ErrClosed.
func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, os.ErrClosed
	}
	n, err := r.write(p)
	if err != nil && r.errOut != nil {
		_, _ = fmt.Fprintf(r.errOut, "--- Logging error ---\n%v\n", err)
	}
	return n, err
}

func (r *RotatingFile) write(p []byte) (int, error) {
	if r.file == nil {
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	if r.shouldRotate(p) {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.file.Write(p)
	r.size += int64(n)
	return n, err
}

// shouldRotate follows Python 3.14's shouldRollover. An empty file never
// rotates, so one line longer than maxBytes still goes into it, and a path
// that is not a regular file is never renamed.
func (r *RotatingFile) shouldRotate(p []byte) bool {
	if r.maxBytes <= 0 || r.size == 0 {
		return false
	}
	// Python compares the character count of the line. Most lines are
	// ASCII, so the rune count keeps the same rotation points.
	if r.size+int64(utf8.RuneCount(p)) < r.maxBytes {
		return false
	}
	info, err := os.Stat(r.path)
	return err != nil || info.Mode().IsRegular()
}

// rotate leaves r.file nil when it fails, so the next write opens the file
// again, as Python's emit does after a failed doRollover.
func (r *RotatingFile) rotate() error {
	closeErr := r.file.Close()
	r.file = nil
	if closeErr != nil {
		return fmt.Errorf("close log file: %w", closeErr)
	}
	for i := r.backupCount - 1; i > 0; i-- {
		source := r.path + "." + strconv.Itoa(i)
		target := r.path + "." + strconv.Itoa(i+1)
		if _, err := os.Stat(source); err == nil {
			_ = os.Remove(target)
			if err := os.Rename(source, target); err != nil {
				return fmt.Errorf("rotate log file: %w", err)
			}
		}
	}
	if r.backupCount > 0 {
		target := r.path + ".1"
		_ = os.Remove(target)
		if err := os.Rename(r.path, target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rotate log file: %w", err)
		}
	} else if err := os.Truncate(r.path, 0); err != nil {
		return fmt.Errorf("truncate log file: %w", err)
	}
	return r.open()
}

// Close closes the file. Later writes fail.
func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	return err
}
