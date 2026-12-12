// Package owner has the owner-only Execute message command. It is the Go
// port of skypixel/commands/owner.py.
//
// The Python command ran the message's text as Python code. Go has no eval,
// so the message goes to a Runner. The bot uses Actions, which runs one of
// a fixed list of actions that the message names. With no runner
// the command runs nothing and reports NoRunnerError the way Python
// reported a failed run.
package owner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/bot"
	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
	"github.com/RagingEnby/SkypixelV3/internal/safego"
)

// LoggerName is the Python logger name of commands/owner.py.
const LoggerName string = "skypixel.commands.owner"

// CommandName is the name of the message command.
const CommandName string = "Execute"

// Reactions on the target message after a run.
const (
	SuccessEmoji string = "✅"
	FailureEmoji string = "❌"
)

// errorLimit is how many code points of the error the reply keeps.
const errorLimit int = 1900

// Interaction is the part of a message command interaction that Execute
// uses. *bot.Interaction implements it.
type Interaction interface {
	UserID() int64
	TargetMessage() *discordgo.Message
	Send(ctx context.Context, msg bot.Message) error
	Defer(ctx context.Context, opts bot.DeferOptions) error
}

// Call is one run of owner code.
type Call struct {
	// Source is the code from the message, without the first line, the
	// code fence, and smart quotes.
	Source string
	// Message is the message the command was used on.
	Message *discordgo.Message
	// Interaction is the command interaction.
	Interaction Interaction
	// Bot is the running bot. Nil in tests.
	Bot *bot.Bot
}

// Runner runs owner code. Python compiled the source into an async function
// and awaited it, with the bot's globals in scope.
type Runner interface {
	Run(ctx context.Context, call Call) error
}

// RunnerFunc is a Runner made from a function.
type RunnerFunc func(ctx context.Context, call Call) error

// Run calls f.
func (f RunnerFunc) Run(ctx context.Context, call Call) error { return f(ctx, call) }

// NoRunnerError is the result of every run when no Runner is set.
type NoRunnerError struct{}

func (NoRunnerError) Error() string {
	return "the Go bot cannot run Python code, and no owner command runner is set"
}

// Reactor adds a reaction to a message.
type Reactor interface {
	React(ctx context.Context, channelID, messageID, emoji string) error
}

// SessionReactor reacts through a discordgo session.
type SessionReactor struct {
	Session *discordgo.Session
}

// React adds emoji to the message.
func (s SessionReactor) React(ctx context.Context, channelID, messageID, emoji string) error {
	return s.Session.MessageReactionAdd(channelID, messageID, emoji, discordgo.WithContext(ctx))
}

// Deps are what the command needs.
type Deps struct {
	// Runner runs the message. Nil reports NoRunnerError.
	Runner  Runner
	Reactor Reactor
	// IsOwner reports whether a user may run code. Nil uses bot.IsOwner.
	IsOwner func(userID int64) bool
	// Bot is passed to the runner.
	Bot *bot.Bot
	// Logger is the skypixel.commands.owner logger. Nil uses slog.Default.
	Logger *slog.Logger
}

// Command is the Execute command.
type Command struct {
	runner  Runner
	reactor Reactor
	isOwner func(int64) bool
	bot     *bot.Bot
	logger  *slog.Logger
}

// New returns the command.
func New(deps Deps) *Command {
	runner := deps.Runner
	if runner == nil {
		runner = RunnerFunc(func(context.Context, Call) error { return NoRunnerError{} })
	}
	isOwner := deps.IsOwner
	if isOwner == nil {
		isOwner = bot.IsOwner
	}
	logger := deps.Logger
	if logger == nil {
		logger = logging.Named(nil, LoggerName)
	}
	return &Command{runner: runner, reactor: deps.Reactor, isOwner: isOwner, bot: deps.Bot, logger: logger}
}

// Register adds the Execute command to b. A nil runner reports
// NoRunnerError on every run.
func Register(b *bot.Bot, runner Runner) (*Command, error) {
	command := New(Deps{
		Runner:  runner,
		Reactor: SessionReactor{Session: b.Session},
		Bot:     b,
		Logger:  logging.Named(b.Root(), LoggerName),
	})
	if err := b.AddCommand(command.Definition()); err != nil {
		return nil, err
	}
	return command, nil
}

// Runner returns the runner the command uses.
func (c *Command) Runner() Runner { return c.runner }

// Definition is the command for the bot. The command runs any code the
// owner sends, so it is registered in the dev server only, and no other
// server or user install lists it.
func (c *Command) Definition() *bot.Command {
	return &bot.Command{
		Definition: &discordgo.ApplicationCommand{Type: discordgo.MessageApplicationCommand, Name: CommandName},
		GuildIDs:   []int64{constants.DevServerID},
		Handler: func(ctx context.Context, inter *bot.Interaction) error {
			return c.Execute(ctx, inter)
		},
	}
}

// Execute checks the owner, runs the message's code, and reports the
// result with a reaction and a reply.
func (c *Command) Execute(ctx context.Context, inter Interaction) error {
	if !c.isOwner(inter.UserID()) {
		return inter.Send(ctx, bot.Message{Ephemeral: true, Embeds: []*discordgo.MessageEmbed{
			embeds.MakeError("Not Owner", "You must be the bot owner to use this command!"),
		}})
	}
	if err := inter.Defer(ctx, bot.DeferOptions{Ephemeral: true}); err != nil {
		return err
	}
	message := inter.TargetMessage()
	content := ""
	if message != nil {
		content = message.Content
	}
	err := c.run(ctx, Call{Source: Source(content), Message: message, Interaction: inter, Bot: c.bot})
	if err != nil {
		c.logger.Error("The owner command failed.", "error", err)
		return both(
			func() error { return c.react(ctx, message, FailureEmoji) },
			func() error {
				return inter.Send(ctx, bot.Message{Ephemeral: true, Content: "Error while running code:\n```py\n" + lastRunes(logging.Redact(trace(err), nil), errorLimit) + "```"})
			},
		)
	}
	// Answer the deferred response too, or Discord shows the command as
	// failed after the code ran fine.
	return both(
		func() error { return c.react(ctx, message, SuccessEmoji) },
		func() error {
			return inter.Send(ctx, bot.Message{Ephemeral: true, Content: "Code ran without errors."})
		},
	)
}

// run calls the runner and turns a panic into an error, as Python caught
// any exception from the owner's code.
func (c *Command) run(ctx context.Context, call Call) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = &bot.PanicError{Value: value, Stack: debug.Stack()}
		}
	}()
	return c.runner.Run(ctx, call)
}

// react adds a reaction. The reaction is a hint. A full reaction list or a
// missing permission must not turn a finished run into a reported failure.
func (c *Command) react(ctx context.Context, message *discordgo.Message, emoji string) error {
	if message == nil || c.reactor == nil {
		return nil
	}
	err := c.reactor.React(ctx, message.ChannelID, message.ID, emoji)
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) {
		c.logger.Warn("Cannot react to the owner command message.", "error", err)
		return nil
	}
	return err
}

// both runs two calls at once, like asyncio.gather, and returns their
// errors. A panic in either call comes back as a *safego.PanicError.
func both(first, second func() error) error {
	var wg sync.WaitGroup
	var firstErr error
	wg.Go(func() { firstErr = safego.Call(first) })
	secondErr := safego.Call(second)
	wg.Wait()
	return errors.Join(firstErr, secondErr)
}

// Source takes the code out of an Execute message: everything after the
// first line, without the code fence's backticks, the bidi isolation marks
// Discord adds, and smart quotes.
func Source(content string) string {
	clean := strings.NewReplacer("\u2069", "", "\u2068", "").Replace(content)
	_, after, _ := strings.Cut(clean, "\n")
	source := strings.Trim(after, "`")
	return strings.NewReplacer(
		"\u201c", `"`,
		"\u201d", `"`,
		"\u2019", "'",
		"\u2018", "'",
	).Replace(source)
}

// trace stands in for Python's traceback.format_exc(). Go errors carry no
// stack, so it is the error's type and text, like a traceback's last line.
// A recovered panic shows its stack first and its value last, in a
// traceback's order, so cutting the front keeps the value.
func trace(err error) string {
	var panicked *bot.PanicError
	if errors.As(err, &panicked) {
		return fmt.Sprintf("%s\npanic: %v\n", panicked.Stack, panicked.Value)
	}
	return fmt.Sprintf("%T: %s\n", err, err.Error())
}

// lastRunes returns the last n code points of text, like Python's text[-n:].
func lastRunes(text string, n int) string {
	count := utf8.RuneCountInString(text)
	if count <= n {
		return text
	}
	skip := count - n
	for i := range text {
		if skip == 0 {
			return text[i:]
		}
		skip--
	}
	return ""
}
