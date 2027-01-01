// Package mojang looks up Minecraft players through the RagingEnby API and
// caches them by UUID and by name.
package mojang

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RagingEnby/SkypixelV3/internal/constants"
	"github.com/RagingEnby/SkypixelV3/internal/httpx"
)

const (
	// BulkLimit is the most identifiers one bulk request can carry.
	BulkLimit int = 1000
	// CacheTTL is how long a cached player stays valid.
	CacheTTL time.Duration = 30 * time.Minute
	// CacheMaxEntries limits the cache keys. Each player uses two keys, its
	// UUID and its lowercase name.
	CacheMaxEntries int = 2048

	playerPath  string = "/mojang/player/"
	playersPath string = "/mojang/players"

	// Python's datetime covers years 1 to 9999. A timestamp outside that range
	// is an unreadable answer.
	minTimestamp int64 = -62135596800
	maxTimestamp int64 = 253402300799
)

// NotFoundError says that no player has the identifier. It is also returned
// for an identifier that is not a valid name or UUID, without asking the API.
type NotFoundError struct {
	Identifier string
}

func (e *NotFoundError) Error() string {
	return "no Minecraft player matches " + strconv.Quote(e.Identifier)
}

// IsNotFound reports whether err is a NotFoundError.
func IsNotFound(err error) bool {
	var notFound *NotFoundError
	return errors.As(err, &notFound)
}

// LookupError says that the API answered, but not with a player. That is an
// API fault, so callers must not tell the user that the player does not exist.
type LookupError struct {
	// Message is the Python bot's error text.
	Message string
	Err     error
}

func (e *LookupError) Error() string { return e.Message }

func (e *LookupError) Unwrap() error { return e.Err }

// IsLookupError reports whether err is a LookupError.
func IsLookupError(err error) bool {
	var lookup *LookupError
	return errors.As(err, &lookup)
}

// AnswerError says that a bulk answer was not the JSON object with a players
// list that the API documents. Python raised ValueError here.
type AnswerError struct {
	Message string
	Err     error
}

func (e *AnswerError) Error() string { return e.Message }

func (e *AnswerError) Unwrap() error { return e.Err }

// playerError is why one player object could not be read.
type playerError struct{ message string }

func (e *playerError) Error() string { return e.message }

// Player is one Minecraft account. Players are shared between callers through
// the cache, so do not change one after it is made.
type Player struct {
	Name string
	// ID is the UUID as the API sent it.
	ID string
	// LastUpdated is when the API last refreshed the player, in UTC.
	LastUpdated time.Time
	// cachedAt is when this process stored the player. LastUpdated comes from
	// the API and can be older than the TTL, so the cache measures age from here.
	cachedAt time.Time
}

// playerJSON is the wire form of a player, in the Python bot's key order.
type playerJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	LastUpdated int64  `json:"lastUpdated"`
}

// Avatar returns the URL of the player's head image.
func (p *Player) Avatar() string {
	return fmt.Sprintf(constants.MCHeadImage, p.ID)
}

// MarshalJSON writes the id, the name, and lastUpdated in whole seconds.
func (p *Player) MarshalJSON() ([]byte, error) {
	seconds := p.LastUpdated.Unix()
	if seconds < 0 && p.LastUpdated.Nanosecond() != 0 {
		// Python truncates toward zero, and Unix rounds down.
		seconds++
	}
	return json.Marshal(playerJSON{ID: p.ID, Name: p.Name, LastUpdated: seconds})
}

// NormalizeIdentifier removes dashes and lowercases the identifier, which
// gives the cache key for a name or a UUID.
func NormalizeIdentifier(identifier string) string {
	return strings.ToLower(strings.ReplaceAll(identifier, "-", ""))
}

// IsValidIdentifier accepts a Minecraft username or a UUID with or without
// dashes.
func IsValidIdentifier(identifier string) bool {
	return isName(identifier) || isUUID(identifier)
}

// isName matches [A-Za-z0-9_]{1,16}.
func isName(identifier string) bool {
	if len(identifier) < 1 || len(identifier) > 16 {
		return false
	}
	for i := range len(identifier) {
		c := identifier[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// isUUID matches 32 hex digits once the dashes are removed.
func isUUID(identifier string) bool {
	digits := 0
	for i := range len(identifier) {
		c := identifier[i]
		switch {
		case c == '-':
		case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			digits++
		default:
			return false
		}
	}
	return digits == 32
}

// Client looks up players and holds the player cache. It is safe for
// concurrent use. Create one with New and share it.
type Client struct {
	http     *httpx.Client
	inflight *SharedRequests[*Player]

	mu         sync.Mutex
	cache      *orderedPlayers
	maxEntries int
	// now is replaced in tests.
	now func() time.Time
}

// New returns a client that sends its requests through http.
func New(http *httpx.Client) *Client {
	return &Client{
		http:       http,
		inflight:   NewSharedRequests[*Player]("player"),
		cache:      newOrderedPlayers(),
		maxEntries: CacheMaxEntries,
		now:        time.Now,
	}
}

// Close cancels the lookups in flight and waits for them to stop.
func (c *Client) Close(ctx context.Context) error {
	return c.inflight.Close(ctx)
}

// NewPlayer makes a player and stores it in the cache. A zero lastUpdated
// means now.
func (c *Client) NewPlayer(name, uuid string, lastUpdated time.Time) *Player {
	return c.newPlayer(name, uuid, lastUpdated, !lastUpdated.IsZero())
}

// newPlayer takes updated separately because the API can send the first
// second of year 1, which is also Go's zero time.
func (c *Client) newPlayer(name, uuid string, lastUpdated time.Time, updated bool) *Player {
	now := c.now()
	if !updated {
		lastUpdated = now
	}
	player := &Player{Name: name, ID: uuid, LastUpdated: lastUpdated.UTC(), cachedAt: now}
	c.store(player)
	return player
}

func (c *Client) expired(player *Player) bool {
	return c.now().Sub(player.cachedAt) >= CacheTTL
}

func (c *Client) store(player *Player) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Cached drops an expired entry when it reads it. Scan the whole cache
	// only when it is full, not on every insert.
	if c.cache.len() >= c.maxEntries {
		c.cache.deleteIf(c.expired)
	}
	uuid := NormalizeIdentifier(player.ID)
	if previous := c.cache.get(uuid); previous != nil {
		// Drop the name the player had before a rename.
		oldName := strings.ToLower(previous.Name)
		if c.cache.get(oldName) == previous {
			c.cache.delete(oldName)
		}
	}
	c.cache.delete(uuid)
	c.cache.set(uuid, player)
	c.cache.set(strings.ToLower(player.Name), player)
	for c.cache.len() > c.maxEntries {
		c.cache.deleteOldest()
	}
}

// Cached returns the cached player for a name or UUID, or nil. It never asks
// the API.
func (c *Client) Cached(identifier string) *Player {
	key := NormalizeIdentifier(identifier)
	c.mu.Lock()
	defer c.mu.Unlock()
	player := c.cache.get(key)
	if player != nil && c.expired(player) {
		c.cache.delete(key)
		return nil
	}
	return player
}

// CacheLen returns the number of cache keys in use.
func (c *Client) CacheLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cache.len()
}

// ClearCache forgets every cached player.
func (c *Client) ClearCache() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache = newOrderedPlayers()
}

// Get returns the player for a name or UUID. It returns a NotFoundError when
// the identifier is invalid or the API has no such player, and a LookupError
// when the API's answer cannot be read.
//
// Callers that ask for the same player at once share one request. Cancelling
// ctx stops the wait, not the request.
func (c *Client) Get(ctx context.Context, identifier string) (*Player, error) {
	if !IsValidIdentifier(identifier) {
		return nil, &NotFoundError{Identifier: identifier}
	}
	if cached := c.Cached(identifier); cached != nil {
		return cached, nil
	}
	return c.inflight.Run(ctx, NormalizeIdentifier(identifier),
		func(ctx context.Context) (*Player, error) { return c.fetch(ctx, identifier) })
}

func (c *Client) fetch(ctx context.Context, identifier string) (*Player, error) {
	response, err := c.http.Get(ctx, c.http.APIURL()+playerPath+identifier)
	if err != nil {
		return nil, err
	}
	if response.Status == 404 {
		return nil, &NotFoundError{Identifier: identifier}
	}
	if err := response.Check(); err != nil {
		return nil, err
	}
	player, err := c.parsePlayer(response.Body)
	if err != nil {
		return nil, &LookupError{
			Message: fmt.Sprintf("The player API returned an unreadable answer for %s.", identifier),
			Err:     err,
		}
	}
	return player, nil
}

// Bulk looks up many players in as few requests as the API allows. The result
// is keyed by the identifier as given when it is the player's UUID, and by the
// lowercase identifier when it is a name. Identifiers that are invalid or
// unknown to the API are left out.
func (c *Client) Bulk(ctx context.Context, identifiers []string) (map[string]*Player, error) {
	players := make(map[string]*Player, len(identifiers))
	missing := make(map[string]struct{})
	var keys []string
	seen := make(map[string]struct{}, len(identifiers))
	for _, identifier := range identifiers {
		key := NormalizeIdentifier(identifier)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		if cached := c.Cached(key); cached != nil {
			players[key] = cached
		} else if IsValidIdentifier(key) {
			// One invalid identifier makes the API reject the whole request.
			missing[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	for start := 0; start < len(keys); start += BulkLimit {
		batch := keys[start:min(start+BulkLimit, len(keys))]
		// The player API takes a bare list and rejects an object with a 422.
		response, err := c.http.PostJSON(ctx, c.http.APIURL()+playersPath, batch)
		if err != nil {
			return nil, err
		}
		if err := response.Check(); err != nil {
			return nil, err
		}
		rawPlayers, err := playersList(response.Body)
		if err != nil {
			return nil, err
		}
		for _, raw := range rawPlayers {
			player, err := c.parsePlayer(raw)
			if err != nil {
				return nil, &LookupError{
					Message: "The player API returned an unreadable player in a bulk answer.",
					Err:     err,
				}
			}
			for _, key := range [2]string{NormalizeIdentifier(player.ID), strings.ToLower(player.Name)} {
				if _, wanted := missing[key]; wanted {
					players[key] = player
				}
			}
		}
	}
	result := make(map[string]*Player, len(players))
	for _, identifier := range identifiers {
		key := NormalizeIdentifier(identifier)
		player, found := players[key]
		if !found {
			continue
		}
		if key == NormalizeIdentifier(player.ID) {
			result[identifier] = player
		} else {
			result[strings.ToLower(identifier)] = player
		}
	}
	return result, nil
}

// playersList returns the elements of the "players" list in a bulk answer.
func playersList(body []byte) ([]json.RawMessage, error) {
	const message string = "The player API did not return a players list."
	var whole json.RawMessage
	if err := json.Unmarshal(body, &whole); err != nil {
		return nil, &AnswerError{Message: "The player API returned invalid JSON.", Err: err}
	}
	if firstByte(body) != '{' {
		return nil, &AnswerError{Message: message}
	}
	// Keys are matched by exact name, which decoding into a struct would not do.
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, &AnswerError{Message: message, Err: err}
	}
	rawList := answer["players"]
	if firstByte(rawList) != '[' {
		return nil, &AnswerError{Message: message}
	}
	var rawPlayers []json.RawMessage
	if err := json.Unmarshal(rawList, &rawPlayers); err != nil {
		return nil, &AnswerError{Message: message, Err: err}
	}
	return rawPlayers, nil
}

// firstByte returns the first byte of raw that is not JSON whitespace, or 0.
func firstByte(raw []byte) byte {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 {
		return 0
	}
	return trimmed[0]
}

// parsePlayer reads one player object and stores the player in the cache. It
// accepts "uuid" and "username" where "id" and "name" are absent.
func (c *Client) parsePlayer(raw []byte) (*Player, error) {
	if firstByte(raw) != '{' {
		return nil, &playerError{"Expected a player object."}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	uuid, uuidOK := stringField(fields, "id", "uuid")
	name, nameOK := stringField(fields, "name", "username")
	if !uuidOK || !nameOK || uuid == "" || name == "" {
		return nil, &playerError{"The player object needs an id and a name."}
	}
	lastUpdated, updated, err := parseLastUpdated(fields["lastUpdated"])
	if err != nil {
		return nil, err
	}
	return c.newPlayer(name, uuid, lastUpdated, updated), nil
}

// stringField returns the string under key, or under fallback when key is
// absent. A key that is present with a null value does not fall back.
func stringField(fields map[string]json.RawMessage, key, fallback string) (string, bool) {
	raw, present := fields[key]
	if !present {
		raw = fields[fallback]
	}
	if firstByte(raw) != '"' {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

// parseLastUpdated turns the API's lastUpdated into a time. It reports false
// when the field is absent or empty, and the caller then uses the current time.
func parseLastUpdated(raw json.RawMessage) (time.Time, bool, error) {
	if len(raw) == 0 {
		return time.Time{}, false, nil
	}
	// The field can hold any JSON type, and Python treats every empty value
	// (null, false, 0, "", [], {}) as absent, so decode it without a schema.
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return time.Time{}, false, err
	}
	notNumber := &playerError{"lastUpdated must be a number."}
	switch typed := value.(type) {
	case nil:
		return time.Time{}, false, nil
	case bool:
		if !typed {
			return time.Time{}, false, nil
		}
		// Python counts True as the number 1.
		return time.Unix(1, 0).UTC(), true, nil
	case string:
		if typed == "" {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, notNumber
	case []any:
		if len(typed) == 0 {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, notNumber
	case map[string]any:
		if len(typed) == 0 {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, notNumber
	case json.Number:
		return timestampTime(typed)
	default:
		return time.Time{}, false, notNumber
	}
}

// timestampTime converts Unix seconds to a time. Fractions are rounded to the
// microsecond, as Python's datetime does.
func timestampTime(number json.Number) (time.Time, bool, error) {
	outOfRange := &playerError{"lastUpdated is out of range."}
	if seconds, err := strconv.ParseInt(number.String(), 10, 64); err == nil {
		if seconds == 0 {
			return time.Time{}, false, nil
		}
		if seconds < minTimestamp || seconds > maxTimestamp {
			return time.Time{}, false, outOfRange
		}
		return time.Unix(seconds, 0).UTC(), true, nil
	}
	value, err := strconv.ParseFloat(number.String(), 64)
	if err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
		return time.Time{}, false, outOfRange
	}
	if value == 0 {
		return time.Time{}, false, nil
	}
	whole := math.Floor(value)
	micros := math.RoundToEven((value - whole) * 1e6)
	if whole < float64(minTimestamp) || whole > float64(maxTimestamp) {
		return time.Time{}, false, outOfRange
	}
	return time.Unix(int64(whole), int64(micros)*1000).UTC(), true, nil
}
