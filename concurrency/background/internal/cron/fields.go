package cron

import (
	"fmt"
	"time"
)

// NewSpecSchedule builds a minute-precision schedule without parsing text.
// Nil fields use the same wildcard masks as the standard parser.
func NewSpecSchedule(minute, hour, dayOfMonth []int, month []time.Month, dayOfWeek []time.Weekday, loc *time.Location) (*SpecSchedule, error) {
	if loc == nil {
		loc = time.Local
	}
	s := &SpecSchedule{Second: 1, Location: loc}
	var err error
	if s.Minute, err = fieldMask("Minute", minute, minutes); err != nil {
		return nil, err
	}
	if s.Hour, err = fieldMask("Hour", hour, hours); err != nil {
		return nil, err
	}
	if s.Dom, err = fieldMask("DayOfMonth", dayOfMonth, dom); err != nil {
		return nil, err
	}
	if s.Month, err = fieldMask("Month", month, months); err != nil {
		return nil, err
	}
	if s.Dow, err = fieldMask("DayOfWeek", dayOfWeek, dow); err != nil {
		return nil, err
	}
	return s, nil
}

func fieldMask[T ~int](name string, values []T, r bounds) (uint64, error) {
	if values == nil {
		return all(r), nil
	}
	if len(values) == 0 {
		return 0, fmt.Errorf("%s is empty; use nil to match any value", name)
	}
	var mask uint64
	for _, v := range values {
		if v < T(r.min) || v > T(r.max) {
			return 0, fmt.Errorf("%s value %d outside [%d, %d]", name, v, r.min, r.max)
		}
		mask |= 1 << v
	}
	return mask, nil
}
