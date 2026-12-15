package owner

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/types"
)

// Action names.
const (
	HelpAction          string = "help"
	TrackerStateAction  string = "tracker-state"
	ReloadCatalogAction string = "reload-catalog"
	RuntimeAction       string = "runtime"
	ServersAction       string = "servers"
)

// MessageLimit is the most characters Discord accepts in one message.
const MessageLimit int = 2000

// Request is the action an Execute message names, with its arguments.
type Request struct {
	Action string
	Args   []string
}

// ParseRequest reads the action from an Execute message. A message that
// starts with a code fence is cut the way Python cut owner code, with
// Source. Any other message is read whole, without bidi marks, smart quotes,
// and surrounding backticks. The first word is the action and the rest are
// its arguments.
func ParseRequest(content string) Request {
	clean := strings.NewReplacer(
		"\u2069", "", "\u2068", "",
		"\u201c", `"`, "\u201d", `"`, "\u2019", "'", "\u2018", "'",
	).Replace(content)
	text := ""
	if strings.HasPrefix(strings.TrimSpace(clean), "```") {
		text = Source(content)
	}
	if strings.TrimSpace(text) == "" {
		text = strings.Trim(strings.TrimSpace(clean), "`")
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return Request{}
	}
	return Request{Action: words[0], Args: words[1:]}
}

// NoActionError is the result of a message that names no action.
type NoActionError struct{}

func (NoActionError) Error() string { return "the message names no action; send help for the list" }

// UnknownActionError is the result of a message that names an action that
// does not exist.
type UnknownActionError struct {
	Name string
}

func (e UnknownActionError) Error() string {
	return fmt.Sprintf("unknown action %q; send help for the list", e.Name)
}

// UsageError is the result of an action called with the wrong arguments.
type UsageError struct {
	Usage string
}

func (e UsageError) Error() string { return "usage: " + e.Usage }

// UnknownStateError is the result of tracker-state with a row name that no
// tracker uses.
type UnknownStateError struct {
	Name  string
	Known []string
}

func (e UnknownStateError) Error() string {
	return fmt.Sprintf("no tracker saves state as %q; the names are %s", e.Name, strings.Join(e.Known, ", "))
}

// MissingStateError is the result of tracker-state for a row that is not
// saved yet.
type MissingStateError struct {
	Name string
}

func (e MissingStateError) Error() string {
	return fmt.Sprintf("the %s state is not saved yet", e.Name)
}

// MissingDependencyError is the result of an action whose dependency the
// bot does not have.
type MissingDependencyError struct {
	What string
}

func (e MissingDependencyError) Error() string { return "the bot has no " + e.What }

// StateReader reads a tracker's saved state row. *store.DB implements it.
type StateReader interface {
	LoadState(ctx context.Context, tracker string) (json.RawMessage, bool, error)
}

// CatalogLoader reloads the item catalog. *catalog.Catalog implements it.
type CatalogLoader interface {
	Load(ctx context.Context, storageDir string) error
	Items() []types.SkyblockItem
}

// RuntimeStats are the Go runtime numbers the runtime action shows.
type RuntimeStats struct {
	GoVersion  string
	Goroutines int
	// HeapInUse is the bytes in heap spans in use.
	HeapInUse uint64
	// Sys is the bytes the runtime got from the OS.
	Sys   uint64
	NumGC uint32
}

// ReadRuntimeStats reads the stats of this process.
func ReadRuntimeStats() RuntimeStats {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	return RuntimeStats{
		GoVersion:  runtime.Version(),
		Goroutines: runtime.NumGoroutine(),
		HeapInUse:  memory.HeapInuse,
		Sys:        memory.Sys,
		NumGC:      memory.NumGC,
	}
}

// ActionDeps are what the actions read. Every field is optional; an action
// whose dependency is missing reports an error.
type ActionDeps struct {
	// State reads saved tracker state.
	State StateReader
	// StateNames are the state rows tracker-state may show.
	StateNames []string
	// Catalog is the item catalog that reload-catalog loads again.
	Catalog CatalogLoader
	// StorageDir is where the catalog keeps items.json.
	StorageDir string
	// Servers returns the ids of the servers the bot is in.
	Servers func() []int64
	// Started is when the bot started, for the uptime.
	Started time.Time
	// Now returns the current time. Nil uses time.Now.
	Now func() time.Time
	// Stats reads the runtime stats. Nil uses ReadRuntimeStats.
	Stats func() RuntimeStats
}

// action is one owner action.
type action struct {
	name  string
	usage string
	help  string
	// args is how many arguments the action takes.
	args int
	run  func(ctx context.Context, args []string) (string, error)
}

// Actions is the Runner for the Execute command. It runs a fixed list of
// actions instead of Python's exec(). None of them writes tracker
// state or sends to subscribed channels.
type Actions struct {
	deps    ActionDeps
	actions []action
}

// NewActions returns the runner.
func NewActions(deps ActionDeps) *Actions {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Stats == nil {
		deps.Stats = ReadRuntimeStats
	}
	deps.StateNames = slices.Sorted(slices.Values(deps.StateNames))
	a := &Actions{deps: deps}
	a.actions = []action{
		{name: HelpAction, usage: HelpAction, help: "list the actions.", run: a.help},
		{
			name:  TrackerStateAction,
			usage: TrackerStateAction + " <name>",
			help:  "show a tracker's saved state.",
			args:  1,
			run:   a.trackerState,
		},
		{name: ReloadCatalogAction, usage: ReloadCatalogAction, help: "load the item catalog again.", run: a.reloadCatalog},
		{name: RuntimeAction, usage: RuntimeAction, help: "show the Go version, uptime, goroutines, and memory.", run: a.runtimeStats},
		{name: ServersAction, usage: ServersAction, help: "show how many servers the bot is in.", run: a.servers},
	}
	return a
}

// Names returns the action names in help order.
func (a *Actions) Names() []string {
	names := make([]string, len(a.actions))
	for i, act := range a.actions {
		names[i] = act.name
	}
	return names
}

// StateNames returns the state rows tracker-state may show, sorted.
func (a *Actions) StateNames() []string { return slices.Clone(a.deps.StateNames) }

// Run runs the action the message names and sends its output. An error
// goes through the command's failure path, as a failed Python run did.
func (a *Actions) Run(ctx context.Context, call Call) error {
	content := ""
	if call.Message != nil {
		content = call.Message.Content
	}
	output, err := a.Do(ctx, ParseRequest(content))
	if err != nil {
		return err
	}
	return call.Interaction.Send(ctx, bot.Message{Ephemeral: true, Content: output})
}

// Do runs one request and returns the message to send.
func (a *Actions) Do(ctx context.Context, req Request) (string, error) {
	if req.Action == "" {
		return "", NoActionError{}
	}
	for _, act := range a.actions {
		if act.name != req.Action {
			continue
		}
		if len(req.Args) != act.args {
			return "", UsageError{Usage: act.usage}
		}
		return act.run(ctx, req.Args)
	}
	return "", UnknownActionError{Name: req.Action}
}

func (a *Actions) help(context.Context, []string) (string, error) {
	var out strings.Builder
	out.WriteString("Owner actions:\n")
	for _, act := range a.actions {
		fmt.Fprintf(&out, "`%s`: %s\n", act.usage, act.help)
	}
	if len(a.deps.StateNames) > 0 {
		fmt.Fprintf(&out, "State names: %s", strings.Join(a.deps.StateNames, ", "))
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

func (a *Actions) trackerState(ctx context.Context, args []string) (string, error) {
	name := args[0]
	if !slices.Contains(a.deps.StateNames, name) {
		return "", UnknownStateError{Name: name, Known: a.deps.StateNames}
	}
	if a.deps.State == nil {
		return "", MissingDependencyError{What: "state database"}
	}
	document, ok, err := a.deps.State.LoadState(ctx, name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", MissingStateError{Name: name}
	}
	return codeBlock(string(document)), nil
}

func (a *Actions) reloadCatalog(ctx context.Context, _ []string) (string, error) {
	if a.deps.Catalog == nil {
		return "", MissingDependencyError{What: "item catalog"}
	}
	if err := a.deps.Catalog.Load(ctx, a.deps.StorageDir); err != nil {
		return "", err
	}
	return fmt.Sprintf("Loaded %d items.", len(a.deps.Catalog.Items())), nil
}

func (a *Actions) runtimeStats(context.Context, []string) (string, error) {
	stats := a.deps.Stats()
	lines := []string{"Go version: " + stats.GoVersion}
	if !a.deps.Started.IsZero() {
		lines = append(lines, "Uptime: "+a.deps.Now().Sub(a.deps.Started).Round(time.Second).String())
	}
	lines = append(lines,
		fmt.Sprintf("Goroutines: %d", stats.Goroutines),
		"Heap in use: "+mebibytes(stats.HeapInUse),
		"Memory from the OS: "+mebibytes(stats.Sys),
		fmt.Sprintf("GC cycles: %d", stats.NumGC),
	)
	return strings.Join(lines, "\n"), nil
}

func (a *Actions) servers(context.Context, []string) (string, error) {
	if a.deps.Servers == nil {
		return "", MissingDependencyError{What: "server list"}
	}
	return fmt.Sprintf("The bot is in %d servers.", len(a.deps.Servers())), nil
}

func mebibytes(n uint64) string {
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// codeBlock wraps text in a code block that fits in one message. Text that
// is too long is cut, and a note after the block says how much was kept.
func codeBlock(text string) string {
	// A fence inside the text would end the block early.
	text = strings.ReplaceAll(text, "```", "``\u200b`")
	const open, end = "```json\n", "\n```"
	total := utf8.RuneCountInString(text)
	if utf8.RuneCountInString(open)+total+utf8.RuneCountInString(end) <= MessageLimit {
		return open + text + end
	}
	note := fmt.Sprintf("\nCut to the first %%d of %d characters.", total)
	// The note's number has at most as many digits as total.
	room := MessageLimit - utf8.RuneCountInString(open) - utf8.RuneCountInString(end) -
		utf8.RuneCountInString(fmt.Sprintf(note, total))
	kept := firstRunes(text, room)
	return open + kept + end + fmt.Sprintf(note, utf8.RuneCountInString(kept))
}

// firstRunes returns the first n code points of text.
func firstRunes(text string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range text {
		if count == n {
			return text[:i]
		}
		count++
	}
	return text
}
