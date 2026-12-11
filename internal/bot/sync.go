package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"
)

// This file ports disnake's command sync with its default flags: sync global
// and guild commands, and delete commands the code no longer has.

// commandPayload is the body disnake's ApplicationCommand.to_dict builds.
// Field order matches it.
type commandPayload struct {
	Type                     discordgo.ApplicationCommandType       `json:"type"`
	Name                     string                                 `json:"name"`
	DefaultMemberPermissions *string                                `json:"default_member_permissions"`
	DefaultPermission        bool                                   `json:"default_permission"`
	NSFW                     bool                                   `json:"nsfw"`
	IntegrationTypes         []discordgo.ApplicationIntegrationType `json:"integration_types"`
	Contexts                 *[]discordgo.InteractionContextType    `json:"contexts"`
	DMPermission             *bool                                  `json:"dm_permission,omitempty"`
	NameLocalizations        map[discordgo.Locale]string            `json:"name_localizations,omitempty"`
	Description              *string                                `json:"description,omitempty"`
	Options                  *[]optionPayload                       `json:"options,omitempty"`
	DescriptionLocalizations map[discordgo.Locale]string            `json:"description_localizations,omitempty"`
}

// optionPayload is the body disnake's Option.to_dict builds.
type optionPayload struct {
	Name                     string                                 `json:"name"`
	Description              string                                 `json:"description"`
	Type                     discordgo.ApplicationCommandOptionType `json:"type"`
	Required                 bool                                   `json:"required,omitempty"`
	Autocomplete             bool                                   `json:"autocomplete,omitempty"`
	Choices                  []choicePayload                        `json:"choices,omitempty"`
	Options                  []optionPayload                        `json:"options,omitempty"`
	ChannelTypes             []discordgo.ChannelType                `json:"channel_types,omitempty"`
	MinValue                 *float64                               `json:"min_value,omitempty"`
	MaxValue                 *float64                               `json:"max_value,omitempty"`
	MinLength                *int                                   `json:"min_length,omitempty"`
	MaxLength                *int                                   `json:"max_length,omitempty"`
	NameLocalizations        map[discordgo.Locale]string            `json:"name_localizations,omitempty"`
	DescriptionLocalizations map[discordgo.Locale]string            `json:"description_localizations,omitempty"`
}

type choicePayload struct {
	Name              string                      `json:"name"`
	Value             any                         `json:"value"` // a string or a number, as Discord allows
	NameLocalizations map[discordgo.Locale]string `json:"name_localizations,omitempty"`
}

// localIntegrationTypes is disnake's _install_types_with_default for a
// command from the code: a server install when unset.
func localIntegrationTypes(definition *discordgo.ApplicationCommand) []discordgo.ApplicationIntegrationType {
	if definition.IntegrationTypes == nil {
		return []discordgo.ApplicationIntegrationType{discordgo.ApplicationIntegrationGuildInstall}
	}
	return *definition.IntegrationTypes
}

// dmPermission is disnake's dm_permission, which it still sends and compares
// when contexts is unset. A missing value means true.
func dmPermission(command *discordgo.ApplicationCommand) bool {
	//lint:ignore SA1019 the port must send what disnake sends.
	return command.DMPermission == nil || *command.DMPermission
}

// Payload returns the JSON disnake sent for this definition when it synced
// commands.
func Payload(definition *discordgo.ApplicationCommand) ([]byte, error) {
	return json.Marshal(commandPayloadOf(definition))
}

func commandPayloadOf(definition *discordgo.ApplicationCommand) commandPayload {
	payload := commandPayload{
		Type:              keyOf(definition).kind,
		Name:              definition.Name,
		DefaultPermission: true,
		NSFW:              definition.NSFW != nil && *definition.NSFW,
		IntegrationTypes:  localIntegrationTypes(definition),
		Contexts:          definition.Contexts,
		NameLocalizations: localizations(definition.NameLocalizations),
	}
	if definition.DefaultMemberPermissions != nil {
		permissions := strconv.FormatInt(*definition.DefaultMemberPermissions, 10)
		payload.DefaultMemberPermissions = &permissions
	}
	if definition.Contexts == nil {
		dm := dmPermission(definition)
		payload.DMPermission = &dm
	}
	if payload.Type == discordgo.ChatApplicationCommand {
		description := definition.Description
		payload.Description = &description
		options := optionPayloads(definition.Options)
		payload.Options = &options
		payload.DescriptionLocalizations = localizations(definition.DescriptionLocalizations)
	}
	return payload
}

func localizations(value *map[discordgo.Locale]string) map[discordgo.Locale]string {
	if value == nil {
		return nil
	}
	return *value
}

func optionPayloads(options []*discordgo.ApplicationCommandOption) []optionPayload {
	out := make([]optionPayload, 0, len(options))
	for _, option := range options {
		payload := optionPayload{
			Name:                     option.Name,
			Description:              option.Description,
			Type:                     option.Type,
			Required:                 option.Required,
			Autocomplete:             option.Autocomplete,
			ChannelTypes:             option.ChannelTypes,
			MinValue:                 option.MinValue,
			MinLength:                option.MinLength,
			NameLocalizations:        option.NameLocalizations,
			DescriptionLocalizations: option.DescriptionLocalizations,
		}
		if option.MaxValue != 0 {
			maxValue := option.MaxValue
			payload.MaxValue = &maxValue
		}
		if option.MaxLength != 0 {
			maxLength := option.MaxLength
			payload.MaxLength = &maxLength
		}
		for _, choice := range option.Choices {
			payload.Choices = append(payload.Choices, choicePayload{Name: choice.Name, Value: choice.Value, NameLocalizations: choice.NameLocalizations})
		}
		if len(option.Options) > 0 {
			payload.Options = optionPayloads(option.Options)
		}
		out = append(out, payload)
	}
	return out
}

// commandsEqual is disnake's ApplicationCommand.__eq__ between a command
// from the code and one from the API.
func commandsEqual(local, remote *discordgo.ApplicationCommand) bool {
	if keyOf(local) != keyOf(remote) ||
		!sameLocalizations(localizations(local.NameLocalizations), localizations(remote.NameLocalizations)) ||
		(local.NSFW != nil && *local.NSFW) != (remote.NSFW != nil && *remote.NSFW) ||
		!samePointer(local.DefaultMemberPermissions, remote.DefaultMemberPermissions) ||
		(remote.DefaultPermission != nil && !*remote.DefaultPermission) {
		return false
	}
	// Guild commands ignore the global-only fields.
	if remote.GuildID == "" {
		if remote.IntegrationTypes == nil || !sameSet(localIntegrationTypes(local), *remote.IntegrationTypes) {
			return false
		}
		if local.Contexts != nil || remote.Contexts != nil {
			if local.Contexts == nil || remote.Contexts == nil || !sameSet(*local.Contexts, *remote.Contexts) {
				return false
			}
		} else if dmPermission(local) != dmPermission(remote) {
			return false
		}
	}
	if keyOf(local).kind != discordgo.ChatApplicationCommand {
		return true
	}
	return local.Description == remote.Description &&
		sameOptions(local.Options, remote.Options) &&
		sameLocalizations(localizations(local.DescriptionLocalizations), localizations(remote.DescriptionLocalizations))
}

func samePointer[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameSet[T comparable](a, b []T) bool {
	for _, value := range a {
		if !slices.Contains(b, value) {
			return false
		}
	}
	for _, value := range b {
		if !slices.Contains(a, value) {
			return false
		}
	}
	return true
}

func sameLocalizations(a, b map[discordgo.Locale]string) bool {
	return maps.Equal(a, b)
}

func sameOptions(a, b []*discordgo.ApplicationCommandOption) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Name != y.Name || x.Description != y.Description || x.Type != y.Type ||
			x.Required != y.Required || x.Autocomplete != y.Autocomplete ||
			!samePointer(x.MinValue, y.MinValue) || x.MaxValue != y.MaxValue ||
			!samePointer(x.MinLength, y.MinLength) || x.MaxLength != y.MaxLength ||
			!sameSet(x.ChannelTypes, y.ChannelTypes) ||
			!sameLocalizations(x.NameLocalizations, y.NameLocalizations) ||
			!sameLocalizations(x.DescriptionLocalizations, y.DescriptionLocalizations) ||
			!sameChoices(x.Choices, y.Choices) || !sameOptions(x.Options, y.Options) {
			return false
		}
	}
	return true
}

func sameChoices(a, b []*discordgo.ApplicationCommandOptionChoice) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || !sameChoiceValue(a[i].Value, b[i].Value) ||
			!sameLocalizations(a[i].NameLocalizations, b[i].NameLocalizations) {
			return false
		}
	}
	return true
}

// sameChoiceValue compares choice values the way Python compares them: a
// number from the code equals the same number decoded from JSON.
func sameChoiceValue(a, b any) bool {
	x, xNumber := number(a)
	y, yNumber := number(b)
	if xNumber || yNumber {
		return xNumber && yNumber && x == y
	}
	return a == b
}

func number(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case float32:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	}
	return 0, false
}

// syncDiff is disnake's _app_commands_diff.
type syncDiff struct {
	noChanges, upsert, edit, remove []*discordgo.ApplicationCommand
}

func diffCommands(local []*discordgo.ApplicationCommand, remote []*discordgo.ApplicationCommand) syncDiff {
	var diff syncDiff
	remoteByKey := map[commandKey]*discordgo.ApplicationCommand{}
	for _, command := range remote {
		remoteByKey[keyOf(command)] = command
	}
	localKeys := map[commandKey]bool{}
	for _, command := range local {
		key := keyOf(command)
		localKeys[key] = true
		old, ok := remoteByKey[key]
		switch {
		case !ok:
			diff.upsert = append(diff.upsert, command)
		case !commandsEqual(command, old):
			diff.edit = append(diff.edit, command)
		default:
			diff.noChanges = append(diff.noChanges, command)
		}
	}
	for _, command := range remote {
		if !localKeys[keyOf(command)] {
			diff.remove = append(diff.remove, command)
		}
	}
	return diff
}

func (d syncDiff) updateRequired() bool {
	return len(d.upsert) > 0 || len(d.edit) > 0 || len(d.remove) > 0
}

// toSend is disnake's _get_to_send_from_diff.
func (d syncDiff) toSend() []*discordgo.ApplicationCommand {
	return slices.Concat(d.noChanges, d.upsert, d.edit)
}

// localCommands splits the registered commands into global ones and guild
// ones by server, like disnake's _ordered_unsynced_commands.
func (b *Bot) localCommands() ([]*discordgo.ApplicationCommand, map[int64][]*discordgo.ApplicationCommand, []int64) {
	var global []*discordgo.ApplicationCommand
	guilds := map[int64][]*discordgo.ApplicationCommand{}
	var guildOrder []int64
	for _, command := range b.Commands() {
		if len(command.GuildIDs) == 0 {
			global = append(global, command.Definition)
			continue
		}
		for _, guildID := range command.GuildIDs {
			if _, ok := guilds[guildID]; !ok {
				guildOrder = append(guildOrder, guildID)
			}
			guilds[guildID] = append(guilds[guildID], command.Definition)
		}
	}
	return global, guilds, guildOrder
}

// SyncCommands caches the commands Discord has, then overwrites the global
// commands and each listed server's commands when they differ from the
// code. Failures are logged, as disnake warned about them.
func (b *Bot) SyncCommands(ctx context.Context) {
	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	b.syncing.Store(true)
	defer b.syncing.Store(false)
	appID := b.applicationID()
	if appID == "" {
		b.discordLogger.Warn("Cannot sync application commands before the bot knows its application ID.")
		return
	}
	global, guilds, guildOrder := b.localCommands()

	// Cache what Discord has. disnake ignored HTTP errors here.
	remoteGlobal, err := b.Session.ApplicationCommands(appID, "", discordgo.WithContext(ctx))
	if err == nil {
		b.setGlobalCommands(remoteGlobal)
	}
	remoteGuilds := map[int64][]*discordgo.ApplicationCommand{}
	for _, guildID := range guildOrder {
		commands, err := b.Session.ApplicationCommands(appID, strconv.FormatInt(guildID, 10), discordgo.WithContext(ctx))
		if err == nil && len(commands) > 0 {
			remoteGuilds[guildID] = commands
			b.setGuildCommands(guildID, commands)
		}
	}

	diff := diffCommands(global, b.globalCommands())
	b.discordLogger.Debug(fmt.Sprintf("Application command synchronization:\nGLOBAL COMMANDS\n===============\n| Update is required: %s\n%s", pythonBool(diff.updateRequired()), diff.format()))
	if diff.updateRequired() {
		if err := b.overwriteGlobalCommands(ctx, diff.toSend()); err != nil {
			b.syncWarning(fmt.Sprintf("Failed to overwrite global commands due to %s", err))
		}
	}
	for _, guildID := range guildOrder {
		diff := diffCommands(guilds[guildID], remoteGuilds[guildID])
		b.discordLogger.Debug(fmt.Sprintf("Application command synchronization:\nCOMMANDS IN %d\n===============================\n| Update is required: %s\n%s", guildID, pythonBool(diff.updateRequired()), diff.format()))
		if diff.updateRequired() {
			if err := b.overwriteGuildCommands(ctx, guildID, diff.toSend()); err != nil {
				b.syncWarning(fmt.Sprintf("Failed to overwrite commands in <Guild id=%d> due to %s", guildID, err))
			}
		}
	}
	b.discordLogger.Debug("Command synchronization task has finished")
}

// syncWarning prints a disnake SyncWarning to the warnings writer, which is
// stderr. Python's warnings module printed it there and not to a log, as
// "<file>:<line>: SyncWarning: <message>" and then the source line. The Go
// text leaves out the Python file, line, and source line, which name a
// disnake file this binary does not have.
func (b *Bot) syncWarning(message string) {
	_, _ = fmt.Fprintf(b.warnings, "SyncWarning: %s\n", message)
}

func pythonBool(value bool) string {
	if value {
		return "True"
	}
	return "False"
}

func (d syncDiff) format() string {
	sections := []struct {
		label    string
		commands []*discordgo.ApplicationCommand
	}{
		{"To upsert:", d.upsert},
		{"To edit:", d.edit},
		{"To delete:", d.remove},
		{"No changes:", d.noChanges},
	}
	var lines []string
	for _, section := range sections {
		lines = append(lines, "| "+section.label)
		if len(section.commands) == 0 {
			lines = append(lines, "|     -")
			continue
		}
		for _, command := range section.commands {
			lines = append(lines, fmt.Sprintf("|     <%s name='%s'>", commandKind(command), command.Name))
		}
	}
	return strings.Join(lines, "\n")
}

func commandKind(command *discordgo.ApplicationCommand) string {
	switch keyOf(command).kind {
	case discordgo.UserApplicationCommand:
		return "UserCommand"
	case discordgo.MessageApplicationCommand:
		return "MessageCommand"
	}
	return "SlashCommand"
}

func (b *Bot) overwrite(ctx context.Context, endpoint string, commands []*discordgo.ApplicationCommand) ([]*discordgo.ApplicationCommand, error) {
	payload := make([]commandPayload, 0, len(commands))
	for _, command := range commands {
		payload = append(payload, commandPayloadOf(command))
	}
	body, err := b.Session.RequestWithBucketID("PUT", endpoint, payload, endpoint, discordgo.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	var result []*discordgo.ApplicationCommand
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode the synced commands: %w", err)
	}
	return result, nil
}

func (b *Bot) overwriteGlobalCommands(ctx context.Context, commands []*discordgo.ApplicationCommand) error {
	result, err := b.overwrite(ctx, discordgo.EndpointApplicationGlobalCommands(b.applicationID()), commands)
	if err != nil {
		return err
	}
	b.setGlobalCommands(result)
	return nil
}

func (b *Bot) overwriteGuildCommands(ctx context.Context, guildID int64, commands []*discordgo.ApplicationCommand) error {
	endpoint := discordgo.EndpointApplicationGuildCommands(b.applicationID(), strconv.FormatInt(guildID, 10))
	result, err := b.overwrite(ctx, endpoint, commands)
	if err != nil {
		return err
	}
	b.setGuildCommands(guildID, result)
	return nil
}

func (b *Bot) setGlobalCommands(commands []*discordgo.ApplicationCommand) {
	b.commandCacheMu.Lock()
	defer b.commandCacheMu.Unlock()
	b.remoteGlobal = commands
}

func (b *Bot) globalCommands() []*discordgo.ApplicationCommand {
	b.commandCacheMu.Lock()
	defer b.commandCacheMu.Unlock()
	return b.remoteGlobal
}

func (b *Bot) setGuildCommands(guildID int64, commands []*discordgo.ApplicationCommand) {
	ids := map[string]bool{}
	for _, command := range commands {
		ids[command.ID] = true
	}
	b.commandCacheMu.Lock()
	defer b.commandCacheMu.Unlock()
	b.remoteGuildIDs[guildID] = ids
}

func (b *Bot) knownGuildCommand(guildID int64, commandID string) bool {
	b.commandCacheMu.Lock()
	defer b.commandCacheMu.Unlock()
	return b.remoteGuildIDs[guildID][commandID]
}
