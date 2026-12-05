package sched_test

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/sched"
)

func mustLoadZone(t *testing.T, name string) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

func mustParse(t *testing.T, expr string) sched.Spec {
	t.Helper()
	spec, err := sched.Parse(expr)
	if err != nil {
		t.Fatalf("Parse(%q): %v", expr, err)
	}
	return spec
}

func nextAt(t *testing.T, expr string, after time.Time, zone *time.Location) time.Time {
	t.Helper()
	next, ok := mustParse(t, expr).Next(after, zone)
	if !ok {
		t.Fatalf("Next(%q, %s) found nothing", expr, after)
	}
	return next
}

func TestNextSkipsAWallClockTimeInsideTheSpringGap(t *testing.T) {
	ams := mustLoadZone(t, "Europe/Amsterdam")
	after := time.Date(2027, 3, 27, 12, 0, 0, 0, ams)

	got := nextAt(t, "30 2 * * *", after, ams)

	want := time.Date(2027, 3, 29, 2, 30, 0, 0, ams)
	if !got.Equal(want) {
		t.Fatalf("got %s, want %s", got, want)
	}
	if got.Location().String() != "Europe/Amsterdam" {
		t.Fatalf("location %s, want Europe/Amsterdam", got.Location())
	}
}

func TestNextSkipsAWallClockTimeInsideTheNewYorkSpringGap(t *testing.T) {
	ny := mustLoadZone(t, "America/New_York")
	after := time.Date(2027, 3, 13, 12, 0, 0, 0, ny)

	got := nextAt(t, "30 2 * * *", after, ny)

	want := time.Date(2027, 3, 15, 2, 30, 0, 0, ny)
	if !got.Equal(want) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestNextReturnsBothInstantsOfARepeatedWallClockTime(t *testing.T) {
	ams := mustLoadZone(t, "Europe/Amsterdam")
	after := time.Date(2027, 10, 30, 12, 0, 0, 0, ams)

	first := nextAt(t, "30 2 * * *", after, ams)
	wantFirst := time.Date(2027, 10, 31, 0, 30, 0, 0, time.UTC)
	if !first.Equal(wantFirst) {
		t.Fatalf("first fire %s, want %s (02:30 CEST)", first, wantFirst)
	}

	second := nextAt(t, "30 2 * * *", first, ams)
	wantSecond := time.Date(2027, 10, 31, 1, 30, 0, 0, time.UTC)
	if !second.Equal(wantSecond) {
		t.Fatalf("second fire %s, want %s (02:30 CET)", second, wantSecond)
	}
}

func TestNextReturnsBothInstantsOfARepeatedNewYorkWallClockTime(t *testing.T) {
	ny := mustLoadZone(t, "America/New_York")
	after := time.Date(2027, 11, 6, 12, 0, 0, 0, ny)

	first := nextAt(t, "30 1 * * *", after, ny)
	wantFirst := time.Date(2027, 11, 7, 5, 30, 0, 0, time.UTC)
	if !first.Equal(wantFirst) {
		t.Fatalf("first fire %s, want %s (01:30 EDT)", first, wantFirst)
	}

	second := nextAt(t, "30 1 * * *", first, ny)
	wantSecond := time.Date(2027, 11, 7, 6, 30, 0, 0, time.UTC)
	if !second.Equal(wantSecond) {
		t.Fatalf("second fire %s, want %s (01:30 EST)", second, wantSecond)
	}
}

func TestNextFindsTheNextLeapDay(t *testing.T) {
	cases := []struct {
		after, want time.Time
	}{
		{time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)},
		{time.Date(2096, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2104, 2, 29, 0, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got := nextAt(t, "0 0 29 2 *", c.after, time.UTC)
		if !got.Equal(c.want) {
			t.Fatalf("after %s: got %s, want %s", c.after, got, c.want)
		}
	}
}

func TestNextNeverFiresOnFebruary31(t *testing.T) {
	spec := mustParse(t, "0 0 31 2 *")

	if got, ok := spec.Next(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC); ok {
		t.Fatalf("got %s, want no match", got)
	}
}

func TestNextMatchesEitherDayFieldWhenBothAreRestricted(t *testing.T) {
	after := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	first := nextAt(t, "0 0 13 * 5", after, time.UTC)
	if want := time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC); !first.Equal(want) {
		t.Fatalf("got %s, want %s (Friday)", first, want)
	}
	second := nextAt(t, "0 0 13 * 5", first, time.UTC)
	if want := time.Date(2027, 1, 13, 0, 0, 0, 0, time.UTC); !second.Equal(want) {
		t.Fatalf("got %s, want %s (the 13th)", second, want)
	}
}

func TestNextUsesOnlyDayOfWeekWhenDayOfMonthIsStar(t *testing.T) {
	after := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	got := nextAt(t, "0 0 * * 1", after, time.UTC)
	if want := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("got %s, want %s (Monday)", got, want)
	}
}

func TestNextTreatsAStepOnStarAsADayRestriction(t *testing.T) {
	after := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	got := nextAt(t, "0 0 */2 * 1", after, time.UTC)
	if want := time.Date(2027, 1, 3, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("got %s, want %s (odd day, the Monday is later)", got, want)
	}
}

func TestNextAcceptsListsRangesStepsAndTabs(t *testing.T) {
	cases := []struct {
		expr  string
		after time.Time
		want  time.Time
	}{
		{"*/15 * * * *", time.Date(2027, 1, 1, 10, 7, 0, 0, time.UTC), time.Date(2027, 1, 1, 10, 15, 0, 0, time.UTC)},
		{"10-40/10 * * * *", time.Date(2027, 1, 1, 10, 40, 0, 0, time.UTC), time.Date(2027, 1, 1, 11, 10, 0, 0, time.UTC)},
		{"0,30 9 * * *", time.Date(2027, 1, 1, 9, 30, 0, 0, time.UTC), time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)},
		{"5 */6 * * *", time.Date(2027, 1, 1, 5, 5, 0, 0, time.UTC), time.Date(2027, 1, 1, 6, 5, 0, 0, time.UTC)},
		{"0\t9 * * *", time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got := nextAt(t, c.expr, c.after, time.UTC)
		if !got.Equal(c.want) {
			t.Fatalf("%q after %s: got %s, want %s", c.expr, c.after, got, c.want)
		}
	}
}

func TestParseRejectsMalformedExpressions(t *testing.T) {
	cases := []struct {
		expr  string
		field string
	}{
		{"0 0 * *", "fields"},
		{"0 0 * * * *", "fields"},
		{"", "fields"},
		{"@daily", "fields"},
		{"60 * * * *", "minute"},
		{"-5 * * * *", "minute"},
		{"a * * * *", "minute"},
		{"0,,5 * * * *", "minute"},
		{"0, * * * *", "minute"},
		{"30-10 * * * *", "minute"},
		{"*/0 * * * *", "minute"},
		{"5/2 * * * *", "minute"},
		{"1-5/0 * * * *", "minute"},
		{"*/-1 * * * *", "minute"},
		{"1-2-3 * * * *", "minute"},
		{"* 24 * * *", "hour"},
		{"* * 0 * *", "day of month"},
		{"* * 32 * *", "day of month"},
		{"0 0 ? * *", "day of month"},
		{"0 0 L * *", "day of month"},
		{"0 0 15W * *", "day of month"},
		{"* * * 0 *", "month"},
		{"* * * 13 *", "month"},
		{"* * * JAN *", "month"},
		{"* * * * 7", "day of week"},
		{"* * * * 0-7", "day of week"},
		{"* * * * MON", "day of week"},
		{"* * * * 5#2", "day of week"},
		{"0 0 * * 1-", "day of week"},
	}
	for _, c := range cases {
		_, err := sched.Parse(c.expr)
		if err == nil {
			t.Fatalf("Parse(%q) accepted, want error naming %q", c.expr, c.field)
		}
		if !strings.Contains(err.Error(), c.field) {
			t.Fatalf("Parse(%q) error %q does not name %q", c.expr, err, c.field)
		}
	}
}

type cronCase struct {
	expr                         string
	minutes                      [60]bool
	hours                        [24]bool
	doms                         [32]bool
	dows                         [7]bool
	domRestricted, dowRestricted bool
}

func fill(allowed []bool, lo, hi int) {
	for v := lo; v <= hi; v++ {
		allowed[v] = true
	}
}

// randomField draws a field text; `max` is the field's largest value, which a step form spans.
func randomField(r *rand.Rand, lo, hi, max int, allowed []bool) (string, bool) {
	if r.IntN(4) == 0 {
		fill(allowed, lo, max)
		return "*", false
	}
	switch r.IntN(3) {
	case 0:
		parts := make([]string, 1+r.IntN(3))
		for i := range parts {
			v := lo + r.IntN(hi-lo+1)
			allowed[v] = true
			parts[i] = strconv.Itoa(v)
		}
		return strings.Join(parts, ","), true
	case 1:
		a := lo + r.IntN(hi-lo+1)
		b := a + r.IntN(hi-a+1)
		k := 1 + r.IntN(4)
		for v := a; v <= b; v += k {
			allowed[v] = true
		}
		return fmt.Sprintf("%d-%d/%d", a, b, k), true
	default:
		k := 2 + r.IntN(7)
		for v := lo; v <= max; v += k {
			allowed[v] = true
		}
		return fmt.Sprintf("*/%d", k), true
	}
}

// Days of month are capped at 28 so every case fires at least once per 60 days.
func randomCase(r *rand.Rand) cronCase {
	var c cronCase
	minute, _ := randomField(r, 0, 59, 59, c.minutes[:])
	hour, _ := randomField(r, 0, 23, 23, c.hours[:])
	dom, domRestricted := randomField(r, 1, 28, 31, c.doms[:])
	dow, dowRestricted := randomField(r, 0, 6, 6, c.dows[:])
	c.expr = strings.Join([]string{minute, hour, dom, "*", dow}, " ")
	c.domRestricted = domRestricted
	c.dowRestricted = dowRestricted
	return c
}

func randomInstant(t *testing.T, r *rand.Rand) (time.Time, *time.Location) {
	t.Helper()
	transitions := []struct {
		zone string
		utc  time.Time
	}{
		{"Europe/Amsterdam", time.Date(2027, 3, 28, 1, 0, 0, 0, time.UTC)},
		{"Europe/Amsterdam", time.Date(2027, 10, 31, 1, 0, 0, 0, time.UTC)},
		{"America/New_York", time.Date(2027, 3, 14, 7, 0, 0, 0, time.UTC)},
		{"America/New_York", time.Date(2027, 11, 7, 6, 0, 0, 0, time.UTC)},
	}
	if r.IntN(2) == 0 {
		tr := transitions[r.IntN(len(transitions))]
		offset := time.Duration(r.Int64N(int64(12*24*time.Hour))) - 6*24*time.Hour
		jitter := time.Duration(r.Int64N(int64(time.Second)))
		return tr.utc.Add(offset + jitter), mustLoadZone(t, tr.zone)
	}
	ordinaryZones := []string{"UTC", "Europe/Amsterdam", "America/New_York"}
	after := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(r.Int64N(int64(365 * 24 * time.Hour))))
	return after, mustLoadZone(t, ordinaryZones[r.IntN(len(ordinaryZones))])
}

func oracleNext(c cronCase, after time.Time, zone *time.Location) (time.Time, bool) {
	t := after.Truncate(time.Minute).Add(time.Minute)
	for range 60 * 24 * 60 {
		l := t.In(zone)
		domHit := c.doms[l.Day()]
		dowHit := c.dows[l.Weekday()]
		dayHit := domHit && dowHit
		if c.domRestricted && c.dowRestricted {
			dayHit = domHit || dowHit
		}
		if c.minutes[l.Minute()] && c.hours[l.Hour()] && dayHit {
			return t, true
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

func TestNextMatchesBruteForceMinuteScan(t *testing.T) {
	r := rand.New(rand.NewPCG(20271031, 1))
	for range 300 {
		c := randomCase(r)
		after, zone := randomInstant(t, r)

		want, wantOK := oracleNext(c, after, zone)
		got, ok := mustParse(t, c.expr).Next(after, zone)
		if !wantOK {
			t.Fatalf("oracle found no match for %q after %s in %s", c.expr, after, zone)
		}
		if !ok || !got.Equal(want) {
			t.Fatalf("%q after %s in %s: got %s (ok=%v), want %s", c.expr, after, zone, got, ok, want)
		}
	}
}

func TestNextIsAWholeMinuteStrictlyAfterTheInstant(t *testing.T) {
	r := rand.New(rand.NewPCG(20271101, 2))
	for range 300 {
		c := randomCase(r)
		after, zone := randomInstant(t, r)

		got, ok := mustParse(t, c.expr).Next(after, zone)
		if !ok {
			t.Fatalf("%q after %s in %s: no match", c.expr, after, zone)
		}
		if !got.After(after) || got.Second() != 0 || got.Nanosecond() != 0 {
			t.Fatalf("%q after %s: got %s, want a whole minute strictly after", c.expr, after, got)
		}
	}
}
