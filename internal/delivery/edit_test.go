package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// realSession returns a discordgo session whose requests all get one answer,
// and the requests' bodies.
func realSession(t *testing.T, status int, answer string) (*discordgo.Session, *[]string) {
	t.Helper()
	session, err := discordgo.New("Bot test")
	if err != nil {
		t.Fatal(err)
	}
	bodies := &[]string{}
	session.Client = &http.Client{Transport: roundTrip(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		*bodies = append(*bodies, request.Method+" "+request.URL.Path+" "+string(body))
		return &http.Response{
			StatusCode: status, Status: http.StatusText(status), Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(answer)), Request: request,
		}, nil
	})}
	return session, bodies
}

func editOne(t *testing.T, session *discordgo.Session) error {
	t.Helper()
	deliverer, _, _ := newDeliverer(t, SessionDiscord{Session: session})
	return deliverer.EditEmbeds(context.Background(), 5, 6, []*discordgo.MessageEmbed{{
		Title: "a", Image: &discordgo.MessageEmbedImage{URL: "attachment://matches.png"},
	}})
}

// An edit must send only the embeds. An empty attachments or content key
// would remove the comparison graphic or the ping text.
func TestEditSendsOnlyTheEmbeds(t *testing.T) {
	session, bodies := realSession(t, http.StatusOK, `{"id":"6","channel_id":"5"}`)
	if err := editOne(t, session); err != nil {
		t.Fatal(err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("sent %q", *bodies)
	}
	target, body, _ := strings.Cut((*bodies)[0], "{")
	if !strings.HasPrefix(target, "PATCH ") || !strings.HasSuffix(target, "/channels/5/messages/6 ") {
		t.Errorf("sent to %q", target)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte("{"+body), &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"content", "attachments", "allowed_mentions", "components", "flags"} {
		if value, ok := fields[key]; ok {
			t.Errorf("the edit sets %s to %s", key, value)
		}
	}
	if _, ok := fields["embeds"]; !ok {
		t.Errorf("the edit has no embeds: %s", body)
	}
}

// Discord answers 429 to edits of messages older than an hour. discordgo's
// own retry would sleep here until the limit ends.
func TestRateLimitedEditReturnsAtOnce(t *testing.T) {
	session, bodies := realSession(t, http.StatusTooManyRequests, `{"message":"Maximum number of edits to messages older than 1 hour reached. Try again later.","retry_after":600,"code":30046}`)
	started := time.Now()
	err := editOne(t, session)
	var limited *discordgo.RateLimitError
	if !errors.As(err, &limited) || limited.RetryAfter != 10*time.Minute {
		t.Fatalf("EditEmbeds() error = %v", err)
	}
	if took := time.Since(started); took > 5*time.Second || len(*bodies) != 1 {
		t.Errorf("took %v and %d requests", took, len(*bodies))
	}
}

// discordgo's own retry of a 502 would sleep when the failed request used up
// the limit.
func TestEditDoesNotRetryABadGateway(t *testing.T) {
	session, bodies := realSession(t, http.StatusBadGateway, "")
	if err := editOne(t, session); err == nil {
		t.Error("EditEmbeds() returned no error")
	}
	if len(*bodies) != 1 {
		t.Errorf("sent %d requests, want 1", len(*bodies))
	}
}

// discordgo sleeps in its bucket when an earlier answer used up the limit.
func TestEditDoesNotSleepOutAKnownLimit(t *testing.T) {
	session, bodies := realSession(t, http.StatusOK, `{"id":"6","channel_id":"5"}`)
	respond := session.Client.Transport
	session.Client.Transport = roundTrip(func(request *http.Request) (*http.Response, error) {
		response, err := respond.RoundTrip(request)
		if err == nil {
			response.Header.Set("X-RateLimit-Remaining", "0")
			response.Header.Set("X-RateLimit-Reset-After", "60")
		}
		return response, err
	})
	if err := editOne(t, session); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	err := editOne(t, session)
	var limited *discordgo.RateLimitError
	if !errors.As(err, &limited) || limited.RetryAfter < 50*time.Second {
		t.Fatalf("EditEmbeds() error = %v", err)
	}
	if took := time.Since(started); took > 5*time.Second || len(*bodies) != 1 {
		t.Errorf("took %v and %d requests", took, len(*bodies))
	}
}

func TestEditOfADeletedMessage(t *testing.T) {
	session, _ := realSession(t, http.StatusNotFound, `{"message":"Unknown Message","code":10008}`)
	if err := editOne(t, session); !errors.Is(err, ErrMessageGone) {
		t.Errorf("EditEmbeds() error = %v, want ErrMessageGone", err)
	}
}
