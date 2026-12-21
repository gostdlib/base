package background

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCronSpecNext(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	midnight := time.Date(2024, time.January, 1, 0, 0, 0, 0, ny) // Monday
	for _, tc := range []struct {
		name        string
		spec        CronSpec
		start, want time.Time
	}{
		{"zero value", CronSpec{}, midnight.Add(15 * time.Second), midnight.Add(time.Minute)},
		{"weekday only in input location", CronSpec{DayOfWeek: []time.Weekday{time.Tuesday}, Hour: []int{0}, Minute: []int{0}}, midnight, midnight.AddDate(0, 0, 1)},
		{"month and month day", CronSpec{Month: []time.Month{time.February}, DayOfMonth: []int{2}}, midnight, midnight.AddDate(0, 1, 1)},
		{"weekday before month day", CronSpec{DayOfMonth: []int{5}, DayOfWeek: []time.Weekday{time.Tuesday}}, midnight, midnight.AddDate(0, 0, 1)},
		{"month day before weekday", CronSpec{DayOfMonth: []int{5}, DayOfWeek: []time.Weekday{time.Tuesday}}, midnight.AddDate(0, 0, 2), midnight.AddDate(0, 0, 4)},
		{"nonexistent DST hour", CronSpec{Hour: []int{2}, Minute: []int{30}, Location: ny},
			time.Date(2024, time.March, 10, 5, 0, 0, 0, time.UTC), time.Date(2024, time.March, 11, 6, 30, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := tc.spec.Compile()
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Next(tc.start); !got.Equal(tc.want) || got.Location() != tc.start.Location() {
				t.Fatalf("Next(%v) = %v, want %v", tc.start, got, tc.want)
			}
		})
	}
}

func TestCronSpecInvalidFields(t *testing.T) {
	for _, tc := range []struct {
		field string
		spec  CronSpec
	}{
		{"Minute", CronSpec{Minute: []int{}}},
		{"Minute", CronSpec{Minute: []int{59, 60}}},
		{"Hour", CronSpec{Hour: []int{-1}}},
		{"DayOfMonth", CronSpec{DayOfMonth: []int{0}}},
		{"Month", CronSpec{Month: []time.Month{13}}},
		{"DayOfWeek", CronSpec{DayOfWeek: []time.Weekday{7}}},
	} {
		if s, err := tc.spec.Compile(); s != nil || err == nil || !strings.Contains(err.Error(), tc.field) {
			t.Errorf("%+v: got (%v, %v), want no schedule and an error identifying %s", tc.spec, s, err, tc.field)
		}
	}
}

func TestCronSpecCompileSnapshotsFields(t *testing.T) {
	minutes := []int{5, 15}
	s, err := (CronSpec{Minute: minutes, Location: time.UTC}).Compile()
	if err != nil {
		t.Fatal(err)
	}
	minutes[0] = 45
	start := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	if got := s.Next(start); !got.Equal(start.Add(5 * time.Minute)) {
		t.Fatalf("Next(%v) = %v, want five minutes later", start, got)
	}
	if got := fmt.Sprint(s); !strings.Contains(got, "minute=[5 15]") || !strings.Contains(got, "location=UTC") {
		t.Errorf("schedule description no longer identifies the compiled schedule: %q", got)
	}
}
