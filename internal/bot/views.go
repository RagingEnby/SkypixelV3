package bot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/logging"
)

// Default timeouts from disnake.
const (
	DefaultViewTimeout  time.Duration = 180 * time.Second
	DefaultModalTimeout time.Duration = 600 * time.Second
)

// ViewsLoggerName is the Python logger name of commands/views.py.
const ViewsLoggerName string = "skypixel.commands.views"

const (
	maxRows     = 5
	maxRowWidth = 5
	maxItems    = 25
)

// randomID returns 32 random hex characters, like disnake's os.urandom(16).hex().
func randomID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf[:])
}

// Row returns a pointer to a row number for an item's Row field.
func Row(n int) *int { return &n }

// Item is a component in a view: a *Button or a *Select.
type Item interface {
	component() discordgo.MessageComponent
	componentType() discordgo.ComponentType
	id() string
	dispatchable() bool
	row() *int
	width() int
	call(ctx context.Context, inter *Interaction) error
	refresh(inter *Interaction)
	setRenderedRow(row int)
	renderedRow() int
}

// Button is a button in a view. A button without a URL gets a random custom
// id when it has none.
type Button struct {
	Style    discordgo.ButtonStyle
	Label    string
	Emoji    *discordgo.ComponentEmoji
	URL      string
	CustomID string
	Disabled bool
	Hidden   bool // Keep the callback registered while omitting the button from the message.
	// Row places the button in a row from 0 to 4. Nil takes the first row
	// with space.
	Row *int
	// Callback runs when the button is pressed. Nil does nothing.
	Callback func(ctx context.Context, inter *Interaction) error

	rendered int
}

func (b *Button) component() discordgo.MessageComponent {
	style := b.Style
	if style == 0 {
		style = discordgo.SecondaryButton
	}
	if b.URL != "" {
		style = discordgo.LinkButton
	}
	return buttonComponent{discordgo.Button{
		Label:    b.Label,
		Style:    style,
		Disabled: b.Disabled,
		Emoji:    b.Emoji,
		URL:      b.URL,
		CustomID: b.CustomID,
	}}
}

// buttonComponent leaves out an empty label. discordgo always sends "label",
// and Discord rejects "label": "" on emoji-only buttons, which disnake never
// sent.
type buttonComponent struct{ discordgo.Button }

// MarshalJSON writes the button the way disnake did.
func (b buttonComponent) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type     discordgo.ComponentType   `json:"type"`
		Label    string                    `json:"label,omitempty"`
		Style    discordgo.ButtonStyle     `json:"style"`
		Disabled bool                      `json:"disabled"`
		Emoji    *discordgo.ComponentEmoji `json:"emoji,omitempty"`
		URL      string                    `json:"url,omitempty"`
		CustomID string                    `json:"custom_id,omitempty"`
	}{
		Type: discordgo.ButtonComponent, Label: b.Label, Style: b.Style, Disabled: b.Disabled,
		Emoji: b.Emoji, URL: b.URL, CustomID: b.CustomID,
	})
}

func (b *Button) componentType() discordgo.ComponentType { return discordgo.ButtonComponent }
func (b *Button) id() string                             { return b.CustomID }
func (b *Button) dispatchable() bool                     { return b.CustomID != "" }
func (b *Button) row() *int                              { return b.Row }
func (b *Button) width() int                             { return 1 }
func (b *Button) setRenderedRow(row int)                 { b.rendered = row }
func (b *Button) renderedRow() int                       { return b.rendered }
func (b *Button) refresh(*Interaction)                   {}
func (b *Button) call(ctx context.Context, inter *Interaction) error {
	if b.Callback == nil {
		return nil
	}
	return b.Callback(ctx, inter)
}

// Select is a string select menu in a view.
type Select struct {
	CustomID    string
	Placeholder string
	// MinValues is the fewest values to pick. Nil means Discord's default.
	MinValues *int
	MaxValues int
	Options   []discordgo.SelectMenuOption
	Disabled  bool
	Row       *int
	// Callback runs when the user picks values. Values returns them.
	Callback func(ctx context.Context, inter *Interaction) error

	mu       sync.Mutex
	values   []string
	rendered int
}

// Values returns the values from the last interaction with the menu.
func (s *Select) Values() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.values)
}

func (s *Select) component() discordgo.MessageComponent {
	return discordgo.SelectMenu{
		MenuType:    discordgo.StringSelectMenu,
		CustomID:    s.CustomID,
		Placeholder: s.Placeholder,
		MinValues:   s.MinValues,
		MaxValues:   s.MaxValues,
		Options:     s.Options,
		Disabled:    s.Disabled,
	}
}

func (s *Select) componentType() discordgo.ComponentType { return discordgo.SelectMenuComponent }
func (s *Select) id() string                             { return s.CustomID }
func (s *Select) dispatchable() bool                     { return true }
func (s *Select) row() *int                              { return s.Row }
func (s *Select) width() int                             { return 5 }
func (s *Select) setRenderedRow(row int)                 { s.rendered = row }
func (s *Select) renderedRow() int                       { return s.rendered }
func (s *Select) refresh(inter *Interaction) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values = inter.Values()
}
func (s *Select) call(ctx context.Context, inter *Interaction) error {
	if s.Callback == nil {
		return nil
	}
	return s.Callback(ctx, inter)
}

// View is a set of components on a message, like disnake.ui.View. Each
// press runs the item's callback in its own goroutine. After Timeout with no
// interaction the view stops and OnTimeout runs.
type View struct {
	// Timeout is how long the view waits for an interaction. Zero means it
	// never times out. NewView sets DefaultViewTimeout.
	Timeout time.Duration
	// Check runs before each callback. False drops the interaction.
	Check func(ctx context.Context, inter *Interaction) (bool, error)
	// OnError handles an error from Check or a callback. Nil logs it.
	OnError func(ctx context.Context, err error, item Item, inter *Interaction)
	// OnTimeout runs once when the view times out.
	OnTimeout func(ctx context.Context)

	id string

	// callMu keeps the timeout handler apart from item callbacks, so
	// OnTimeout can change the items while no callback reads or changes
	// them. Callbacks share it: disnake ran each press as its own task, so
	// a second press is acknowledged while a slow one still runs. A
	// callback that changes shared view state takes its own lock after it
	// responds, as the Python page lock did.
	callMu sync.RWMutex

	mu      sync.Mutex
	items   []Item
	weights [maxRows]int
	stopped bool
	expiry  time.Time
	timer   *time.Timer
	bot     *Bot
}

// NewView returns a view with the default timeout. Items with a Row come
// first, as disnake sorts decorated items by row.
func NewView(items ...Item) (*View, error) {
	view := &View{Timeout: DefaultViewTimeout, id: randomID()}
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(a, b Item) int {
		return rowKey(a) - rowKey(b)
	})
	for _, item := range sorted {
		if err := view.Add(item); err != nil {
			return nil, err
		}
	}
	return view, nil
}

func rowKey(item Item) int {
	if row := item.row(); row != nil {
		return *row
	}
	return maxRows
}

// Add adds an item, giving a button without a URL or custom id a random
// custom id. It fails when the item does not fit.
func (v *View) Add(item Item) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.items) >= maxItems {
		return errors.New("maximum number of children exceeded")
	}
	switch it := item.(type) {
	case *Button:
		if it.URL == "" && it.CustomID == "" {
			it.CustomID = randomID()
		}
	case *Select:
		if it.CustomID == "" {
			it.CustomID = randomID()
		}
	}
	if row := item.row(); row != nil {
		if *row < 0 || *row >= maxRows {
			return fmt.Errorf("row must be between 0 and 4, got %d", *row)
		}
		total := v.weights[*row] + item.width()
		if total > maxRowWidth {
			return fmt.Errorf("item would not fit at row %d (%d > 5 width)", *row, total)
		}
		v.weights[*row] = total
		item.setRenderedRow(*row)
	} else {
		placed := false
		for index, weight := range v.weights {
			if weight+item.width() <= maxRowWidth {
				v.weights[index] += item.width()
				item.setRenderedRow(index)
				placed = true
				break
			}
		}
		if !placed {
			return errors.New("could not find open space for item")
		}
	}
	v.items = append(v.items, item)
	return nil
}

// Items returns the view's items.
func (v *View) Items() []Item {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.items)
}

// Components renders the items as action rows.
func (v *View) Components() []discordgo.MessageComponent {
	v.mu.Lock()
	items := slices.Clone(v.items)
	v.mu.Unlock()
	items = slices.DeleteFunc(items, func(item Item) bool { b, ok := item.(*Button); return ok && b.Hidden })
	slices.SortStableFunc(items, func(a, b Item) int { return a.renderedRow() - b.renderedRow() })
	var rows []discordgo.MessageComponent
	for index := 0; index < len(items); {
		row := items[index].renderedRow()
		var components []discordgo.MessageComponent
		for index < len(items) && items[index].renderedRow() == row {
			components = append(components, items[index].component())
			index++
		}
		rows = append(rows, discordgo.ActionsRow{Components: components})
	}
	if rows == nil {
		return []discordgo.MessageComponent{}
	}
	return rows
}

// Stop stops listening for interactions. OnTimeout does not run.
func (v *View) Stop() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.stopped = true
	v.expiry = time.Time{}
	if v.timer != nil {
		v.timer.Stop()
		v.timer = nil
	}
}

// IsFinished reports whether the view stopped or timed out.
func (v *View) IsFinished() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.stopped
}

// startListening (re)starts the timeout, as disnake does each time the view
// is stored with a sent or edited message.
func (v *View) startListening(b *Bot) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.bot = b
	if v.Timeout <= 0 || v.stopped {
		return
	}
	if v.timer != nil {
		v.timer.Stop()
	}
	v.expiry = time.Now().Add(v.Timeout)
	v.timer = time.AfterFunc(v.Timeout, v.checkTimeout)
}

func (v *View) checkTimeout() {
	v.mu.Lock()
	if v.stopped || v.expiry.IsZero() {
		v.mu.Unlock()
		return
	}
	if remaining := time.Until(v.expiry); remaining > 0 {
		v.timer = time.AfterFunc(remaining, v.checkTimeout)
		v.mu.Unlock()
		return
	}
	v.stopped = true
	v.timer = nil
	b := v.bot
	onTimeout := v.OnTimeout
	v.mu.Unlock()
	if onTimeout != nil && b != nil {
		b.goTask("view timeout", func(ctx context.Context) error {
			v.callMu.Lock()
			defer v.callMu.Unlock()
			onTimeout(ctx)
			return nil
		})
	}
}

// dispatchItem runs the item callback in its own goroutine, after the
// timeout refresh and the check, like disnake's View._scheduled_task. The
// check runs without callMu, so another user's press is rejected while a
// callback runs. The callback shares callMu with other callbacks and waits
// only for a running OnTimeout.
func (v *View) dispatchItem(b *Bot, item Item, inter *Interaction) {
	v.mu.Lock()
	if v.stopped {
		v.mu.Unlock()
		return
	}
	v.mu.Unlock()
	b.goTask("view dispatch", func(ctx context.Context) error {
		v.mu.Lock()
		if v.Timeout > 0 && !v.expiry.IsZero() {
			v.expiry = time.Now().Add(v.Timeout)
		}
		check := v.Check
		v.mu.Unlock()
		err := func() (err error) {
			defer recoverError(&err)
			if check != nil {
				allow, err := check(ctx, inter)
				if err != nil || !allow {
					return err
				}
			}
			v.callMu.RLock()
			defer v.callMu.RUnlock()
			return item.call(ctx, inter)
		}()
		if err != nil {
			v.handleError(ctx, b, err, item, inter)
		}
		return nil
	})
}

func (v *View) handleError(ctx context.Context, b *Bot, err error, item Item, inter *Interaction) {
	if v.OnError != nil {
		v.OnError(ctx, err, item, inter)
		return
	}
	// disnake printed this to stderr.
	b.discordLogger.Error(fmt.Sprintf("Ignoring exception in view %s for item %s:", v.id, item.id()), "error", err)
}

// viewKey matches disnake's ViewStore key.
type viewKey struct {
	componentType discordgo.ComponentType
	messageID     string
	customID      string
}

type viewEntry struct {
	view *View
	item Item
}

// viewStore routes component interactions to views.
type viewStore struct {
	bot   *Bot
	mu    sync.Mutex
	views map[viewKey]viewEntry
}

func newViewStore(b *Bot) *viewStore {
	return &viewStore{bot: b, views: map[viewKey]viewEntry{}}
}

// prune drops finished views, like disnake's __verify_integrity.
func (s *viewStore) prune() {
	for key, entry := range s.views {
		if entry.view.IsFinished() {
			delete(s.views, key)
		}
	}
}

func (s *viewStore) add(view *View, messageID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	view.startListening(s.bot)
	for _, item := range view.Items() {
		if item.dispatchable() {
			s.views[viewKey{item.componentType(), messageID, item.id()}] = viewEntry{view, item}
		}
	}
}

func (s *viewStore) dispatch(inter *Interaction) {
	data := inter.MessageComponentData()
	messageID := ""
	if inter.Message != nil {
		messageID = inter.Message.ID
	}
	s.mu.Lock()
	s.prune()
	componentType := data.ComponentType
	entry, ok := s.views[viewKey{componentType, messageID, data.CustomID}]
	if !ok {
		entry, ok = s.views[viewKey{componentType, "", data.CustomID}]
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	entry.item.refresh(inter)
	entry.view.dispatchItem(s.bot, entry.item, inter)
}

func (s *viewStore) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.views {
		entry.view.Stop()
	}
	clear(s.views)
}

// OwnedView is a view that only the user who ran the command may use. On
// timeout it disables its buttons. It is the port of views.OwnedView.
type OwnedView struct {
	*View
	// Inter is the command interaction that made the view.
	Inter *Interaction

	mu           sync.Mutex
	messageInter *Interaction
}

// NewOwnedView returns an owned view with the default timeout.
func NewOwnedView(inter *Interaction, items ...Item) (*OwnedView, error) {
	view, err := NewView(items...)
	if err != nil {
		return nil, err
	}
	owned := &OwnedView{View: view, Inter: inter, messageInter: inter}
	view.Check = owned.check
	view.OnError = func(ctx context.Context, err error, _ Item, inter *Interaction) {
		ReportCallbackError(ctx, err, inter)
	}
	view.OnTimeout = owned.timeout
	return owned, nil
}

// MessageInteraction returns the latest interaction that edited the view's
// message. Its token is newer than the command's, which expires after 15
// minutes.
func (v *OwnedView) MessageInteraction() *Interaction {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.messageInter
}

// SetMessageInteraction records an interaction that edited the message.
func (v *OwnedView) SetMessageInteraction(inter *Interaction) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.messageInter = inter
}

func (v *OwnedView) check(ctx context.Context, inter *Interaction) (bool, error) {
	if inter.UserID() == v.Inter.UserID() {
		return true, nil
	}
	err := inter.Reply(ctx, Message{
		Embeds: []*discordgo.MessageEmbed{embeds.MakeError(
			"Not your interaction!",
			"You cannot interact with another user's buttons.",
		)},
		Ephemeral: true,
	})
	return false, err
}

func (v *OwnedView) timeout(ctx context.Context) {
	for _, item := range v.Items() {
		if button, ok := item.(*Button); ok {
			button.Disabled = true
		}
	}
	_, err := v.MessageInteraction().EditOriginalMessage(ctx, Message{View: v.View})
	if err != nil && !isHTTPError(err) && v.Inter.bot != nil {
		v.Inter.bot.Logger.Error("An owned view failed to disable its buttons.", "error", err)
	}
}

// ReportCallbackError logs an error from a view or modal callback and tells
// the user. The reply reuses the slash command error text.
func ReportCallbackError(ctx context.Context, err error, inter *Interaction) {
	logger := slog.Default()
	if inter.bot != nil {
		logger = logging.Named(inter.bot.root, ViewsLoggerName)
	}
	logger.Error("A view or modal callback failed.", "error", err)
	sendErr := inter.Send(ctx, Message{
		Embeds: []*discordgo.MessageEmbed{embeds.MakeError(
			"Unknown Error",
			"An error occurred while processing your command. Please contact @ragingenby for support.",
		)},
		Ephemeral: true,
	})
	if sendErr != nil && !isHTTPError(sendErr) {
		logger.Error("Cannot report a callback error to the user.", "error", sendErr)
	}
}

// Modal is a pop-up form, like disnake.ui.Modal.
type Modal struct {
	Title string
	// CustomID identifies the modal. Empty gets a random id.
	CustomID string
	Inputs   []*discordgo.TextInput
	// Timeout is how long the modal stays open. NewModal sets
	// DefaultModalTimeout.
	Timeout time.Duration
	// Callback runs when the user submits the modal.
	Callback func(ctx context.Context, inter *Interaction) error
	// OnError handles a callback error. Nil logs it.
	OnError func(ctx context.Context, err error, inter *Interaction)
	// OnTimeout runs when the modal is dropped without a submit.
	OnTimeout func(ctx context.Context)

	mu     sync.Mutex
	timer  *time.Timer
	remove func()
}

// NewModal returns a modal with a random custom id and the default timeout.
func NewModal(title string, inputs ...*discordgo.TextInput) *Modal {
	return &Modal{Title: title, CustomID: randomID(), Inputs: inputs, Timeout: DefaultModalTimeout}
}

type modalBody struct {
	Type discordgo.InteractionResponseType `json:"type"`
	Data modalData                         `json:"data"`
}

type modalData struct {
	Title      string                       `json:"title"`
	CustomID   string                       `json:"custom_id"`
	Components []discordgo.MessageComponent `json:"components"`
}

// SendModal shows a modal as the initial response.
func (i *Interaction) SendModal(ctx context.Context, modal *Modal) error {
	if modal.CustomID == "" {
		modal.CustomID = randomID()
	}
	components := make([]discordgo.MessageComponent, 0, len(modal.Inputs))
	for _, input := range modal.Inputs {
		components = append(components, discordgo.ActionsRow{Components: []discordgo.MessageComponent{input}})
	}
	if err := i.respond(ctx, discordgo.InteractionResponseModal, modalBody{
		Type: discordgo.InteractionResponseModal,
		Data: modalData{Title: modal.Title, CustomID: modal.CustomID, Components: components},
	}); err != nil {
		return err
	}
	i.bot.modals.add(i.UserID(), modal)
	return nil
}

func (m *Modal) startListening(b *Bot, remove func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remove = remove
	if m.timer != nil {
		m.timer.Stop()
	}
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = DefaultModalTimeout
	}
	m.timer = time.AfterFunc(timeout, func() {
		m.stopListening()
		if m.OnTimeout != nil {
			b.goTask("modal timeout", func(ctx context.Context) error {
				m.OnTimeout(ctx)
				return nil
			})
		}
	})
}

func (m *Modal) stopListening() {
	m.mu.Lock()
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	remove := m.remove
	m.remove = nil
	m.mu.Unlock()
	if remove != nil {
		remove()
	}
}

func (m *Modal) pauseTimeout() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.timer != nil {
		m.timer.Stop()
	}
}

type modalKey struct {
	userID   int64
	customID string
}

type modalStore struct {
	bot    *Bot
	mu     sync.Mutex
	modals map[modalKey]*Modal
}

func newModalStore(b *Bot) *modalStore {
	return &modalStore{bot: b, modals: map[modalKey]*Modal{}}
}

func (s *modalStore) add(userID int64, modal *Modal) {
	key := modalKey{userID, modal.CustomID}
	s.mu.Lock()
	existing := s.modals[key]
	s.mu.Unlock()
	if existing != nil {
		// Stop the timeout of an older modal with the same user and id.
		existing.stopListening()
	}
	s.mu.Lock()
	s.modals[key] = modal
	s.mu.Unlock()
	modal.startListening(s.bot, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.modals[key] == modal {
			delete(s.modals, key)
		}
	})
}

func (s *modalStore) dispatch(inter *Interaction) {
	key := modalKey{inter.UserID(), inter.ModalSubmitData().CustomID}
	s.mu.Lock()
	modal := s.modals[key]
	s.mu.Unlock()
	if modal == nil {
		return
	}
	// Stop the timeout but keep the modal stored in case the response fails
	// and the modal stays open.
	modal.pauseTimeout()
	remove := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.modals[key] == modal {
			delete(s.modals, key)
		}
	}
	s.bot.goTask("modal dispatch", func(ctx context.Context) error {
		err := func() (err error) {
			defer recoverError(&err)
			if modal.Callback == nil {
				return nil
			}
			return modal.Callback(ctx, inter)
		}()
		if err != nil {
			if modal.OnError != nil {
				modal.OnError(ctx, err, inter)
			} else {
				// disnake printed this to stderr.
				s.bot.discordLogger.Error("Ignoring exception in modal "+modal.CustomID+":", "error", err)
			}
		}
		if !inter.ResponseDone() {
			// The modal is still open for the user. Restart its timeout.
			modal.startListening(s.bot, remove)
		} else {
			modal.stopListening()
		}
		return nil
	})
}

func (s *modalStore) stopAll() {
	s.mu.Lock()
	modals := make([]*Modal, 0, len(s.modals))
	for _, modal := range s.modals {
		modals = append(modals, modal)
	}
	clear(s.modals)
	s.mu.Unlock()
	for _, modal := range modals {
		modal.pauseTimeout()
	}
}
