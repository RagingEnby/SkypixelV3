package format

import (
	"regexp"
	"strings"
	"sync"
	"time"

	// The Hypixel time zone must load on a host without a zone database.
	_ "time/tzdata"
)

// HypixelTimezone is the zone of the creation times that old items carry as
// text. Hypixel's server time is US Eastern.
const HypixelTimezone string = "America/New_York"

var hypixelLocation = sync.OnceValues(func() (*time.Location, error) {
	return time.LoadLocation(HypixelTimezone)
})

// TimestampError is the error for text that is not a timestamp. Message is
// the message of the Python ValueError.
type TimestampError struct{ Message string }

func (e *TimestampError) Error() string { return e.Message }

// The two patterns are the ones Python's strptime builds for the formats
// "%m/%d/%y %I:%M %p" and "%d/%m/%y %H:%M". Python matches a prefix and then
// rejects leftover text, so the patterns are not anchored at the end.
var (
	usDatePattern = regexp.MustCompile(
		`^(1[0-2]|0[1-9]|[1-9])/(3[0-1]|[1-2]\p{Nd}|0[1-9]|[1-9]| [1-9])/(\p{Nd}\p{Nd})` +
			`[` + pySpaceClass + `]+(1[0-2]|0[1-9]|[1-9]| [1-9]):([0-5]\p{Nd}|\p{Nd})` +
			`[` + pySpaceClass + `]+((?i:am|pm))`,
	)
	dayFirstPattern = regexp.MustCompile(
		`^(3[0-1]|[1-2]\p{Nd}|0[1-9]|[1-9]| [1-9])/(1[0-2]|0[1-9]|[1-9])/(\p{Nd}\p{Nd})` +
			`[` + pySpaceClass + `]+(2[0-3]|[0-1]\p{Nd}|\p{Nd}| \p{Nd}):([0-5]\p{Nd}|\p{Nd})`,
	)
)

// TimestampToUnix reads an item creation time. The text is a number, a number
// with Java's L suffix, or a date in Hypixel's server time. A number is
// returned as is, in whatever unit it has. A date becomes Unix seconds.
func TimestampToUnix(text string) (int64, error) {
	if strings.Contains(text, "L") {
		value, err := ParsePyInt(strings.ReplaceAll(text, "L", ""))
		if err != nil {
			return 0, &TimestampError{Message: err.Error()}
		}
		return value, nil
	}
	if value, err := ParsePyInt(text); err == nil {
		return value, nil
	}
	if groups := fullMatch(usDatePattern, text); groups != nil {
		hour := mustInt(groups[4])
		if strings.EqualFold(groups[6], "am") {
			// 12 AM is midnight.
			if hour == 12 {
				hour = 0
			}
		} else if hour != 12 {
			hour += 12
		}
		if unix, ok := easternUnix(mustInt(groups[3]), mustInt(groups[1]), mustInt(groups[2]), hour, mustInt(groups[5])); ok {
			return unix, nil
		}
	}
	if groups := fullMatch(dayFirstPattern, text); groups != nil {
		if unix, ok := easternUnix(mustInt(groups[3]), mustInt(groups[2]), mustInt(groups[1]), mustInt(groups[4]), mustInt(groups[5])); ok {
			return unix, nil
		}
	}
	return 0, &TimestampError{Message: "Invalid timestamp: " + text}
}

// fullMatch returns the groups of a match that covers all of text, or nil.
func fullMatch(pattern *regexp.Regexp, text string) []string {
	groups := pattern.FindStringSubmatch(text)
	if groups == nil || len(groups[0]) != len(text) {
		return nil
	}
	return groups
}

// mustInt converts digits that a date pattern matched. The patterns only
// match one or two digits with an optional leading space, so this cannot fail.
func mustInt(digits string) int {
	value, _ := ParsePyInt(digits)
	return int(value)
}

// easternUnix returns the Unix time of a wall clock time in Hypixel's zone.
// year is the two-digit year. It reports false for a day the month does not
// have.
func easternUnix(year, month, day, hour, minute int) (int64, bool) {
	// The Open Group rule for %y: 00 to 68 is 20xx and 69 to 99 is 19xx.
	if year <= 68 {
		year += 2000
	} else {
		year += 1900
	}
	if day > daysIn(year, month) {
		return 0, false
	}
	location, err := hypixelLocation()
	if err != nil {
		return 0, false
	}
	wall := time.Date(year, time.Month(month), day, hour, minute, 0, 0, time.UTC).Unix()
	const day24 int64 = 24 * 60 * 60
	earlier := time.Unix(wall-day24, 0).In(location)
	_, before := earlier.Zone()
	_, after := time.Unix(wall+day24, 0).In(location).Zone()
	if before == after {
		return wall - int64(before), true
	}
	// The clock changes within a day of this time. Python's zoneinfo, with its
	// default fold of 0, keeps the old offset until the wall clock passes the
	// change under both offsets. So an hour the clock repeats is the first of
	// the two, and an hour the clock skips is read with the old offset.
	_, change := earlier.ZoneBounds()
	if wall >= change.Unix()+int64(max(before, after)) {
		return wall - int64(after), true
	}
	return wall - int64(before), true
}

func daysIn(year, month int) int {
	switch month {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	}
	return 31
}

// NormalizeTimestamp returns a timestamp in seconds. A value of at least
// 100,000,000,000 in size is taken as milliseconds.
func NormalizeTimestamp(timestamp int64) int64 {
	if timestamp > -100_000_000_000 && timestamp < 100_000_000_000 {
		return timestamp
	}
	// Python's // rounds toward negative infinity.
	quotient := timestamp / 1000
	if timestamp%1000 < 0 {
		quotient--
	}
	return quotient
}

// NormalizeTimestampText reads a timestamp with TimestampToUnix and returns
// it in seconds.
func NormalizeTimestampText(text string) (int64, error) {
	timestamp, err := TimestampToUnix(text)
	if err != nil {
		return 0, err
	}
	return NormalizeTimestamp(timestamp), nil
}
