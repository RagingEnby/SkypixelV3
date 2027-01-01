// Package subscriptions loads the alert subscriptions: the channels that
// receive each alert, and the text sent with it.
//
// The list lives in a TOML file so that adding or removing a subscriber
// server does not need a code change. See config/subscriptions.toml for the
// format.
package subscriptions

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/RagingEnby/SkypixelV3/internal/config"
)

// EnvironmentVariable names the file to read instead of DefaultPath.
const EnvironmentVariable string = "SKYPIXEL_SUBSCRIPTIONS"

// DefaultPath is the tracked subscriptions file.
const DefaultPath string = "config/subscriptions.toml"

// FlatSections are the sections that hold one channel list each, in the
// order Python declared them.
var FlatSections = [...]string{"version", "motd", "job", "fire_sale", "alpha", "zone"}

// RankKeys are the rank.<key> sections. They are the SpecialRank values
// from skypixel/domain/types.py plus "special", which the rank tracker uses
// for ranks without their own section.
var RankKeys = [...]string{"youtube", "staff", "pig_plus_plus_plus", "innit", "events", "mojang", "mcp", "special"}

// Error is a malformed subscriptions file. It unwraps to a *config.Error with
// the same message, so startup exits with the message as for any other
// configuration problem.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

// Unwrap returns the configuration error that startup reports.
func (e *Error) Unwrap() error { return &config.Error{Message: e.Message} }

func errorf(format string, args ...any) *Error {
	return &Error{Message: fmt.Sprintf(format, args...)}
}

// Channel is one subscribed channel and the text sent with its alerts, such
// as a role mention, or "" for no text.
type Channel struct {
	ID   int64
	Ping string
}

// Channels lists subscribed channels in file order, like the Python dict of
// channel ID to ping.
type Channels []Channel

// Get returns the ping for a channel.
func (c Channels) Get(id int64) (string, bool) {
	for _, channel := range c {
		if channel.ID == id {
			return channel.Ping, true
		}
	}
	return "", false
}

// Merge returns c updated with other, like Python's dict.update: a channel
// already in c keeps its place and takes other's ping, and new channels go
// to the end.
func (c Channels) Merge(other Channels) Channels {
	merged := slices.Clone(c)
	for _, channel := range other {
		index := slices.IndexFunc(merged, func(existing Channel) bool { return existing.ID == channel.ID })
		if index >= 0 {
			merged[index].Ping = channel.Ping
		} else {
			merged = append(merged, channel)
		}
	}
	return merged
}

// RankSection is one rank.<key> list.
type RankSection struct {
	Key      string
	Channels Channels
}

// Ranks holds the rank sections in file order.
type Ranks []RankSection

// Get returns the channels for a rank key.
func (r Ranks) Get(key string) (Channels, bool) {
	for _, section := range r {
		if section.Key == key {
			return section.Channels, true
		}
	}
	return nil, false
}

// Has reports whether the rank has its own section.
func (r Ranks) Has(key string) bool {
	_, ok := r.Get(key)
	return ok
}

// Subscriptions is the parsed file.
type Subscriptions struct {
	Version  Channels
	Motd     Channels
	Job      Channels
	FireSale Channels
	Alpha    Channels
	Zone     Channels
	Rank     Ranks
}

// Section is one channel list with its name in the file, such as rank.staff.
type Section struct {
	Name     string
	Channels Channels
}

// Sections returns every channel list: the flat sections in FlatSections
// order, then the rank sections in file order.
func (s *Subscriptions) Sections() []Section {
	sections := []Section{
		{"version", s.Version},
		{"motd", s.Motd},
		{"job", s.Job},
		{"fire_sale", s.FireSale},
		{"alpha", s.Alpha},
		{"zone", s.Zone},
	}
	for _, rank := range s.Rank {
		sections = append(sections, Section{"rank." + rank.Key, rank.Channels})
	}
	return sections
}

func (s *Subscriptions) flat(name string) *Channels {
	switch name {
	case "version":
		return &s.Version
	case "motd":
		return &s.Motd
	case "job":
		return &s.Job
	case "fire_sale":
		return &s.FireSale
	case "alpha":
		return &s.Alpha
	case "zone":
		return &s.Zone
	}
	return nil
}

// ConfiguredPath returns SKYPIXEL_SUBSCRIPTIONS, or DefaultPath when it is
// unset.
func ConfiguredPath() string {
	if path, ok := os.LookupEnv(EnvironmentVariable); ok {
		return path
	}
	return DefaultPath
}

// Load reads and checks the subscriptions file. An empty path means
// ConfiguredPath().
func Load(path string) (*Subscriptions, error) {
	if path == "" {
		path = ConfiguredPath()
	}
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errorf("The subscriptions file %s does not exist. Set %s to its path.", path, EnvironmentVariable)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return Parse(string(text), path)
}

// Parse checks TOML text and returns the subscriptions it lists. source
// names the text in error messages.
func Parse(text string, source string) (*Subscriptions, error) {
	data := map[string]any{}
	meta, err := toml.Decode(text, &data)
	if err != nil {
		return nil, errorf("%s is not valid TOML: %s", source, err)
	}
	subscriptions, err := parse(data, rankOrder(meta), source)
	if err != nil {
		return nil, err
	}
	return subscriptions, nil
}

// rankOrder returns the rank keys in the order they first appear, which is
// the order Python's tomllib gave the rank dict.
func rankOrder(meta toml.MetaData) []string {
	var order []string
	for _, key := range meta.Keys() {
		if len(key) >= 2 && key[0] == "rank" && !slices.Contains(order, key[1]) {
			order = append(order, key[1])
		}
	}
	return order
}

func parse(data map[string]any, rankKeys []string, source string) (*Subscriptions, error) {
	result, err := check(data, rankKeys)
	if err != nil {
		return nil, errorf("%s: %s", source, err.Message)
	}
	return result, nil
}

func check(data map[string]any, rankKeys []string) (*Subscriptions, *Error) {
	allowed := append(FlatSections[:], "rank")
	if unknown := unknownKeys(data, allowed); len(unknown) > 0 {
		return nil, errorf("Unknown sections: %s. Use %s.", strings.Join(unknown, ", "), strings.Join(allowed, ", "))
	}
	result := &Subscriptions{}
	for _, name := range FlatSections {
		value, ok := data[name]
		if !ok {
			value = []any{}
		}
		channels, err := channelList(value, name)
		if err != nil {
			return nil, err
		}
		*result.flat(name) = channels
	}
	value, ok := data["rank"]
	if !ok {
		value = map[string]any{}
	}
	ranks, isTable := value.(map[string]any)
	if !isTable {
		return nil, errorf("rank must be a table of [[rank.<rank>]] lists.")
	}
	sortedRankKeys := slices.Sorted(slices.Values(RankKeys[:]))
	if unknown := unknownKeys(ranks, RankKeys[:]); len(unknown) > 0 {
		return nil, errorf("Unknown rank keys: %s. Use %s.", strings.Join(unknown, ", "), strings.Join(sortedRankKeys, ", "))
	}
	if _, ok := ranks["special"]; !ok {
		return nil, errorf("rank.special is missing. Ranks without their own list use it.")
	}
	// Every key in ranks appears in the document, so rankKeys covers them.
	for _, key := range rankKeys {
		value, ok := ranks[key]
		if !ok {
			continue
		}
		channels, err := channelList(value, "rank."+key)
		if err != nil {
			return nil, err
		}
		result.Rank = append(result.Rank, RankSection{Key: key, Channels: channels})
	}
	return result, nil
}

func unknownKeys(data map[string]any, allowed []string) []string {
	var unknown []string
	for key := range data {
		if !slices.Contains(allowed, key) {
			unknown = append(unknown, key)
		}
	}
	slices.Sort(unknown)
	return unknown
}

func channelList(entries any, where string) (Channels, *Error) {
	var list []any
	switch value := entries.(type) {
	case []any:
		list = value
	case []map[string]any:
		for _, entry := range value {
			list = append(list, entry)
		}
	default:
		return nil, errorf("%s must be a list of [[%s]] entries, not %s.", where, where, pythonType(entries))
	}
	channels := make(Channels, 0, len(list))
	for index, item := range list {
		name := fmt.Sprintf("%s[%d]", where, index)
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, errorf("%s must be a table with channel and ping.", name)
		}
		if unknown := unknownKeys(entry, []string{"channel", "ping"}); len(unknown) > 0 {
			return nil, errorf("%s has unknown keys: %s.", name, strings.Join(unknown, ", "))
		}
		channel, err := checkEntry(entry, name)
		if err != nil {
			return nil, err
		}
		if _, listed := channels.Get(channel.ID); listed {
			return nil, errorf("%s: channel %d is listed twice.", name, channel.ID)
		}
		channels = append(channels, channel)
	}
	return channels, nil
}

func checkEntry(entry map[string]any, name string) (Channel, *Error) {
	raw, present := entry["channel"]
	// Only a TOML integer counts. Python checked type() rather than
	// isinstance(), so a bool such as true was rejected too.
	id, ok := raw.(int64)
	if !ok || id <= 0 {
		return Channel{}, errorf("%s: channel must be a positive integer channel ID, got %s.", name, pythonRepr(raw, present))
	}
	rawPing, present := entry["ping"]
	ping, ok := rawPing.(string)
	if !ok {
		return Channel{}, errorf("%s (channel %d): ping must be a string, got %s. Use ping = \"\" for no ping.", name, id, pythonRepr(rawPing, present))
	}
	return Channel{ID: id, Ping: ping}, nil
}

// pythonType returns the Python type name tomllib gives a TOML value.
func pythonType(value any) string {
	switch v := value.(type) {
	case string:
		return "str"
	case int64:
		return "int"
	case float64:
		return "float"
	case bool:
		return "bool"
	case []any, []map[string]any:
		return "list"
	case map[string]any:
		return "dict"
	case time.Time:
		switch v.Location().String() {
		case "date-local":
			return "date"
		case "time-local":
			return "time"
		}
		return "datetime"
	}
	return fmt.Sprintf("%T", value)
}

// pythonRepr returns repr() of the value tomllib would give, or None for a
// missing key.
func pythonRepr(value any, present bool) string {
	if !present || value == nil {
		return "None"
	}
	switch v := value.(type) {
	case string:
		return pythonStringRepr(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return pythonFloatRepr(v)
	case bool:
		if v {
			return "True"
		}
		return "False"
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = pythonRepr(item, true)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []map[string]any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = pythonRepr(item, true)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		parts := make([]string, len(keys))
		for i, key := range keys {
			parts[i] = pythonStringRepr(key) + ": " + pythonRepr(v[key], true)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case time.Time:
		return pythonTimeRepr(v)
	}
	return fmt.Sprint(value)
}

// pythonStringRepr quotes s as Python's repr() does.
func pythonStringRepr(s string) string {
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var out strings.Builder
	out.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			out.WriteString(`\\`)
		case r == rune(quote):
			out.WriteByte('\\')
			out.WriteRune(r)
		case r == '\t':
			out.WriteString(`\t`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == utf8.RuneError:
			out.WriteString(`�`)
		case r == ' ' || unicode.IsPrint(r):
			out.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(&out, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&out, `\u%04x`, r)
		default:
			fmt.Fprintf(&out, `\U%08x`, r)
		}
	}
	out.WriteByte(quote)
	return out.String()
}

// pythonFloatRepr formats f as Python's repr(float) does: the shortest
// digits that round-trip, in fixed notation between 1e-4 and 1e16.
func pythonFloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, exponentText, _ := strings.Cut(sci, "e")
	exponent, _ := strconv.Atoi(exponentText)
	if exponent < -4 || exponent >= 16 {
		sign := "+"
		if exponent < 0 {
			sign = "-"
			exponent = -exponent
		}
		return fmt.Sprintf("%se%s%02d", mantissa, sign, exponent)
	}
	fixed := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(fixed, ".") {
		fixed += ".0"
	}
	return fixed
}

func pythonTimeRepr(t time.Time) string {
	clock := func(withSeconds bool) string {
		parts := []string{strconv.Itoa(t.Hour()), strconv.Itoa(t.Minute())}
		micro := t.Nanosecond() / 1000
		if t.Second() != 0 || micro != 0 || withSeconds {
			parts = append(parts, strconv.Itoa(t.Second()))
		}
		if micro != 0 {
			parts = append(parts, strconv.Itoa(micro))
		}
		return strings.Join(parts, ", ")
	}
	date := fmt.Sprintf("%d, %d, %d", t.Year(), int(t.Month()), t.Day())
	switch t.Location().String() {
	case "date-local":
		return "datetime.date(" + date + ")"
	case "time-local":
		return "datetime.time(" + clock(false) + ")"
	case "datetime-local":
		return "datetime.datetime(" + date + ", " + clock(false) + ")"
	}
	_, offset := t.Zone()
	zone := "datetime.timezone.utc"
	if offset != 0 {
		zone = fmt.Sprintf("datetime.timezone(datetime.timedelta(seconds=%d))", offset)
		if offset < 0 {
			days := (offset - 86399) / 86400
			zone = fmt.Sprintf("datetime.timezone(datetime.timedelta(days=%d, seconds=%d))", days, offset-days*86400)
		}
	}
	return "datetime.datetime(" + date + ", " + clock(false) + ", tzinfo=" + zone + ")"
}
