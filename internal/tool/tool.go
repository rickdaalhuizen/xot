package tool

import (
	"context"
	"encoding/json"
	"time"
)

// Effect is required: the zero value is invalid, so a tool never gets a class by omission.
type Effect int

const (
	ReadOnly Effect = iota + 1
	SideEffecting
)

// A SideEffecting tool changes something outside xot and runs only after the owner approves its exact arguments.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
	Effect      Effect
	Run         func(ctx context.Context, args json.RawMessage) (string, error)
}

var ClockNow = Tool{
	Name:        "clock_now",
	Description: "Returns the current date and time in UTC as an RFC 3339 timestamp.",
	Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
	Effect:      ReadOnly,
	Run: func(context.Context, json.RawMessage) (string, error) {
		return time.Now().UTC().Format(time.RFC3339), nil
	},
}
