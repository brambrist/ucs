package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
)

func TestCommandLogOutput(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	logger := New(&out, "agent", slog.LevelWarn)
	logger.Info("sync complete")

	if out.Len() != 0 {
		t.Fatal("info event passed the warning threshold")
	}

	logger.Warn("subscription interrupted", "zone", "dc1")

	var event struct {
		Component, Level, Msg, Zone string
	}
	if err := json.Unmarshal(out.Bytes(), &event); err != nil {
		t.Fatal(err)
	}

	if event.Component != "agent" || event.Level != "WARN" || event.Msg != "subscription interrupted" || event.Zone != "dc1" {
		t.Errorf("unexpected event: %+v", event)
	}
}

func TestNilOutputDiscards(t *testing.T) {
	t.Parallel()

	logger := New(nil, "ucsd", slog.LevelDebug)
	logger.Debug("discarded", "key", "value")
	logger.With("zone", "dc1").Info("also discarded")
}
