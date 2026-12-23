package outbox

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/RagingEnby/SkypixelV3/internal/delivery"
	"github.com/RagingEnby/SkypixelV3/internal/delivery/deliverytest"
	"github.com/RagingEnby/SkypixelV3/internal/embeds"
	"github.com/RagingEnby/SkypixelV3/internal/mojang"
	"github.com/RagingEnby/SkypixelV3/internal/store"
)

// bidHarness adds a bid editor with a fixed clock to the outbox harness.
type bidHarness struct {
	*harness
	editor  *BidEditor
	players *bidPlayers
	now     float64
}

// bidPlayers names each player after their UUID, or fails with err.
type bidPlayers struct{ err error }

func (p *bidPlayers) Get(_ context.Context, uuid string) (*mojang.Player, error) {
	if p.err != nil {
		return nil, p.err
	}
	return &mojang.Player{Name: "name_" + uuid, ID: uuid}, nil
}

func newBidHarness(t *testing.T) *bidHarness {
	h := &bidHarness{harness: newHarness(t), players: &bidPlayers{}, now: 1000}
	h.open()
	return h
}

func (h *bidHarness) open() {
	h.editor = NewBidEditor(h.db, delivery.New(h.discord, h.dir, h.logger), h.players, h.logger)
	h.editor.Now = func() float64 { return h.now }
}

// auctionAlert returns an alert as the auction tracker builds it.
func auctionAlert(id string, bid int64) store.Alert {
	content := "ping"
	alert := embeds.MakeAlert(1, &content, 0,
		&discordgo.MessageEmbed{Title: id, Fields: []*discordgo.MessageEmbedField{
			{Name: "Starting Bid", Value: "10", Inline: true},
			{Name: embeds.CurrentBidField, Value: embeds.CurrentBid(bid, "", 0), Inline: true},
			{Name: "Auction End", Value: "soon", Inline: true},
		}},
		&discordgo.MessageEmbed{Title: "twins"})
	alert.Auction = &store.AuctionBid{AuctionID: id, Bid: bid, EndsAt: 2_000_000}
	return alert
}

func (h *bidHarness) bid(id string, bid int64) {
	h.t.Helper()
	if err := h.db.SaveBids(context.Background(), []store.AuctionBid{{AuctionID: id, Bid: bid}}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *bidHarness) edit() {
	h.t.Helper()
	if err := h.editor.Flush(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

// shown returns the message and Current Bid text of each edit so far.
func (h *bidHarness) shown() []string {
	var out []string
	for _, edit := range h.discord.EditedMessages() {
		out = append(out, edit.ID+"="+(*edit.Embeds)[0].Fields[1].Value)
	}
	return out
}

func (h *bidHarness) count(table string) int {
	h.t.Helper()
	conn, err := sql.Open("sqlite", h.path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer conn.Close()
	var count int
	if err := conn.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil {
		h.t.Fatal(err)
	}
	return count
}

func (h *bidHarness) wantShown(want ...string) {
	h.t.Helper()
	if got := h.shown(); !slices.Equal(got, want) {
		h.t.Errorf("edits = %q, want %q", got, want)
	}
}

func TestNewBidEditsTheSentMessage(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	h.edit()
	h.wantShown()
	h.bid("a", 1_500_000)
	h.edit()
	h.edit()
	h.wantShown("1=1.5M")
	h.bid("a", 2_000_000)
	h.edit()
	h.wantShown("1=1.5M", "1=2M")

	edit := h.discord.EditedMessages()[1]
	if edit.Channel != "1" || edit.Content != nil || edit.Attachments != nil {
		t.Errorf("the edit changes more than the embeds: %+v", edit)
	}
	list := *edit.Embeds
	if len(list) != 2 || list[0].Title != "a" || len(list[0].Fields) != 3 || list[0].Fields[0].Value != "10" || list[1].Title != "twins" {
		t.Errorf("the edit lost part of the message: %+v", list)
	}
}

func TestEveryMessageOfAnAuctionIsEdited(t *testing.T) {
	h := newBidHarness(t)
	h.discord.Cache(deliverytest.Thread(5, 1, ""))
	thread := auctionAlert("a", 0)
	thread.ThreadID = 5
	h.save(auctionAlert("a", 0), thread)
	h.mustFlush(true)
	h.bid("a", 50)
	h.edit()
	var channels []string
	for _, edit := range h.discord.EditedMessages() {
		channels = append(channels, edit.Channel)
	}
	slices.Sort(channels)
	// A thread message is edited through the thread's ID.
	if !slices.Equal(channels, []string{"1", "5"}) {
		t.Errorf("edited channels %q", channels)
	}
}

func TestBidBeforeTheMessageIsSentIsShownAfterwards(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.bid("a", 50)
	h.edit()
	h.wantShown()
	h.mustFlush(true)
	h.edit()
	h.wantShown("1=50")
}

func TestBidsSurviveARestart(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	h.bid("a", 50)
	h.restart()
	h.open()
	h.edit()
	h.wantShown("1=50")
}

func TestLowerAndUnfollowedBidsAreIgnored(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 100))
	h.mustFlush(true)
	h.bid("a", 50)
	h.bid("stranger", 900)
	h.edit()
	h.wantShown()
	if count := h.count("auction_bids"); count != 1 {
		t.Errorf("following %d auctions, want 1", count)
	}
}

func TestEditShowsTheBidderAndTheTime(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	save := func(bid store.AuctionBid) {
		bid.AuctionID = "a"
		if err := h.db.SaveBids(context.Background(), []store.AuctionBid{bid}); err != nil {
			t.Fatal(err)
		}
		h.edit()
	}
	save(store.AuctionBid{Bid: 50, Bidder: "uuid1", BidAt: 7_999})
	// The same or a lower bid changes neither, even with a newer end time.
	save(store.AuctionBid{Bid: 50, Bidder: "uuid2", BidAt: 9_000, EndsAt: 3_000_000})
	save(store.AuctionBid{Bid: 40, Bidder: "uuid2", BidAt: 9_000})
	h.players.err = errors.New("lookup failed")
	save(store.AuctionBid{Bid: 60, Bidder: "uuid3", BidAt: 10_000})
	h.wantShown("1=50\n-# by name\\_uuid1\n-# <t:7:R>", "1=60\n-# by uuid3\n-# <t:10:R>")
}

func TestBidWithTheSameShortTextIsStillEdited(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 46_120_000))
	h.mustFlush(true)
	h.bid("a", 46_121_000)
	h.edit()
	// The bidder and the time are new.
	h.wantShown("1=46.12M")
	if due, err := h.db.DueBidEdits(context.Background(), h.now); err != nil || len(due) != 0 {
		t.Errorf("due edits = %v, %v", due, err)
	}
}

func TestFailedEditIsRetriedWithTheNewestBid(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	h.discord.OnEditMessage(func(*discordgo.MessageEdit) error { return deliverytest.Unavailable() })
	h.bid("a", 50)
	h.edit()
	h.discord.OnEditMessage(nil)
	h.bid("a", 60)
	h.edit()
	h.wantShown()
	h.now += DefaultRetryDelay
	h.edit()
	h.wantShown("1=60")
	if lines := h.logs.Messages(slog.LevelWarn); len(lines) != 1 {
		t.Errorf("logged %q, want one warning", lines)
	}
}

func TestDeletedMessageIsForgotten(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	h.discord.OnEditMessage(func(*discordgo.MessageEdit) error {
		return deliverytest.RESTError(http.StatusNotFound, 10008, "Unknown Message")
	})
	h.bid("a", 50)
	h.edit()
	if count := h.count("auction_messages"); count != 0 {
		t.Errorf("%d messages are still followed", count)
	}
	if lines := h.logs.Messages(slog.LevelWarn); len(lines) != 0 {
		t.Errorf("logged %q", lines)
	}
}

func TestMutedBidsAreShownAfterUnmute(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	muted := filepath.Join(h.dir, delivery.MutedFile)
	if err := os.WriteFile(muted, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.bid("a", 50)
	h.edit()
	h.wantShown()
	if err := os.Remove(muted); err != nil {
		t.Fatal(err)
	}
	h.edit()
	h.wantShown("1=50")
}

func TestEndedAuctionsAreForgottenAfterTheFinalBid(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	h.bid("a", 50)
	// The auction ended at 2000 seconds.
	h.now = 2000 + DefaultKeepEnded + 1
	h.edit()
	h.wantShown("1=50")
	if bids, messages := h.count("auction_bids"), h.count("auction_messages"); bids != 0 || messages != 0 {
		t.Errorf("%d auctions and %d messages are still followed", bids, messages)
	}
}

func TestRateLimitedChannelDoesNotHoldBackOthers(t *testing.T) {
	h := newBidHarness(t)
	h.discord.Cache(deliverytest.TextChannel(2, ""))
	other := auctionAlert("b", 0)
	other.ChannelID = 2
	h.save(auctionAlert("a", 0), auctionAlert("a", 0), other)
	h.mustFlush(true)
	tries := 0
	limited := true
	h.discord.OnEditMessage(func(edit *discordgo.MessageEdit) error {
		if edit.Channel != "1" {
			return nil
		}
		tries++
		if limited {
			return &discordgo.RateLimitError{RateLimit: &discordgo.RateLimit{TooManyRequests: &discordgo.TooManyRequests{RetryAfter: 5 * time.Minute}}}
		}
		return nil
	})
	h.bid("a", 50)
	h.bid("b", 60)
	h.edit()
	if edits := h.discord.EditedMessages(); len(edits) != 1 || edits[0].Channel != "2" {
		t.Fatalf("edits = %q", h.shown())
	}
	h.now += 299
	h.bid("a", 70)
	h.edit()
	if tries != 1 {
		t.Errorf("tried %d edits in the limited channel, want 1", tries)
	}
	limited = false
	h.now += 2
	h.edit()
	for _, edit := range h.discord.EditedMessages()[1:] {
		if text := (*edit.Embeds)[0].Fields[1].Value; text != "70" {
			t.Errorf("shown bid after the limit = %q, want 70", text)
		}
	}
	if tries != 3 {
		t.Errorf("tried %d edits, want 3", tries)
	}
	if lines := h.logs.Messages(slog.LevelWarn); len(lines) != 0 {
		t.Errorf("logged %q", lines)
	}
}

func TestLimitOnOldMessagesDoesNotHoldBackNewOnes(t *testing.T) {
	h := newBidHarness(t)
	const epoch = 1_420_070_400
	h.now = epoch + 2*oldMessageAge
	oldID := strconv.Itoa(1 << 22)
	newID := strconv.Itoa(int(2*oldMessageAge*1000) << 22)
	ids := []string{oldID, newID}
	h.discord.OnSend(func(int64, *discordgo.MessageSend) (*discordgo.Message, error) {
		id := ids[0]
		ids = ids[1:]
		return &discordgo.Message{ID: id}, nil
	})
	h.save(auctionAlert("a", 0), auctionAlert("a", 0))
	h.mustFlush(true)
	h.discord.OnEditMessage(func(edit *discordgo.MessageEdit) error {
		if edit.ID == oldID {
			return &discordgo.RateLimitError{RateLimit: &discordgo.RateLimit{TooManyRequests: &discordgo.TooManyRequests{RetryAfter: 4 * time.Second}}}
		}
		return nil
	})
	h.bid("a", 50)
	h.edit()
	h.wantShown(newID + "=50")
	// The next pass runs when the limit ends.
	if wait := h.editor.nextPass(); wait < 4*time.Second || wait > 5*time.Second {
		t.Errorf("next pass in %v, want 4s", wait)
	}
	h.now += 5
	if wait := h.editor.nextPass(); wait != h.editor.PollInterval {
		t.Errorf("next pass in %v, want %v", wait, h.editor.PollInterval)
	}
}

func TestAlertSentLongAfterTheEndStillGetsTheFinalBid(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.bid("a", 50)
	// The bot was muted, so the alert is still waiting.
	h.now = 2000 + DefaultKeepBehind + 1
	h.edit()
	h.mustFlush(true)
	h.edit()
	h.wantShown("1=50")
}

func TestMessageBehindTheFinalBidIsKeptForAWeek(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	h.bid("a", 50)
	h.discord.OnEditMessage(func(*discordgo.MessageEdit) error {
		return deliverytest.RESTError(http.StatusBadRequest, 50083, "Thread is archived")
	})
	h.now = 2000 + DefaultKeepEnded + 1
	h.edit()
	if count := h.count("auction_messages"); count != 1 {
		t.Fatalf("%d messages are followed, want 1", count)
	}
	h.now = 2000 + DefaultKeepBehind + 1
	h.edit()
	if count := h.count("auction_messages"); count != 0 {
		t.Errorf("%d messages are followed after a week", count)
	}
}

func TestFailedSentMarkKeepsTheMessage(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	failure := errors.New("disk full")
	h.db.SetWriteHook(func(point store.WritePoint, _ string) error {
		if point == store.PointUpdate {
			return failure
		}
		return nil
	})
	if err := h.flush(true); !errors.Is(err, failure) {
		t.Fatalf("Flush() error = %v", err)
	}
	h.db.SetWriteHook(nil)
	h.mustFlush(true)
	h.bid("a", 50)
	h.edit()
	h.wantShown("1=50")
	if sent := len(h.discord.Sent()); sent != 1 {
		t.Errorf("sent %d messages, want 1", sent)
	}
}

func TestRunEditsAsSoonAsABidIsSaved(t *testing.T) {
	h := newBidHarness(t)
	h.save(auctionAlert("a", 0))
	h.mustFlush(true)
	edited := make(chan struct{}, 1)
	h.discord.OnEditMessage(func(*discordgo.MessageEdit) error {
		edited <- struct{}{}
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.editor.Run(ctx)
	}()
	h.bid("a", 50)
	select {
	case <-edited:
	case <-time.After(5 * time.Second):
		t.Error("the bid was not edited in")
	}
	cancel()
	<-done
}
