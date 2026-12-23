// Package deliverytest has a fake Discord client for tests of code that sends
// messages through internal/delivery.
package deliverytest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"

	"github.com/bwmarrin/discordgo"
)

// Sent is one message the fake posted.
type Sent struct {
	ChannelID int64
	Message   *discordgo.MessageSend
}

// Edited is one channel edit request the fake received.
type Edited struct {
	ChannelID int64
	Edit      *discordgo.ChannelEdit
}

// Discord is a fake delivery.Discord. Channels lists the cached channels.
// Fetch, Edit, and Send override the default behavior when set: a fetch
// returns 404 Unknown Channel, an edit updates a cached channel's thread
// metadata, and a send returns a message with a new id.
type Discord struct {
	mu       sync.Mutex
	channels map[int64]*discordgo.Channel
	fetch    func(id int64) (*discordgo.Channel, error)
	edit     func(id int64, edit *discordgo.ChannelEdit) (*discordgo.Channel, error)
	send     func(channelID int64, message *discordgo.MessageSend) (*discordgo.Message, error)
	editMsg  func(edit *discordgo.MessageEdit) error
	edits    []*discordgo.MessageEdit
	sent     []Sent
	attempts []Sent
	fetched  []int64
	edited   []Edited
	lookups  []int64
	nextID   int64
}

// NewDiscord returns a fake with the given channels cached.
func NewDiscord(channels ...*discordgo.Channel) *Discord {
	d := &Discord{channels: map[int64]*discordgo.Channel{}}
	for _, channel := range channels {
		d.Cache(channel)
	}
	return d
}

// TextChannel returns a text channel in a server. An empty guildID means the
// server is unknown.
func TextChannel(id int64, guildID string) *discordgo.Channel {
	return &discordgo.Channel{ID: strconv.FormatInt(id, 10), GuildID: guildID, Type: discordgo.ChannelTypeGuildText}
}

// Thread returns a public thread of parentID.
func Thread(id int64, parentID int64, guildID string) *discordgo.Channel {
	return &discordgo.Channel{
		ID:       strconv.FormatInt(id, 10),
		ParentID: strconv.FormatInt(parentID, 10),
		GuildID:  guildID,
		Type:     discordgo.ChannelTypeGuildPublicThread,
	}
}

// RESTError returns a Discord HTTP error. A code of zero leaves out the JSON
// error body.
func RESTError(status int, code int, message string) *discordgo.RESTError {
	body := []byte(message)
	var apiMessage *discordgo.APIErrorMessage
	if code != 0 {
		apiMessage = &discordgo.APIErrorMessage{Code: code, Message: message}
		body, _ = json.Marshal(apiMessage)
	}
	return &discordgo.RESTError{
		Response:     &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status))},
		ResponseBody: body,
		Message:      apiMessage,
	}
}

// Forbidden returns the 403 Missing Permissions error.
func Forbidden() *discordgo.RESTError {
	return RESTError(http.StatusForbidden, 50013, "Missing Permissions")
}

// Unavailable returns a 503 error.
func Unavailable() *discordgo.RESTError {
	return RESTError(http.StatusServiceUnavailable, 0, "failure")
}

// Cache adds or replaces a cached channel.
func (d *Discord) Cache(channel *discordgo.Channel) {
	id, err := strconv.ParseInt(channel.ID, 10, 64)
	if err != nil {
		panic(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.channels[id] = channel
}

// Uncache removes a cached channel.
func (d *Discord) Uncache(id int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.channels, id)
}

// OnFetch sets the fetch behavior.
func (d *Discord) OnFetch(fetch func(id int64) (*discordgo.Channel, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fetch = fetch
}

// OnEdit sets the edit behavior.
func (d *Discord) OnEdit(edit func(id int64, edit *discordgo.ChannelEdit) (*discordgo.Channel, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.edit = edit
}

// OnSend sets the send behavior.
func (d *Discord) OnSend(send func(channelID int64, message *discordgo.MessageSend) (*discordgo.Message, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.send = send
}

// FailSends makes the next sends return the given errors in turn. A nil error
// lets that send through. Later sends succeed.
func (d *Discord) FailSends(errs ...error) {
	remaining := errs
	var mu sync.Mutex
	d.OnSend(func(int64, *discordgo.MessageSend) (*discordgo.Message, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(remaining) == 0 {
			return &discordgo.Message{}, nil
		}
		err := remaining[0]
		remaining = remaining[1:]
		if err != nil {
			return nil, err
		}
		return &discordgo.Message{}, nil
	})
}

// Channel returns a cached channel and records the lookup.
func (d *Discord) Channel(id int64) *discordgo.Channel {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lookups = append(d.lookups, id)
	return d.channels[id]
}

// FetchChannel records the fetch and runs the fetch behavior.
func (d *Discord) FetchChannel(_ context.Context, id int64) (*discordgo.Channel, error) {
	d.mu.Lock()
	d.fetched = append(d.fetched, id)
	fetch := d.fetch
	d.mu.Unlock()
	if fetch != nil {
		return fetch(id)
	}
	return nil, RESTError(http.StatusNotFound, 10003, "Unknown Channel")
}

// EditChannel records the edit and runs the edit behavior.
func (d *Discord) EditChannel(_ context.Context, id int64, edit *discordgo.ChannelEdit) (*discordgo.Channel, error) {
	var copied *discordgo.ChannelEdit
	if edit != nil {
		value := *edit
		if edit.Archived != nil {
			v := *edit.Archived
			value.Archived = &v
		}
		if edit.Locked != nil {
			v := *edit.Locked
			value.Locked = &v
		}
		copied = &value
	}
	d.mu.Lock()
	d.edited = append(d.edited, Edited{ChannelID: id, Edit: copied})
	onEdit := d.edit
	d.mu.Unlock()
	if onEdit != nil {
		return onEdit(id, copied)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	channel := d.channels[id]
	if channel == nil {
		return &discordgo.Channel{ID: strconv.FormatInt(id, 10)}, nil
	}
	updated := *channel
	if channel.ThreadMetadata != nil || (copied != nil && (copied.Archived != nil || copied.Locked != nil)) {
		var meta discordgo.ThreadMetadata
		if channel.ThreadMetadata != nil {
			meta = *channel.ThreadMetadata
		}
		if copied != nil && copied.Archived != nil {
			meta.Archived = *copied.Archived
		}
		if copied != nil && copied.Locked != nil {
			meta.Locked = *copied.Locked
		}
		updated.ThreadMetadata = &meta
	}
	d.channels[id] = &updated
	return &updated, nil
}

// SendMessage runs the send behavior and records the message when it
// succeeds.
func (d *Discord) SendMessage(_ context.Context, channelID int64, message *discordgo.MessageSend) (*discordgo.Message, error) {
	d.mu.Lock()
	send := d.send
	d.mu.Unlock()
	var result *discordgo.Message
	var err error
	if send != nil {
		result, err = send(channelID, message)
	} else {
		result = &discordgo.Message{}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.attempts = append(d.attempts, Sent{ChannelID: channelID, Message: message})
	if err != nil {
		return nil, err
	}
	d.nextID++
	if result.ID == "" {
		result.ID = strconv.FormatInt(d.nextID, 10)
	}
	result.ChannelID = strconv.FormatInt(channelID, 10)
	d.sent = append(d.sent, Sent{ChannelID: channelID, Message: message})
	return result, nil
}

// OnEditMessage sets the message edit behavior. By default an edit succeeds.
func (d *Discord) OnEditMessage(edit func(edit *discordgo.MessageEdit) error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.editMsg = edit
}

// EditMessage runs the message edit behavior and records the edit when it
// succeeds.
func (d *Discord) EditMessage(_ context.Context, edit *discordgo.MessageEdit) (*discordgo.Message, error) {
	d.mu.Lock()
	onEdit := d.editMsg
	d.mu.Unlock()
	if onEdit != nil {
		if err := onEdit(edit); err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.edits = append(d.edits, edit)
	return &discordgo.Message{ID: edit.ID, ChannelID: edit.Channel}, nil
}

// EditedMessages returns the message edits that succeeded.
func (d *Discord) EditedMessages() []*discordgo.MessageEdit {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]*discordgo.MessageEdit(nil), d.edits...)
}

// Sent returns the messages that were sent.
func (d *Discord) Sent() []Sent {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Sent(nil), d.sent...)
}

// Attempts returns every send, including the failed ones.
func (d *Discord) Attempts() []Sent {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Sent(nil), d.attempts...)
}

// Fetched returns the ids that were fetched over REST.
func (d *Discord) Fetched() []int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int64(nil), d.fetched...)
}

// Edited returns the channel edits sent over REST.
func (d *Discord) Edited() []Edited {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Edited(nil), d.edited...)
}

// Lookups returns the ids that were looked up in the cache.
func (d *Discord) Lookups() []int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int64(nil), d.lookups...)
}
