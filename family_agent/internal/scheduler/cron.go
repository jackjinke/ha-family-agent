package scheduler

import (
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// Cron is a parsed five-field schedule: minute, hour, day of month, month,
// and day of week. Both 0 and 7 denote Sunday.
type Cron struct {
	minute, hour, day, month, weekday uint64
	dayWildcard, weekdayWildcard      bool
}

// ParseCron accepts numeric values, inclusive ranges, wildcards, steps on
// ranges and wildcards, and comma-separated combinations of those forms.
func ParseCron(expr string) (Cron, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return Cron{}, fmt.Errorf("cron requires five fields, got %d", len(fields))
	}
	var c Cron
	for i, field := range [...]struct {
		name     string
		min, max int
		mask     *uint64
	}{
		{"minute", 0, 59, &c.minute},
		{"hour", 0, 23, &c.hour},
		{"day of month", 1, 31, &c.day},
		{"month", 1, 12, &c.month},
		{"day of week", 0, 7, &c.weekday},
	} {
		mask, err := parseCronField(fields[i], field.min, field.max)
		if err != nil {
			return Cron{}, fmt.Errorf("cron %s: %w", field.name, err)
		}
		*field.mask = mask
	}
	if c.weekday&(1<<7) != 0 {
		c.weekday |= 1
	}
	c.dayWildcard = strings.HasPrefix(fields[2], "*")
	c.weekdayWildcard = strings.HasPrefix(fields[4], "*")
	return c, nil
}

func parseCronField(field string, min, max int) (uint64, error) {
	var mask uint64
	for _, part := range strings.Split(field, ",") {
		base, stepText, hasStep := strings.Cut(part, "/")
		first, last := min, max
		step := 1
		if hasStep {
			var err error
			step, err = cronNumber(stepText)
			if err != nil || step == 0 {
				return 0, fmt.Errorf("invalid step in %q", part)
			}
		}
		if base != "*" {
			lo, hi, isRange := strings.Cut(base, "-")
			var err error
			first, err = cronNumber(lo)
			if err != nil {
				return 0, err
			}
			last = first
			if isRange {
				last, err = cronNumber(hi)
				if err != nil {
					return 0, err
				}
			} else if hasStep {
				return 0, fmt.Errorf("step in %q requires a range or wildcard", part)
			}
		}
		if first < min || first > last || last > max {
			return 0, fmt.Errorf("range %d-%d is outside %d-%d or reversed", first, last, min, max)
		}
		for n := first; ; n += step {
			mask |= uint64(1) << n
			if step > last-n {
				break
			}
		}
	}
	return mask, nil
}

func cronNumber(text string) (int, error) {
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid number %q", text)
		}
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", text)
	}
	return n, nil
}

// Next finds the first occurrence strictly after after in loc. Nonexistent
// wall minutes are skipped, while each instance of a repeated minute can fire.
func (c Cron) Next(after time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		return time.Time{}, fmt.Errorf("cron requires a household timezone")
	}
	if c.minute == 0 {
		return time.Time{}, fmt.Errorf("cron has not been parsed")
	}

	// Search each constant-offset interval in wall time. This permits calendar
	// jumps without inventing a time in a gap or losing one side of a fold.
	limit := after.UTC().AddDate(400, 0, 0) // The Gregorian calendar repeats every 400 years.
	for start := after.Add(time.Nanosecond).In(loc); start.Before(limit); {
		_, offset := start.Zone()
		_, end := start.ZoneBounds()
		if !end.IsZero() && !end.After(start) {
			// POSIX extension bounds in Go may end a leap year a day early.
			end = start.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		}
		if end.IsZero() || end.After(limit) {
			end = limit
		}
		shift := time.Duration(offset) * time.Second
		wallStart := start.UTC().Add(shift)
		minute := wallStart.Truncate(time.Minute)
		if minute.Before(wallStart) {
			minute = minute.Add(time.Minute)
		}
		if at, ok := c.nextWallMinute(minute, end.UTC().Add(shift)); ok {
			return at.Add(-shift).In(loc), nil
		}
		start = end.In(loc)
	}
	return time.Time{}, fmt.Errorf("cron has no occurrence in the next 400 years")
}

func (c Cron) nextWallMinute(t, end time.Time) (time.Time, bool) {
	for t.Before(end) {
		midnight := t.Truncate(24 * time.Hour)
		if c.month&(uint64(1)<<t.Month()) == 0 || !c.matchesDay(t) {
			t = midnight.Add(24 * time.Hour)
			continue
		}
		hour := nextCronValue(c.hour, t.Hour())
		if hour >= 24 {
			t = midnight.Add(24 * time.Hour)
			continue
		}
		if hour != t.Hour() {
			t = midnight.Add(time.Duration(hour) * time.Hour)
		}
		minute := nextCronValue(c.minute, t.Minute())
		if minute >= 60 {
			t = t.Truncate(time.Hour).Add(time.Hour)
			continue
		}
		at := t.Add(time.Duration(minute-t.Minute()) * time.Minute)
		if at.Before(end) {
			return at, true
		}
		break
	}
	return time.Time{}, false
}

func (c Cron) matchesDay(t time.Time) bool {
	day := c.day&(uint64(1)<<t.Day()) != 0
	weekday := c.weekday&(uint64(1)<<t.Weekday()) != 0
	if c.dayWildcard || c.weekdayWildcard {
		return day && weekday
	}
	// Traditional cron treats two restricted day fields as alternatives.
	return day || weekday
}

func nextCronValue(mask uint64, from int) int {
	return from + bits.TrailingZeros64(mask>>from)
}
