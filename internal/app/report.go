package app

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
)

type window map[string]any

// windows is one provider's usage, the error that replaced it, or both when the
// usage is an earlier result standing in for a failed request.
type windows struct {
	FiveHour  window     `json:"five_hour"`
	SevenDay  window     `json:"seven_day"`
	FetchedAt *time.Time `json:"fetched_at"`
	Error     *string    `json:"error"`
	signedOut bool
}

func failed(err error) windows {
	message := err.Error()
	return windows{Error: &message, signedOut: errors.Is(err, errSignedOut)}
}

// missing reports whether an error left no usage to show.
func (w windows) missing() bool {
	return w.Error != nil && w.FetchedAt == nil
}

type report struct {
	Claude windows `json:"claude"`
	Codex  windows `json:"codex"`
}

// err reports why nothing can be shown when every provider failed.
func (r report) err() error {
	if !r.Claude.missing() || !r.Codex.missing() {
		return nil
	}
	return fmt.Errorf("no usage to show\nClaude: %s\nCodex: %s", *r.Claude.Error, *r.Codex.Error)
}

func countdown(remaining time.Duration) string {
	if remaining <= 0 {
		return "now"
	}
	if remaining < time.Minute {
		return "less than 1m"
	}
	minutes := int64(remaining / time.Minute)
	var parts []string
	for _, unit := range []struct {
		size   int64
		suffix string
	}{{1440, "d"}, {60, "h"}, {1, "m"}} {
		if count := minutes / unit.size; count > 0 {
			parts = append(parts, fmt.Sprintf("%d%s", count, unit.suffix))
		}
		minutes %= unit.size
	}
	return strings.Join(parts, " ")
}

// windows formats the snapshot's reset times relative to now.
func (s snapshot) windows(now time.Time) (windows, error) {
	fiveHour, err := s.FiveHour.at(now)
	if err != nil {
		return windows{}, err
	}
	sevenDay, err := s.SevenDay.at(now)
	if err != nil {
		return windows{}, err
	}
	return windows{FiveHour: fiveHour, SevenDay: sevenDay, FetchedAt: &s.FetchedAt}, nil
}

// at returns a copy of w with its RFC 3339 reset time replaced by a local time and a countdown.
func (w window) at(now time.Time) (window, error) {
	if w == nil {
		return nil, nil
	}
	shown := maps.Clone(w)
	shown["resets_in"] = nil
	raw, ok := w["resets_at"].(string)
	if !ok {
		return shown, nil
	}
	reset, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, fmt.Errorf("invalid reset timestamp")
	}
	shown["resets_at"] = reset.In(now.Location()).Format("Mon 2 Jan, 15:04")
	shown["resets_in"] = countdown(reset.Sub(now))
	return shown, nil
}
