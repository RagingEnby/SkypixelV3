package minecraft

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"
)

// Status is a server's answer to a status request.
type Status struct {
	// Raw is the whole status JSON as the server sent it. Use it for fields
	// that Status does not model.
	Raw     json.RawMessage
	Version Version
	Players Players
	MOTD    MOTD
	// EnforcesSecureChat is nil when the server did not say.
	EnforcesSecureChat *bool
	// Icon is the server icon as a data URL, or nil when there is none.
	Icon *string
	// Latency is the time between the status request and the answer.
	Latency time.Duration
}

// Description returns the MOTD as legacy text with section-sign codes.
func (s *Status) Description() string { return s.MOTD.Minecraft() }

// LatencyMS returns the latency in milliseconds, the unit mcstatus used.
func (s *Status) LatencyMS() float64 {
	return float64(s.Latency) / float64(time.Millisecond)
}

// Version is the server's version. mcstatus kept these fields as sent, of any
// JSON type. Here a value of the wrong type reads as "" or 0, and Status.Raw
// holds it as sent. The same applies to Players and Player.
type Version struct {
	// Name is the version name, such as "1.21.4".
	Name string
	// Protocol is the protocol number, such as 769.
	Protocol int64
}

// Players is the server's player count.
type Players struct {
	Online int64
	Max    int64
	// Sample is the list shown when hovering over the player count. It is nil
	// when the server did not send one.
	Sample []Player
}

// Player is one entry of the player sample.
type Player struct {
	Name string
	ID   string
}

// MalformedStatusError says that the server answered with JSON whose shape
// mcstatus could not read, such as a description that is a number. Python
// raised TypeError or ValueError here, so GetStatus does not retry it and the
// MOTD tracker does not fall back to the API for it.
type MalformedStatusError struct {
	Message string
}

func (e *MalformedStatusError) Error() string { return e.Message }

func malformed(format string, args ...any) *MalformedStatusError {
	return &MalformedStatusError{Message: fmt.Sprintf(format, args...)}
}

var (
	errInvalidPacket = errors.New("received an invalid status response packet")
	errInvalidJSON   = errors.New("received invalid JSON")
	errInvalidStatus = errors.New("received an invalid status response")
)

// parseStatusPacket reads a status response packet. Protocol errors are plain
// errors, which the caller reports as a failed lookup. A MalformedStatusError
// is returned as is.
func parseStatusPacket(body []byte, latency time.Duration) (*Status, error) {
	packet := &packetReader{data: body}
	id, err := readVarInt(packet)
	if err != nil {
		return nil, err
	}
	if id != int32(packetStatus) {
		return nil, errInvalidPacket
	}
	payload, err := packet.readString()
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(payload) {
		return nil, errInvalidJSON
	}
	if chars := utf8.RuneCount(payload); chars > maxStringChars {
		return nil, fmt.Errorf("a string holds at most %d characters, got %d", maxStringChars, chars)
	}
	return parseStatus(payload, latency)
}

// parseStatus builds a Status from the status JSON.
func parseStatus(payload []byte, latency time.Duration) (*Status, error) {
	if !json.Valid(payload) {
		return nil, errInvalidJSON
	}
	root, err := parseJSONValue(payload)
	if err != nil {
		return nil, errInvalidJSON
	}
	if root.kind != jsonObject {
		return nil, malformed("the status response is not a JSON object")
	}
	// The top-level raw values give the description exactly as it was sent.
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &rawFields); err != nil {
		return nil, errInvalidJSON
	}

	players, err := parsePlayers(root)
	if err != nil {
		return nil, err
	}
	version, err := parseVersion(root)
	if err != nil {
		return nil, err
	}
	motd, err := parseMOTD(rawFields["description"])
	if err != nil {
		return nil, err
	}
	status := &Status{
		Raw:     json.RawMessage(payload),
		Version: version,
		Players: players,
		MOTD:    motd,
		Latency: latency,
	}
	if secure, ok := root.get("enforcesSecureChat"); ok && secure.kind == jsonBool {
		status.EnforcesSecureChat = &secure.boolean
	}
	if icon, ok := root.get("favicon"); ok && icon.kind == jsonString {
		status.Icon = &icon.text
	}
	return status, nil
}

func parsePlayers(root jsonValue) (Players, error) {
	raw, ok := root.get("players")
	if !ok {
		return Players{}, errInvalidStatus
	}
	if raw.kind != jsonObject {
		return Players{}, malformed("the status players field is not an object")
	}
	var players Players
	if sample, ok := raw.present("sample"); ok {
		if sample.kind != jsonArray {
			return Players{}, malformed("the status player sample is not a list")
		}
		players.Sample = make([]Player, 0, len(sample.items))
		for _, entry := range sample.items {
			if entry.kind != jsonObject {
				return Players{}, malformed("a status player sample entry is not an object")
			}
			name, err := requiredString(entry, "name")
			if err != nil {
				return Players{}, err
			}
			id, err := requiredString(entry, "id")
			if err != nil {
				return Players{}, err
			}
			players.Sample = append(players.Sample, Player{Name: name, ID: id})
		}
	}
	var err error
	if players.Online, err = requiredInt(raw, "online"); err != nil {
		return Players{}, err
	}
	if players.Max, err = requiredInt(raw, "max"); err != nil {
		return Players{}, err
	}
	return players, nil
}

func parseVersion(root jsonValue) (Version, error) {
	raw, ok := root.get("version")
	if !ok {
		return Version{}, errInvalidStatus
	}
	if raw.kind != jsonObject {
		return Version{}, malformed("the status version field is not an object")
	}
	name, err := requiredString(raw, "name")
	if err != nil {
		return Version{}, err
	}
	protocol, err := requiredInt(raw, "protocol")
	if err != nil {
		return Version{}, err
	}
	return Version{Name: name, Protocol: protocol}, nil
}

// requiredString returns the string under key. A missing key is an invalid
// status response, which mcstatus raised as OSError. mcstatus did not check
// the type, so a value of another type gives "" and no error. Read Raw for
// the value as sent.
func requiredString(object jsonValue, key string) (string, error) {
	value, ok := object.get(key)
	if !ok {
		return "", fmt.Errorf("%w: %q is missing", errInvalidStatus, key)
	}
	if value.kind != jsonString {
		return "", nil
	}
	return value.text, nil
}

// requiredInt returns the whole number under key. Like requiredString, only
// a missing key is an error, and a value that is not a whole number gives 0.
func requiredInt(object jsonValue, key string) (int64, error) {
	value, ok := object.get(key)
	if !ok {
		return 0, fmt.Errorf("%w: %q is missing", errInvalidStatus, key)
	}
	if value.kind != jsonNumber {
		return 0, nil
	}
	number, err := strconv.ParseInt(value.text, 10, 64)
	if err != nil {
		return 0, nil
	}
	return number, nil
}
