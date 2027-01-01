package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"
)

// HandlerFunc runs an application command.
type HandlerFunc func(ctx context.Context, inter *Interaction) error

// AutocompleteFunc returns the choices for the focused option. value is what
// the user has typed so far.
type AutocompleteFunc func(ctx context.Context, inter *Interaction, value string) ([]*discordgo.ApplicationCommandOptionChoice, error)

// CommandHook runs when a command is used, before its checks, like disnake's
// on_slash_command event.
type CommandHook func(ctx context.Context, inter *Interaction) error

// CommandErrorHook gets a command's error. err is a *CheckFailure when a
// check blocked the command, and the handler's error otherwise.
type CommandErrorHook func(ctx context.Context, inter *Interaction, err error) error

// Command is an application command and its handlers.
type Command struct {
	// Definition is sent to Discord when commands sync. Fill it as disnake's
	// to_dict did: unset IntegrationTypes means a server install only.
	Definition *discordgo.ApplicationCommand
	// GuildIDs makes the command a guild command in each listed server.
	// Empty makes it global.
	GuildIDs []int64
	// Handler runs first. For a slash command with subcommands it is the
	// parent callback, which runs before the subcommand handler.
	Handler HandlerFunc
	// Subcommands maps "sub" or "group sub" to its handler.
	Subcommands map[string]HandlerFunc
	// Autocomplete maps "option", "sub option", or "group sub option" to the
	// option's autocompleter.
	Autocomplete map[string]AutocompleteFunc
}

type commandKey struct {
	name string
	kind discordgo.ApplicationCommandType
}

func keyOf(definition *discordgo.ApplicationCommand) commandKey {
	kind := definition.Type
	if kind == 0 {
		kind = discordgo.ChatApplicationCommand
	}
	return commandKey{definition.Name, kind}
}

// AddCommand registers a command. A second command with the same name and
// type is an error.
func (b *Bot) AddCommand(command *Command) error {
	if command == nil || command.Definition == nil || command.Definition.Name == "" {
		return errors.New("a command needs a definition with a name")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	key := keyOf(command.Definition)
	if _, ok := b.commands[key]; ok {
		return fmt.Errorf("the command %s is already registered", command.Definition.Name)
	}
	b.commands[key] = command
	b.commandOrder = append(b.commandOrder, key)
	return nil
}

// Commands returns the registered commands in registration order.
func (b *Bot) Commands() []*Command {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*Command, 0, len(b.commandOrder))
	for _, key := range b.commandOrder {
		out = append(out, b.commands[key])
	}
	return out
}

func (b *Bot) command(name string, kind discordgo.ApplicationCommandType) *Command {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.commands[commandKey{name, kind}]
}

func (b *Bot) hasGuildCommands(guildID int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, cmd := range b.commands {
		if slices.Contains(cmd.GuildIDs, guildID) {
			return true
		}
	}
	return false
}

// AddCheck adds a check that runs before every application command, like
// disnake's application_command_check.
func (b *Bot) AddCheck(check CheckFunc) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checks = append(b.checks, check)
}

// OnCommand adds a hook that runs when a command of the given type is used.
func (b *Bot) OnCommand(kind discordgo.ApplicationCommandType, hook CommandHook) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.commandHooks[kind] = append(b.commandHooks[kind], hook)
}

// OnCommandError adds a hook for errors of commands of the given type. With
// no hook for a type, errors are logged like disnake's default handler.
func (b *Bot) OnCommandError(kind discordgo.ApplicationCommandType, hook CommandErrorHook) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.errorHooks[kind] = append(b.errorHooks[kind], hook)
}

func commandEventName(kind discordgo.ApplicationCommandType) string {
	switch kind {
	case discordgo.UserApplicationCommand:
		return "user_command"
	case discordgo.MessageApplicationCommand:
		return "message_command"
	}
	return "slash_command"
}

const unknownCommandInfo = " More information about this: https://docs.disnake.dev/page/ext/commands/additional_info.html#unknown-commands."

// processCommand is the port of disnake's process_application_commands.
func (b *Bot) processCommand(ctx context.Context, inter *Interaction) error {
	data := inter.ApplicationCommandData()
	// A failed sync can leave the remote ID cache empty or stale. Only
	// clear a guild when the local registry also has no commands for it.
	if inter.commandGuildID != "" && !b.syncing.Load() &&
		!b.knownGuildCommand(inter.GuildIDInt(), data.ID) && !b.hasGuildCommands(inter.GuildIDInt()) {
		message := "This command has just been synced."
		if err := b.overwriteGuildCommands(ctx, inter.GuildIDInt(), nil); err != nil {
			if !isHTTPError(err) {
				return err
			}
			message = "This command could not be processed. Additionally, an error occurred when trying to sync commands."
		}
		err := inter.SendMessage(ctx, &discordgo.InteractionResponseData{
			Content: message + unknownCommandInfo,
			Flags:   discordgo.MessageFlagsEphemeral,
		})
		if err != nil && !isHTTPError(err) {
			return err
		}
		return nil
	}

	kind := data.CommandType
	command := b.command(data.Name, kind)
	if command == nil {
		// disnake ignores unknown commands and types.
		return nil
	}
	b.mu.Lock()
	hooks := slices.Clone(b.commandHooks[kind])
	checks := slices.Clone(b.checks)
	b.mu.Unlock()
	event := "on_" + commandEventName(kind)
	for _, hook := range hooks {
		b.goEvent(event, func(ctx context.Context) error { return hook(ctx, inter) })
	}

	for _, check := range checks {
		if err := callCheck(ctx, check, inter); err != nil {
			var failure *CheckFailure
			if !errors.As(err, &failure) {
				return err
			}
			b.commandError(ctx, inter, kind, err)
			return nil
		}
	}
	if err := invoke(ctx, command, inter); err != nil {
		b.commandError(ctx, inter, kind, err)
	}
	return nil
}

func callCheck(ctx context.Context, check CheckFunc, inter *Interaction) (err error) {
	defer recoverError(&err)
	return check(ctx, inter)
}

// InvokeError wraps an error from a command handler, like disnake's
// CommandInvokeError.
type InvokeError struct {
	Err error
}

func (e *InvokeError) Error() string {
	return "Command raised an exception: " + e.Err.Error()
}

func (e *InvokeError) Unwrap() error { return e.Err }

func invoke(ctx context.Context, command *Command, inter *Interaction) (err error) {
	defer func() {
		var failure *CheckFailure
		if err != nil && !errors.As(err, &failure) {
			err = &InvokeError{Err: err}
		}
	}()
	defer recoverError(&err)
	if command.Handler != nil {
		if err := command.Handler(ctx, inter); err != nil {
			return err
		}
	}
	if len(command.Subcommands) == 0 {
		return nil
	}
	chain := inter.Chain()
	if len(chain) == 0 {
		return nil
	}
	if len(chain) > 2 {
		return errors.New("command chain is too long")
	}
	handler := command.Subcommands[strings.Join(chain, " ")]
	if handler == nil {
		return nil
	}
	return handler(ctx, inter)
}

func (b *Bot) commandError(ctx context.Context, inter *Interaction, kind discordgo.ApplicationCommandType, err error) {
	b.mu.Lock()
	hooks := slices.Clone(b.errorHooks[kind])
	b.mu.Unlock()
	if len(hooks) == 0 {
		// disnake printed this to stderr.
		name := inter.ApplicationCommandData().Name
		b.discordLogger.Error(fmt.Sprintf("Ignoring exception in %s '%s':", strings.ReplaceAll(commandEventName(kind), "_", " "), name), "error", err)
		return
	}
	event := "on_" + commandEventName(kind) + "_error"
	for _, hook := range hooks {
		b.goEvent(event, func(ctx context.Context) error { return hook(ctx, inter, err) })
	}
}

// processAutocomplete is the port of disnake's
// process_app_command_autocompletion. Errors become a failed
// on_application_command_autocomplete event.
func (b *Bot) processAutocomplete(ctx context.Context, inter *Interaction) error {
	data := inter.ApplicationCommandData()
	command := b.command(data.Name, discordgo.ChatApplicationCommand)
	if command == nil {
		return nil
	}
	if len(command.GuildIDs) > 0 && !slices.Contains(command.GuildIDs, inter.GuildIDInt()) {
		return nil
	}
	chain, options := splitOptions(data.Options)
	for _, option := range options {
		if !option.Focused {
			continue
		}
		path := strings.Join(append(slices.Clone(chain), option.Name), " ")
		autocomplete := command.Autocomplete[path]
		if autocomplete == nil {
			return nil
		}
		value := ""
		switch typed := option.Value.(type) {
		case string:
			value = typed
		case float64:
			value = strconv.FormatFloat(typed, 'f', -1, 64)
		case nil:
		default:
			value = fmt.Sprint(typed)
		}
		choices, err := autocomplete(ctx, inter, value)
		if err != nil {
			return err
		}
		return inter.Autocomplete(ctx, choices)
	}
	return nil
}
