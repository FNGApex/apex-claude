package scheduler

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronSpec is a parsed 5-field cron expression; each field is a bit set of allowed values.
type CronSpec struct {
	minute, hour, dom, month, dow uint64
	hourStar, domStar, dowStar    bool
}

// ParseCron parses "minute hour day-of-month month day-of-week". Day of week 0 and 7 are both Sunday.
func ParseCron(expr string) (*CronSpec, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron %q: want 5 fields, got %d", expr, len(fields))
	}
	bounds := [5]struct{ min, max int }{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	var bits [5]uint64
	for i, field := range fields {
		set, err := parseField(field, bounds[i].min, bounds[i].max)
		if err != nil {
			return nil, fmt.Errorf("cron %q: field %d: %w", expr, i+1, err)
		}
		bits[i] = set
	}
	if bits[4]&(1<<7) != 0 {
		bits[4] = bits[4]&^(1<<7) | 1
	}
	return &CronSpec{
		minute: bits[0], hour: bits[1], dom: bits[2], month: bits[3], dow: bits[4],
		hourStar: strings.HasPrefix(fields[1], "*"),
		domStar:  strings.HasPrefix(fields[2], "*"),
		dowStar:  strings.HasPrefix(fields[4], "*"),
	}, nil
}

func parseField(field string, min, max int) (uint64, error) {
	var set uint64
	for part := range strings.SplitSeq(field, ",") {
		span, stepText, stepped := strings.Cut(part, "/")
		lo, hi, step := min, max, 1
		var err error
		if stepped {
			if step, err = parseNumber(stepText, 1, max); err != nil {
				return 0, fmt.Errorf("step: %w", err)
			}
		}
		if span != "*" {
			first, last, ranged := strings.Cut(span, "-")
			if stepped && !ranged {
				return 0, fmt.Errorf("%q: a step needs * or a range", part)
			}
			if lo, err = parseNumber(first, min, max); err != nil {
				return 0, err
			}
			hi = lo
			if ranged {
				if hi, err = parseNumber(last, min, max); err != nil {
					return 0, err
				}
			}
			if hi < lo {
				return 0, fmt.Errorf("%q: range is reversed", part)
			}
		}
		for v := lo; v <= hi; v += step {
			set |= 1 << v
		}
	}
	return set, nil
}

func parseNumber(s string, min, max int) (int, error) {
	n, err := strconv.ParseUint(s, 10, 8)
	if err != nil || int(n) < min || int(n) > max {
		return 0, fmt.Errorf("%q is not a number in %d-%d", s, min, max)
	}
	return int(n), nil
}

// matchesDay follows Vixie cron: when both day fields are restricted, either one matching is enough.
func (c *CronSpec) matchesDay(t time.Time) bool {
	dom := c.dom&(1<<t.Day()) != 0
	dow := c.dow&(1<<int(t.Weekday())) != 0
	if c.domStar || c.dowStar {
		return dom && dow
	}
	return dom || dow
}

// Next returns the first matching minute strictly after after, in after's location.
// shortcut: a time skipped by a DST spring-forward does not fire that day; add catch-up if users need it.
func (c *CronSpec) Next(after time.Time) (time.Time, error) {
	loc := after.Location()
	limit := after.AddDate(4, 0, 0)
	t := after.Add(time.Minute - time.Duration(after.Second())*time.Second - time.Duration(after.Nanosecond()))
	for !t.After(limit) {
		year, month, day := t.Date()
		var next time.Time
		switch {
		case c.month&(1<<int(month)) == 0:
			next = time.Date(year, month+1, 1, 0, 0, 0, 0, loc)
		case !c.matchesDay(t):
			next = time.Date(year, month, day+1, 0, 0, 0, 0, loc)
		case c.hour&(1<<t.Hour()) == 0:
			next = t.Add(time.Duration(60-t.Minute()) * time.Minute)
		case c.minute&(1<<t.Minute()) == 0 || (!c.hourStar && repeatedWallTime(t)):
			next = t.Add(time.Minute)
		default:
			return t, nil
		}
		// A midnight that DST removed can normalize backwards; never let the search stall.
		if !next.After(t) {
			next = t.Add(time.Hour)
		}
		t = next
	}
	return time.Time{}, errors.New("cron expression has no matching time within 4 years")
}

// repeatedWallTime reports the second pass through a DST fall-back hour, so fixed-hour jobs run once.
func repeatedWallTime(t time.Time) bool {
	prev := t.Add(-time.Hour)
	return prev.Hour() == t.Hour() && prev.Day() == t.Day()
}
