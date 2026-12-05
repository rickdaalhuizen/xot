package sched

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type fieldRange struct {
	name     string
	min, max int
}

var fieldRanges = [5]fieldRange{
	{"minute", 0, 59},
	{"hour", 0, 23},
	{"day of month", 1, 31},
	{"month", 1, 12},
	{"day of week", 0, 6},
}

type field struct {
	bits       uint64
	restricted bool
}

func (f field) matches(v int) bool {
	return f.bits>>v&1 == 1
}

type Spec struct {
	minute, hour, dom, month, dow field
}

const searchYears = 8

// Real DST shifts are at most 2h, so backing off 3h lands before any local midnight or month start.
const skipMargin = 3 * time.Hour

func Parse(expr string) (Spec, error) {
	texts := strings.FieldsFunc(expr, func(r rune) bool { return r == ' ' || r == '\t' })
	if len(texts) != 5 {
		return Spec{}, fmt.Errorf("sched: want 5 fields, got %d in %q", len(texts), expr)
	}
	var parsed [5]field
	for i, text := range texts {
		f, err := parseField(text, fieldRanges[i])
		if err != nil {
			return Spec{}, err
		}
		parsed[i] = f
	}
	return Spec{
		minute: parsed[0],
		hour:   parsed[1],
		dom:    parsed[2],
		month:  parsed[3],
		dow:    parsed[4],
	}, nil
}

func parseField(text string, r fieldRange) (field, error) {
	f := field{restricted: text != "*"}
	for _, item := range strings.Split(text, ",") {
		bits, err := parseItem(item, r)
		if err != nil {
			return field{}, fmt.Errorf("sched: %s field %q: %w", r.name, text, err)
		}
		f.bits |= bits
	}
	return f, nil
}

func parseItem(item string, r fieldRange) (uint64, error) {
	span, stepText, hasStep := strings.Cut(item, "/")
	step := 1
	if hasStep {
		n, ok := parseNumber(stepText)
		if !ok || n == 0 {
			return 0, fmt.Errorf("step %q must be a positive integer", stepText)
		}
		step = n
	}

	lo, hi := r.min, r.max
	if span != "*" {
		first, second, isRange := strings.Cut(span, "-")
		a, ok := parseNumber(first)
		if !ok {
			return 0, fmt.Errorf("%q is not a number", span)
		}
		lo, hi = a, a
		if isRange {
			b, ok := parseNumber(second)
			if !ok {
				return 0, fmt.Errorf("%q is not a range", span)
			}
			lo, hi = a, b
		} else if hasStep {
			return 0, fmt.Errorf("step in %q needs * or a range", item)
		}
	}
	if lo < r.min || hi > r.max || lo > hi {
		return 0, fmt.Errorf("%q is outside %d-%d or reversed", span, r.min, r.max)
	}

	var bits uint64
	for v := lo; v <= hi; v += step {
		bits |= 1 << v
	}
	return bits, nil
}

func parseNumber(s string) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func (s Spec) Next(after time.Time, zone *time.Location) (time.Time, bool) {
	limit := after.AddDate(searchYears, 0, 0)
	t := after.Truncate(time.Minute).Add(time.Minute)
	for t.Before(limit) {
		l := t.In(zone)
		switch {
		case !s.month.matches(int(l.Month())):
			t = skipTo(t, time.Date(l.Year(), l.Month()+1, 1, 0, 0, 0, 0, zone))
		case !s.dayMatches(l):
			t = skipTo(t, time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, zone))
		case !s.hour.matches(l.Hour()):
			t = t.Add(time.Duration(60-l.Minute()) * time.Minute)
		case !s.minute.matches(l.Minute()):
			t = t.Add(time.Minute)
		default:
			return l, true
		}
	}
	return time.Time{}, false
}

func (s Spec) dayMatches(l time.Time) bool {
	domHit := s.dom.matches(l.Day())
	dowHit := s.dow.matches(int(l.Weekday()))
	if s.dom.restricted && s.dow.restricted {
		return domHit || dowHit
	}
	return domHit && dowHit
}

// skipTo returns an instant at or before target that is after t, and no later than target,
// so no instant between t and the result can match a unit that already failed at t.
func skipTo(t, target time.Time) time.Time {
	if early := target.Add(-skipMargin); early.After(t) {
		return early
	}
	if hour := t.Add(time.Hour); hour.Before(target) {
		return hour
	}
	return target
}
