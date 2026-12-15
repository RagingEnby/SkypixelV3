package logging

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestRedact(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		secrets []string
		want    string
	}{
		{"replaces each secret", "token=abc uri=mongodb://x", []string{"abc", "mongodb://x"}, "token=[redacted] uri=[redacted]"},
		{"skips empty secrets", "nothing here", []string{"", ""}, "nothing here"},
		{"replaces every copy", "abc abc", []string{"abc"}, "[redacted] [redacted]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := Redact(test.text, test.secrets); got != test.want {
				t.Errorf("Redact() = %q, want %q", got, test.want)
			}
		})
	}
}

// Python: test_log_formatter_redacts_exception_text.
func TestFormatterRedactsErrorText(t *testing.T) {
	var out bytes.Buffer
	handler := NewHandler("test", []string{"private-token"}, Output{Writer: &out, Level: slog.LevelDebug})
	logger := slog.New(handler)
	logger.Error("Request failed for private-token", "error", errors.New("credential=private-token"))
	if strings.Contains(out.String(), "private-token") {
		t.Fatalf("the secret is in the log: %q", out.String())
	}
	if !strings.Contains(out.String(), Redacted) {
		t.Fatalf("the log has no redaction marker: %q", out.String())
	}
}

func TestLineLayoutMatchesPython(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(NewHandler(DefaultName, nil, Output{Writer: &out, Level: slog.LevelDebug}))
	Named(logger, "skypixel.test").Warn("Hello there.", "count", 3, "where", "a b")
	pattern := regexp.MustCompile(`^\[\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2},\d{3}:WARNING:skypixel\.test:\d+\] Hello there\. count=3 where="a b"\n$`)
	if !pattern.MatchString(out.String()) {
		t.Fatalf("unexpected line %q", out.String())
	}
	out.Reset()
	logger.With(slog.String(NameKey, "skypixel.other")).WithGroup("g").Info("x", "k", "v")
	if !strings.Contains(out.String(), ":INFO:skypixel.other:") || !strings.HasSuffix(out.String(), "] x g.k=v\n") {
		t.Fatalf("unexpected line %q", out.String())
	}
}

// Python: test_only_the_bot_logs_debug_messages.
func TestOnlyTheBotLogsDebugMessages(t *testing.T) {
	dir := t.TempDir()
	var console bytes.Buffer
	logs, err := Configure(dir, Options{Console: &console, Secrets: []string{"secret"}})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	ctx := context.Background()
	if logs.Discord.Enabled(ctx, slog.LevelDebug) {
		t.Error("the Discord logger records DEBUG")
	}
	if !logs.Bot.Enabled(ctx, slog.LevelDebug) {
		t.Error("the bot logger does not record DEBUG")
	}
	logs.Bot.Debug("debug line")
	logs.Bot.Info("info line secret")
	logs.Discord.Info("gateway line")
	if strings.Contains(console.String(), "debug line") || !strings.Contains(console.String(), "info line [redacted]") {
		t.Errorf("console got %q", console.String())
	}
	if strings.Contains(console.String(), "gateway line") {
		t.Error("Discord records reached the console")
	}
	botLog, _ := os.ReadFile(filepath.Join(dir, "skypixel.log"))
	if !strings.Contains(string(botLog), "debug line") || !strings.Contains(string(botLog), "info line [redacted]") {
		t.Errorf("skypixel.log got %q", botLog)
	}
	discordLog, _ := os.ReadFile(filepath.Join(dir, "disnake.log"))
	if !strings.Contains(string(discordLog), ":INFO:disnake:") || strings.Contains(string(discordLog), "info line") {
		t.Errorf("disnake.log got %q", discordLog)
	}
}

func TestExtraHandlersSeeBothLoggers(t *testing.T) {
	var extra bytes.Buffer
	logs, err := Configure(t.TempDir(), Options{
		Console: &bytes.Buffer{},
		Extra:   []slog.Handler{slog.NewTextHandler(&extra, &slog.HandlerOptions{Level: slog.LevelError})},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	logs.Bot.Error("bot failure")
	logs.Discord.Error("gateway failure")
	logs.Bot.Info("not an error")
	if !strings.Contains(extra.String(), "bot failure") || !strings.Contains(extra.String(), "gateway failure") {
		t.Errorf("extra handler got %q", extra.String())
	}
	if strings.Contains(extra.String(), "not an error") {
		t.Error("extra handler level was ignored")
	}
}

func TestRotatingFileKeepsThreeBackups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.log")
	file, err := OpenRotating(path, 100, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	line := []byte(strings.Repeat("x", 39) + "\n")
	for range 20 {
		if _, err := file.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"test.log", "test.log.1", "test.log.2", "test.log.3"} {
		info, err := os.Stat(filepath.Join(filepath.Dir(path), name))
		if err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
		// Two 40-byte lines fit under 100 bytes; a third would reach it.
		if info.Size() > 80 {
			t.Errorf("%s has %d bytes", name, info.Size())
		}
	}
	if _, err := os.Stat(path + ".4"); !errors.Is(err, os.ErrNotExist) {
		t.Error("a fourth backup exists")
	}
}

// After a failed rotation, Python's RotatingFileHandler drops that record
// and opens the file again on the next one. Found in the phase 3 review.
func TestRotateFailureRecovers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only folder")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "bot.log")
	r, err := OpenRotating(path, 50, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var reported bytes.Buffer
	r.errOut = &reported
	first := strings.Repeat("a", 40) + "\n"
	if _, err := r.Write([]byte(first)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	_, err = r.Write([]byte(strings.Repeat("b", 40) + "\n"))
	if chmodErr := os.Chmod(dir, 0o755); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err == nil {
		t.Fatal("the rotation in a read-only folder did not fail")
	}
	if !strings.HasPrefix(reported.String(), "--- Logging error ---\n") {
		t.Errorf("the failure was not reported: %q", reported.String())
	}
	for range 3 {
		if _, err := r.Write([]byte("c\n")); err != nil {
			t.Fatalf("a write after the failed rotation failed: %v", err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := first + "c\nc\nc\n"; string(data) != want {
		t.Errorf("bot.log = %q, want %q", data, want)
	}
}

// Python 3.14 never rotates an empty file, so one line longer than
// maxBytes goes into the current file.
func TestRotatingFileKeepsALongLineInAnEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.log")
	file, err := OpenRotating(path, 10, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	long := strings.Repeat("x", 20) + "\n"
	if _, err := file.Write([]byte(long)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an empty file was rotated")
	}
	if _, err := file.Write([]byte("y\n")); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("the full file was not rotated: %v", err)
	}
	if string(backup) != long {
		t.Errorf("test.log.1 = %q, want %q", backup, long)
	}
}

func TestRotatingFileRejectsWritesAfterClose(t *testing.T) {
	file, err := OpenRotating(filepath.Join(t.TempDir(), "test.log"), 100, 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("x\n")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write after Close = %v, want os.ErrClosed", err)
	}
}

func TestDiscordURLTokensAreRemovedBeforeReporting(t *testing.T) {
	var console, extra bytes.Buffer
	logs, err := Configure(t.TempDir(), Options{Console: &console, Extra: []slog.Handler{slog.NewTextHandler(&extra, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	const callback = "https://discord.com/api/v9/interactions/42/example-token.1/callback"
	const webhook = "https://discord.com/api/webhooks/43/example-token.2?wait=true"
	logs.Bot.Error("failed", "error", errors.New(callback+" "+webhook))
	DiscordgoLogger(logs.Discord)(discordgo.LogWarning, 1, "retry %s %s", callback, webhook)
	for _, line := range []string{console.String(), extra.String()} {
		if strings.Contains(line, "example-token") || !strings.Contains(line, "[redacted]/callback") || !strings.Contains(line, "[redacted]?wait=true") {
			t.Errorf("unexpected log %q", line)
		}
	}
}
