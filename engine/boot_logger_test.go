package engine

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
)

// Without a logger, Boot's Warn lines go to the writer as text, with the
// component "boot" and their fields redacted, and its Info line is
// dropped. A Telemetry has no logger when it is nil, when it is a struct
// literal without one, when New got none, and when its logger is
// NoOpLogger, which New puts in place of a nil one. With a logger, the
// lines go to the logger and the writer gets nothing.
func TestBootLoggerWritesWarningsWithoutALogger(t *testing.T) {
	const (
		summary = "behemoth booted"
		warning = "a setting is weak; details"
	)
	fields := behemoth.M{"setting": "Weak", "email": "ada@example.com"}
	for name, tel := range map[string]*telemetry.Telemetry{
		"no Telemetry":         nil,
		"a struct literal":     {},
		"New without a logger": telemetry.New(nil, nil, nil),
		"NoOpLogger":           {Logger: telemetry.NoOpLogger{}},
	} {
		var out bytes.Buffer
		log := bootLogger(telemetry.OrDefault(tel), &out)
		log.Info(t.Context(), summary, nil)
		log.Warn(t.Context(), warning, fields)

		got := out.String()
		assert.Equal(t, 1, strings.Count(got, "\n"), "%s: one line: %q", name, got)
		assert.Contains(t, got, `level=WARN msg="`+warning+`"`, name)
		assert.Contains(t, got, "component=boot", name)
		assert.Contains(t, got, "setting=Weak", name)
		assert.Contains(t, got, "email="+telemetry.Redacted, name)
		assert.NotContains(t, got, "ada@example.com", name)
		assert.NotContains(t, got, summary, name)
	}

	tel, rec := telemetrytest.New()
	var out bytes.Buffer
	log := bootLogger(telemetry.OrDefault(tel), &out)
	log.Info(t.Context(), summary, nil)
	log.Warn(t.Context(), warning, fields)

	assert.Empty(t, out.String(), "with a logger, the writer gets nothing")
	entries := rec.Logger.Entries()
	if assert.Len(t, entries, 2) {
		assert.Equal(t, summary, entries[0].Message)
		assert.Equal(t, slog.LevelWarn, entries[1].Level)
		assert.Equal(t, warning, entries[1].Message)
		assert.Equal(t, "boot", entries[1].Fields[telemetry.FieldComponent])
	}
}
