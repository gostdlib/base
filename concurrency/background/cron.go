package background

import (
	"fmt"
	"time"

	"github.com/gostdlib/base/concurrency/background/internal/cron"
)

// CronSpec describes a calendar schedule with minute precision. A nil slice matches any value; a non-nil empty slice is
// invalid. If both DayOfMonth and DayOfWeek are set, either may match. The zero value fires every minute at second zero.
type CronSpec struct {
	// Minute selects the minutes within each hour when the task can run, from 0 through 59.
	Minute []int
	// Hour selects the hours of the day when the task can run, from 0 (midnight) through 23.
	Hour []int
	// DayOfMonth selects calendar days by number, from 1 through 31. A day absent from a month does not match.
	DayOfMonth []int
	// Month selects the months when the task can run, from time.January through time.December.
	Month []time.Month
	// DayOfWeek selects calendar days by weekday, from time.Sunday through time.Saturday.
	DayOfWeek []time.Weekday
	// Location sets the time zone for matching calendar fields. Nil or time.Local uses the location of the time passed to Next.
	Location *time.Location
}

// Compile validates the fields and builds a schedule independent of their slices.
func (s CronSpec) Compile() (Schedule, error) {
	c, err := cron.NewSpecSchedule(s.Minute, s.Hour, s.DayOfMonth, s.Month, s.DayOfWeek, s.Location)
	if err != nil {
		return nil, fmt.Errorf("background: CronSpec: %w", err)
	}
	name := fmt.Sprintf("minute=%s hour=%s dayOfMonth=%s month=%s dayOfWeek=%s",
		describeField(s.Minute), describeField(s.Hour), describeField(s.DayOfMonth), describeField(s.Month), describeField(s.DayOfWeek))
	if s.Location != nil {
		name += " location=" + s.Location.String()
	}
	return namedSchedule{c, name}, nil
}

func describeField[T ~int](values []T) string {
	if values == nil {
		return "*"
	}
	return fmt.Sprint(values)
}
