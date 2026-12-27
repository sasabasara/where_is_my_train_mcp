// Package nyctime is the port of src/utils/time.ts: New York local time for a
// server that runs in UTC.
//
// The TypeScript used Intl.DateTimeFormat with timeZone "America/New_York".
// The strings it produced are rebuilt here from the same time zone database,
// which the binary carries itself (time/tzdata), so nothing depends on the
// zone files of the host.
package nyctime

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the alpine image has no zoneinfo

	"whereismytrain/internal/jsx"
)

// nyc is America/New_York, loaded once.
var nyc = mustLoadNewYork()

func mustLoadNewYork() *time.Location {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic("nyctime: America/New_York: " + err.Error())
	}
	return loc
}

// maxDateMs is the largest magnitude a JavaScript Date can hold (±8.64e15 ms).
const maxDateMs = 8.64e15

// ErrInvalidTime is the RangeError ("Invalid time value") that the TypeScript
// throws when a timestamp is not a valid JavaScript Date: NaN, ±Infinity or
// beyond ±8.64e15 ms.
var ErrInvalidTime = errors.New("Invalid time value")

// ErrOffsetWithSeconds is the TypeError that mtaLocalTimeToIso throws for local
// times before 1883-11-18 17:00 UTC. New York was then on local mean time
// (UTC-4:56:02) and nycOffsetMs only understands offsets of whole minutes.
var ErrOffsetWithSeconds = errors.New("nycIso is not iterable (cannot read property Symbol(Symbol.iterator))")

var weekdays = [...]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}

// NycTime is nycTime(now): hour (0-23) and weekday ("Mon" ... "Sun") in New York —
// the server runs in UTC on Railway, so the local hour and weekday of the
// process would be 4-5 hours off.
//
// The TypeScript default argument (new Date()) is the caller's env.Now().
func NycTime(now time.Time) (hour int, weekday string) {
	t := now.In(nyc)
	return t.Hour(), weekdays[t.Weekday()]
}

// ServiceContext is the result of GetServiceContext. The JSON keys and their
// order are those of the TypeScript object.
type ServiceContext struct {
	IsWeekend   bool   `json:"isWeekend"`
	TimeOfDay   string `json:"timeOfDay"`
	ServiceNote string `json:"serviceNote"`
}

// GetServiceContext is getServiceContext(now): weekday/weekend and time of day.
// Late night hours based on official MTA definition: midnight to 6:00 AM.
func GetServiceContext(now time.Time) ServiceContext {
	hour, weekday := NycTime(now)
	isWeekend := weekday == "Sat" || weekday == "Sun"

	timeOfDay := "daytime"
	switch {
	case hour >= 0 && hour < 6:
		timeOfDay = "late_night" // MTA official: midnight to 6:00 AM
	case hour >= 6 && hour < 10:
		timeOfDay = "morning_rush"
	case hour >= 10 && hour < 16:
		timeOfDay = "midday"
	case hour >= 16 && hour < 20:
		timeOfDay = "evening_rush"
	case hour >= 20:
		timeOfDay = "evening"
	}

	serviceNote := ""
	if isWeekend {
		serviceNote = "🗓️ Weekend service - some lines may have modified routes or reduced frequency"
	} else if timeOfDay == "late_night" {
		serviceNote = "🌙 Late night service (midnight-6AM) - limited trains and modified routes"
	}

	return ServiceContext{IsWeekend: isWeekend, TimeOfDay: timeOfDay, ServiceNote: serviceNote}
}

// NycIso is nycIso(ms) for a millisecond timestamp that is a valid JavaScript
// Date: New York local time with its UTC offset, e.g.
// 1791765220000 → "2026-10-11T20:33:40-04:00".
//
// It panics with ErrInvalidTime when ms is beyond ±8.64e15, where the
// TypeScript throws a RangeError. Timestamps computed from feed data are not
// guaranteed to be in range (the TypeScript multiplies a 64-bit seconds value
// by 1000); pass those to NycIsoNumber, which returns the error instead.
func NycIso(ms int64) string {
	s, err := NycIsoNumber(float64(ms))
	if err != nil {
		panic(err)
	}
	return s
}

// NycIsoNumber is nycIso(ms) for any JavaScript number. Fractions are dropped
// (new Date(1.5) is new Date(1)). The error is ErrInvalidTime for NaN,
// ±Infinity and values beyond ±8.64e15, where the TypeScript throws.
func NycIsoNumber(ms float64) (string, error) {
	if math.IsNaN(ms) || math.Abs(ms) > maxDateMs {
		return "", ErrInvalidTime
	}
	iso, _ := nycIso(int64(ms)) // int64() truncates towards zero, as TimeClip does
	return iso, nil
}

// nycIso formats a valid Date value and also returns New York's offset from
// UTC in seconds.
//
// What Intl.DateTimeFormat('en-US', { year: 'numeric', month/day/hour/minute/
// second: '2-digit', hourCycle: 'h23', timeZoneName: 'longOffset' }) gives:
//   - the year is not padded ("999", "10000"), and years before 1 are shown as
//     the year of the BC era without a sign (year 0 is "1", year -5 is "6");
//   - the hour runs 00-23;
//   - the offset is "GMT-04:00" (the "GMT" is dropped by nycIso), and
//     "GMT-04:56:02" for local mean time before 1883-11-18.
func nycIso(ms int64) (iso string, offsetSeconds int) {
	t := time.UnixMilli(ms).In(nyc)
	year, month, day := t.Date()
	hour, minute, second := t.Clock()
	_, offsetSeconds = t.Zone()
	if year <= 0 {
		year = 1 - year
	}

	b := make([]byte, 0, 32)
	b = strconv.AppendInt(b, int64(year), 10)
	b = append(b, '-')
	b = append2(b, int(month))
	b = append(b, '-')
	b = append2(b, day)
	b = append(b, 'T')
	b = append2(b, hour)
	b = append(b, ':')
	b = append2(b, minute)
	b = append(b, ':')
	b = append2(b, second)

	// p.timeZoneName === 'GMT' ? '+00:00' : p.timeZoneName.replace('GMT', '')
	off := offsetSeconds
	if off == 0 {
		return string(append(b, "+00:00"...)), offsetSeconds
	}
	if off < 0 {
		b = append(b, '-')
		off = -off
	} else {
		b = append(b, '+')
	}
	b = append2(b, off/3600)
	b = append(b, ':')
	b = append2(b, off/60%60)
	if off%60 != 0 {
		b = append(b, ':')
		b = append2(b, off%60)
	}
	return string(b), offsetSeconds
}

func append2(b []byte, n int) []byte {
	if n < 10 {
		b = append(b, '0')
	}
	return strconv.AppendInt(b, int64(n), 10)
}

// nycOffsetMs is the offset of New York from UTC at an instant, in ms (e.g. -4h
// in summer). The TypeScript reads it back from the end of the nycIso string
// with /([+-])(\d{2}):(\d{2})$/, which does not match an offset with seconds
// ("-04:56:02"): destructuring the null match throws a TypeError.
func nycOffsetMs(ms int64) (int64, error) {
	_, off := nycIso(ms)
	if off%60 != 0 {
		return 0, ErrOffsetWithSeconds
	}
	return int64(off) * 1000, nil
}

// "10/03/2026 07:20:00 PM"; seconds and the space before AM/PM are optional.
var mtaLocalTime = regexp.MustCompile(`(?i)^(\d{1,2})/(\d{1,2})/(\d{4}) (\d{1,2}):(\d{2})(?::(\d{2}))? ?(AM|PM)$`)

// MtaLocalTimeToIso is mtaLocalTimeToIso(text): the MTA's New York local time
// strings ("10/03/2026 07:20:00 PM", elevator feed) in the same ISO form as
// NycIso.
//
//   - ok is false where the TypeScript returns null: anything that is not in
//     that format. null and undefined behave like "".
//   - err is non-nil where the TypeScript throws: a local time before
//     1883-11-18 17:00 UTC (ErrOffsetWithSeconds). The tool handler that calls
//     it fails as a whole in that case.
//
// Odd inputs are kept as the TypeScript treats them (Date.UTC arithmetic):
// years 0000-0099 mean 1900-1999, and out-of-range fields roll over
// ("13/45/2026 99:99:99 PM" is 2027-02-14T16:40:39-05:00).
func MtaLocalTimeToIso(text string) (iso string, ok bool, err error) {
	m := mtaLocalTime.FindStringSubmatch(jsx.Trim(text))
	if m == nil {
		return "", false, nil
	}
	num := func(s string) int { n, _ := strconv.Atoi(s); return n }
	month, day, year := num(m[1]), num(m[2]), num(m[3])
	hour12, minute, second := num(m[4]), num(m[5]), 0
	if m[6] != "" {
		second = num(m[6])
	}
	hour := hour12 % 12
	if strings.ToUpper(m[7]) == "PM" {
		hour += 12
	}
	// Date.UTC: a year from 0 to 99 is 1900 + year
	if year <= 99 {
		year += 1900
	}
	asUtc := time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC).UnixMilli()

	// Shift by New York's offset, re-checking it at the result in case DST changes in between
	offset, err := nycOffsetMs(asUtc)
	if err != nil {
		return "", false, err
	}
	guess := asUtc - offset
	offset, err = nycOffsetMs(guess)
	if err != nil {
		return "", false, err
	}
	iso, _ = nycIso(asUtc - offset)
	return iso, true, nil
}
