package bot

import (
	"context"
	"errors"
	"hash/maphash"
	"strconv"
	"sync"

	"github.com/bwmarrin/discordgo"
)

// ErrAlreadyResponded is returned when an interaction gets a second initial
// response. disnake raised InteractionResponded here.
var ErrAlreadyResponded = errors.New("this interaction has already been responded to before")

// Interaction wraps a discordgo interaction and remembers whether it has its
// initial response, like disnake's InteractionResponse.
type Interaction struct {
	*discordgo.Interaction
	bot *Bot

	mu           sync.Mutex
	responseType discordgo.InteractionResponseType
	// commandGuildID is data.guild_id of an application command, which is
	// set only for guild commands. discordgo does not decode it.
	commandGuildID string
}

func newInteraction(b *Bot, raw *discordgo.Interaction) *Interaction {
	return &Interaction{Interaction: raw, bot: b}
}

// Bot returns the bot that received the interaction.
func (i *Interaction) Bot() *Bot { return i.bot }

// User returns the user who made the interaction, in a server or a DM.
func (i *Interaction) User() *discordgo.User {
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User
	}
	return i.Interaction.User
}

// UserID returns the id of the user who made the interaction, or 0.
func (i *Interaction) UserID() int64 {
	user := i.User()
	if user == nil {
		return 0
	}
	return parseID(user.ID)
}

// GuildIDInt returns the id of the server the interaction came from, or 0.
func (i *Interaction) GuildIDInt() int64 { return parseID(i.GuildID) }

// CommandGuildID returns the server of a guild command, or 0 for a global
// command.
func (i *Interaction) CommandGuildID() int64 { return parseID(i.commandGuildID) }

// ResponseDone reports whether the interaction has its initial response.
func (i *Interaction) ResponseDone() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.responseType != 0
}

// ResponseType returns the type of the initial response, or 0.
func (i *Interaction) ResponseType() discordgo.InteractionResponseType {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.responseType
}

// discordgo keeps each rate-limit key for the session's lifetime. Spread
// interactions over a fixed set of keys without retaining their tokens.
// Give callbacks separate capacity so a slow upload cannot block an ACK.
const interactionBucketCount = 128

var interactionSeed = maphash.MakeSeed()

func (i *Interaction) bucket(route string) string {
	return route + strconv.FormatUint(maphash.String(interactionSeed, i.ID)%interactionBucketCount, 10)
}

// respond sends the initial response once. body is the full JSON body.
func (i *Interaction) respond(ctx context.Context, kind discordgo.InteractionResponseType, body any) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.responseType != 0 {
		return ErrAlreadyResponded
	}
	endpoint := discordgo.EndpointInteractionResponse(i.ID, i.Token)
	if _, err := i.bot.Session.RequestWithBucketID("POST", endpoint, body, i.bucket("callback-"), discordgo.WithContext(ctx)); err != nil {
		return err
	}
	i.responseType = kind
	return nil
}

// Respond sends a raw initial response.
func (i *Interaction) Respond(ctx context.Context, response *discordgo.InteractionResponse) error {
	return i.respond(ctx, response.Type, response)
}

// SendMessage sends the initial response as a new message, like disnake's
// response.send_message.
func (i *Interaction) SendMessage(ctx context.Context, data *discordgo.InteractionResponseData) error {
	return i.Respond(ctx, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseChannelMessageWithSource, Data: data})
}

// webhook uses the session's rate limiter for JSON and multipart requests.
// The discordgo webhook helpers key some requests by the full tokenized URL.
func (i *Interaction) webhook(ctx context.Context, method, endpoint string, data any, files []*discordgo.File) (*discordgo.Message, error) {
	session := i.bot.Session
	key := i.bucket("interaction-webhook-")
	var response []byte
	var err error
	if len(files) == 0 {
		response, err = session.RequestWithBucketID(method, endpoint, data, key, discordgo.WithContext(ctx))
	} else {
		contentType, body, encodeErr := discordgo.MultipartBodyWithJSON(data, files)
		if encodeErr != nil {
			return nil, encodeErr
		}
		response, err = session.RequestRaw(method, endpoint, contentType, body, key, 0, discordgo.WithContext(ctx))
	}
	if err != nil || method == "DELETE" {
		return nil, err
	}
	var message discordgo.Message
	if err := discordgo.Unmarshal(response, &message); err != nil {
		return nil, err
	}
	return &message, nil
}

// Followup sends a followup message. The first followup after a deferred
// response replaces the "thinking" message.
func (i *Interaction) Followup(ctx context.Context, params *discordgo.WebhookParams) (*discordgo.Message, error) {
	endpoint := discordgo.EndpointFollowupMessage(i.AppID, i.Token) + "?wait=true"
	return i.webhook(ctx, "POST", endpoint, params, params.Files)
}

// OriginalResponse fetches the initial response message.
func (i *Interaction) OriginalResponse(ctx context.Context) (*discordgo.Message, error) {
	return i.webhook(ctx, "GET", discordgo.EndpointInteractionResponseActions(i.AppID, i.Token), nil, nil)
}

// EditOriginal edits the initial response message.
func (i *Interaction) EditOriginal(ctx context.Context, edit *discordgo.WebhookEdit) (*discordgo.Message, error) {
	return i.webhook(ctx, "PATCH", discordgo.EndpointInteractionResponseActions(i.AppID, i.Token), edit, edit.Files)
}

// DeleteOriginal deletes the initial response message.
func (i *Interaction) DeleteOriginal(ctx context.Context) error {
	_, err := i.webhook(ctx, "DELETE", discordgo.EndpointInteractionResponseActions(i.AppID, i.Token), nil, nil)
	return err
}

// Message is the content of a reply or an edit.
type Message struct {
	// Content is the message text. Empty leaves it out, so an edit keeps the
	// old text.
	Content string
	// Embeds are the message embeds. Nil leaves them out, so an edit keeps
	// the old ones. An empty, non-nil slice removes them in an edit.
	Embeds []*discordgo.MessageEmbed
	// View sets the components and starts listening for them.
	View *View
	// RemoveView removes every component in an edit.
	RemoveView bool
	// Ephemeral makes a new message visible only to the user.
	Ephemeral bool
}

func (m Message) flags() discordgo.MessageFlags {
	if m.Ephemeral {
		return discordgo.MessageFlagsEphemeral
	}
	return 0
}

func (m Message) components() []discordgo.MessageComponent {
	if m.View != nil {
		return m.View.Components()
	}
	if m.RemoveView {
		return []discordgo.MessageComponent{}
	}
	return nil
}

func (m Message) edit() *discordgo.WebhookEdit {
	edit := &discordgo.WebhookEdit{}
	if m.Content != "" {
		content := m.Content
		edit.Content = &content
	}
	if m.Embeds != nil {
		embeds := m.Embeds
		edit.Embeds = &embeds
	}
	if components := m.components(); components != nil {
		edit.Components = &components
	}
	return edit
}

// Reply sends the initial response as a new message with an optional view,
// like disnake's response.send_message.
func (i *Interaction) Reply(ctx context.Context, msg Message) error {
	data := &discordgo.InteractionResponseData{
		Content:    msg.Content,
		Embeds:     msg.Embeds,
		Components: msg.components(),
		Flags:      msg.flags(),
	}
	if err := i.SendMessage(ctx, data); err != nil {
		return err
	}
	if msg.View != nil {
		// disnake stores a response view without a message id.
		i.bot.views.add(msg.View, "")
	}
	return nil
}

// FollowupMessage sends a followup message with an optional view.
func (i *Interaction) FollowupMessage(ctx context.Context, msg Message) (*discordgo.Message, error) {
	sent, err := i.Followup(ctx, &discordgo.WebhookParams{
		Content:    msg.Content,
		Embeds:     msg.Embeds,
		Components: msg.components(),
		Flags:      msg.flags(),
	})
	if err != nil {
		return nil, err
	}
	if msg.View != nil && !msg.View.IsFinished() {
		i.bot.views.add(msg.View, sent.ID)
	}
	return sent, nil
}

// Send replies if the interaction has no response yet, and sends a followup
// otherwise, like disnake's Interaction.send.
func (i *Interaction) Send(ctx context.Context, msg Message) error {
	if !i.ResponseDone() {
		return i.Reply(ctx, msg)
	}
	_, err := i.FollowupMessage(ctx, msg)
	return err
}

// DeferOptions are the options of Defer.
type DeferOptions struct {
	// Ephemeral makes the "thinking" message and the reply that replaces it
	// visible only to the user.
	Ephemeral bool
	// WithMessage defers a component interaction with a "thinking" message
	// instead of a silent update. Modal submits always show one.
	WithMessage bool
}

type deferBody struct {
	Type discordgo.InteractionResponseType `json:"type"`
	Data *deferData                        `json:"data,omitempty"`
}

type deferData struct {
	Flags discordgo.MessageFlags `json:"flags"`
}

// Defer acknowledges the interaction so the reply can come later. Commands
// and modal submits show "thinking"; components update silently unless
// WithMessage is set, as in disnake.
func (i *Interaction) Defer(ctx context.Context, opts DeferOptions) error {
	var kind discordgo.InteractionResponseType
	switch i.Type {
	case discordgo.InteractionApplicationCommand, discordgo.InteractionModalSubmit:
		kind = discordgo.InteractionResponseDeferredChannelMessageWithSource
	case discordgo.InteractionMessageComponent:
		kind = discordgo.InteractionResponseDeferredMessageUpdate
		if opts.WithMessage {
			kind = discordgo.InteractionResponseDeferredChannelMessageWithSource
		}
	default:
		return errors.New("this interaction must be of type 'application_command', 'modal_submit', or 'component' in order to defer")
	}
	body := deferBody{Type: kind}
	if kind == discordgo.InteractionResponseDeferredChannelMessageWithSource {
		body.Data = &deferData{}
		if opts.Ephemeral {
			body.Data.Flags = discordgo.MessageFlagsEphemeral
		}
	}
	return i.respond(ctx, kind, body)
}

type updateBody struct {
	Type discordgo.InteractionResponseType `json:"type"`
	Data *discordgo.WebhookEdit            `json:"data"`
}

// UpdateMessage edits the message a component belongs to as the initial
// response, like disnake's response.edit_message.
func (i *Interaction) UpdateMessage(ctx context.Context, msg Message) error {
	if err := i.respond(ctx, discordgo.InteractionResponseUpdateMessage, updateBody{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: msg.edit(),
	}); err != nil {
		return err
	}
	if msg.View != nil && !msg.View.IsFinished() {
		messageID := ""
		if i.Message != nil {
			messageID = i.Message.ID
		}
		i.bot.views.add(msg.View, messageID)
	}
	return nil
}

// EditOriginalMessage edits the initial response with an optional view, like
// disnake's edit_original_message.
func (i *Interaction) EditOriginalMessage(ctx context.Context, msg Message) (*discordgo.Message, error) {
	edited, err := i.EditOriginal(ctx, msg.edit())
	if err != nil {
		return nil, err
	}
	if msg.View != nil && !msg.View.IsFinished() {
		i.bot.views.add(msg.View, edited.ID)
	}
	return edited, nil
}

type autocompleteBody struct {
	Type discordgo.InteractionResponseType `json:"type"`
	Data autocompleteData                  `json:"data"`
}

type autocompleteData struct {
	Choices []*discordgo.ApplicationCommandOptionChoice `json:"choices"`
}

// Autocomplete answers an autocomplete interaction with choices.
func (i *Interaction) Autocomplete(ctx context.Context, choices []*discordgo.ApplicationCommandOptionChoice) error {
	if choices == nil {
		choices = []*discordgo.ApplicationCommandOptionChoice{}
	}
	return i.respond(ctx, discordgo.InteractionApplicationCommandAutocompleteResult, autocompleteBody{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: autocompleteData{Choices: choices},
	})
}

// StringChoices turns strings into autocomplete choices whose name and value
// are the string, as disnake does for a list of strings.
func StringChoices(values []string) []*discordgo.ApplicationCommandOptionChoice {
	choices := make([]*discordgo.ApplicationCommandOptionChoice, 0, len(values))
	for _, value := range values {
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{Name: value, Value: value})
	}
	return choices
}

// Chain returns the subcommand group and subcommand names of a slash
// command, outermost first.
func (i *Interaction) Chain() []string {
	if i.Type != discordgo.InteractionApplicationCommand && i.Type != discordgo.InteractionApplicationCommandAutocomplete {
		return nil
	}
	chain, _ := splitOptions(i.ApplicationCommandData().Options)
	return chain
}

// Options returns the options the user filled in, by name. For a subcommand
// they are the subcommand's options.
func (i *Interaction) Options() map[string]*discordgo.ApplicationCommandInteractionDataOption {
	if i.Type != discordgo.InteractionApplicationCommand && i.Type != discordgo.InteractionApplicationCommandAutocomplete {
		return nil
	}
	_, options := splitOptions(i.ApplicationCommandData().Options)
	out := make(map[string]*discordgo.ApplicationCommandInteractionDataOption, len(options))
	for _, option := range options {
		out[option.Name] = option
	}
	return out
}

// splitOptions follows subcommand groups and subcommands down to the leaf
// options, like disnake's _get_chain_and_kwargs.
func splitOptions(options []*discordgo.ApplicationCommandInteractionDataOption) ([]string, []*discordgo.ApplicationCommandInteractionDataOption) {
	var chain []string
	for len(options) == 1 {
		option := options[0]
		if option.Type != discordgo.ApplicationCommandOptionSubCommand && option.Type != discordgo.ApplicationCommandOptionSubCommandGroup {
			break
		}
		chain = append(chain, option.Name)
		options = option.Options
	}
	return chain, options
}

// TargetMessage returns the message a message command was used on.
func (i *Interaction) TargetMessage() *discordgo.Message {
	if i.Type != discordgo.InteractionApplicationCommand {
		return nil
	}
	data := i.ApplicationCommandData()
	if data.Resolved == nil {
		return nil
	}
	return data.Resolved.Messages[data.TargetID]
}

// CustomID returns the custom id of a component or modal interaction.
func (i *Interaction) CustomID() string {
	switch i.Type {
	case discordgo.InteractionMessageComponent:
		return i.MessageComponentData().CustomID
	case discordgo.InteractionModalSubmit:
		return i.ModalSubmitData().CustomID
	}
	return ""
}

// Values returns the values picked in a select menu.
func (i *Interaction) Values() []string {
	if i.Type != discordgo.InteractionMessageComponent {
		return nil
	}
	return i.MessageComponentData().Values
}

// TextValues returns the text inputs of a modal submit by custom id, like
// disnake's ModalInteraction.text_values.
func (i *Interaction) TextValues() map[string]string {
	values := map[string]string{}
	if i.Type != discordgo.InteractionModalSubmit {
		return values
	}
	var walk func(components []discordgo.MessageComponent)
	walk = func(components []discordgo.MessageComponent) {
		for _, component := range components {
			switch c := component.(type) {
			case *discordgo.ActionsRow:
				walk(c.Components)
			case *discordgo.TextInput:
				values[c.CustomID] = c.Value
			}
		}
	}
	walk(i.ModalSubmitData().Components)
	return values
}

func parseID(id string) int64 {
	value, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0
	}
	return value
}
