package cron

import (
	"math/bits"
	"time"
)

// SpecSchedule specifies a duty cycle (to the second granularity), based on a
// traditional crontab specification. It is computed initially and stored as bit sets.
type SpecSchedule struct {
	Second, Minute, Hour, Dom, Month, Dow uint64

	// Override location for this schedule.
	Location *time.Location
}

// bounds provides a range of acceptable values (plus a map of name to value).
type bounds struct {
	min, max uint
	names    map[string]uint
}

// The bounds for each field.
var (
	seconds = bounds{0, 59, nil}
	minutes = bounds{0, 59, nil}
	hours   = bounds{0, 23, nil}
	dom     = bounds{1, 31, nil}
	months  = bounds{1, 12, map[string]uint{
		"jan": 1,
		"feb": 2,
		"mar": 3,
		"apr": 4,
		"may": 5,
		"jun": 6,
		"jul": 7,
		"aug": 8,
		"sep": 9,
		"oct": 10,
		"nov": 11,
		"dec": 12,
	}}
	dow = bounds{0, 6, map[string]uint{
		"sun": 0,
		"mon": 1,
		"tue": 2,
		"wed": 3,
		"thu": 4,
		"fri": 5,
		"sat": 6,
	}}
)

const (
	// Set the top bit if a star was included in the expression.
	starBit = 1 << 63
)

// Next returns the next time this schedule is activated, greater than the given
// time.  If no time can be found to satisfy the schedule, return the zero time.
func (s *SpecSchedule) Next(t time.Time) time.Time {
	origLocation := t.Location()
	if s.Location != time.Local {
		t = t.In(s.Location)
	}
	t = t.Truncate(time.Second).Add(time.Second)

	// Bound impossible dates (such as February 30) by a full Gregorian cycle.
	for limit := t.Year() + 400; t.Year() <= limit; {
		step := s.wallStep(t)
		if step == 0 {
			return t.In(origLocation)
		}
		next := t.Add(step)
		// A gap or fold can change any local field. Resume at the transition
		// rather than stepping past a possible match under the new offset.
		if _, end := t.ZoneBounds(); end.After(t) && end.Before(next) {
			next = end
		}
		t = next
	}
	return time.Time{}
}

// wallStep returns zero for a match, or the time to the next candidate
// assuming the UTC offset stays constant.
func (s *SpecSchedule) wallStep(t time.Time) time.Duration {
	y, month, day := t.Date()
	h, m, sec := t.Clock()
	sinceMinute := time.Duration(sec) * time.Second
	sinceHour := time.Duration(m)*time.Minute + sinceMinute
	sinceMidnight := time.Duration(h)*time.Hour + sinceHour

	if s.Month&(1<<month) == 0 {
		days := time.Date(y, month+1, 0, 0, 0, 0, 0, time.UTC).Day() - day + 1
		return time.Duration(days)*24*time.Hour - sinceMidnight
	}
	if !dayMatches(s, t) {
		return 24*time.Hour - sinceMidnight
	}
	if n := fieldStep(s.Hour, h, 24); n > 0 {
		return time.Duration(n)*time.Hour - sinceHour
	}
	if n := fieldStep(s.Minute, m, 60); n > 0 {
		return time.Duration(n)*time.Minute - sinceMinute
	}
	return time.Duration(fieldStep(s.Second, sec, 60)) * time.Second
}

// fieldStep stops at the next allowed value or the field's rollover,
// whichever comes first, so that more significant fields are rechecked.
func fieldStep(mask uint64, value, limit int) int {
	return min(bits.TrailingZeros64(mask>>value), limit-value)
}

// dayMatches returns true if the schedule's day-of-week and day-of-month
// restrictions are satisfied by the given time.
func dayMatches(s *SpecSchedule, t time.Time) bool {
	var (
		domMatch bool = 1<<uint(t.Day())&s.Dom > 0
		dowMatch bool = 1<<uint(t.Weekday())&s.Dow > 0
	)
	if s.Dom&starBit > 0 || s.Dow&starBit > 0 {
		return domMatch && dowMatch
	}
	return domMatch || dowMatch
}
