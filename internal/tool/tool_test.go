package tool_test

import (
	"context"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/tool"
)

func TestClockNowReportsTheCurrentTimeAsRFC3339InUTC(t *testing.T) {
	before := time.Now().Truncate(time.Second)
	out, err := tool.ClockNow.Run(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := time.Parse(time.RFC3339, out)
	if err != nil {
		t.Fatalf("%q is not RFC 3339: %v", out, err)
	}
	if _, offset := got.Zone(); offset != 0 {
		t.Errorf("%q is not UTC", out)
	}
	if got.Before(before) || got.After(time.Now()) {
		t.Errorf("%q lies outside the call window starting %s", out, before)
	}
}

func TestClockNowChangesNothingOutsideXot(t *testing.T) {
	if tool.ClockNow.Effect != tool.ReadOnly {
		t.Error("clock_now is marked as side-effecting")
	}
}
