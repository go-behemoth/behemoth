package crypto_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// breaks is a source whose first load works and whose later ones fail.
type breaks struct{ *pollSource }

func (s breaks) Load(ctx context.Context) (map[int]string, int, error) {
	defer s.set(nil, 0, errors.New("vault sealed"))
	return s.pollSource.Load(ctx)
}

// A key manager over a PollingWatcher without a telemetry logs the failed
// loads through its own, under the component crypto. A watcher built with a
// telemetry keeps it.
func TestKeyManagerLogsTheFailedLoadsOfItsSource(t *testing.T) {
	const message = "secret source load failed; trying again at the next poll"
	failed := func(rec *telemetrytest.Recorder) (lines []telemetrytest.LogEntry) {
		for _, line := range rec.Logger.At(slog.LevelWarn) {
			if line.Message == message {
				lines = append(lines, line)
			}
		}
		return lines
	}
	sourcesTel, sources := telemetrytest.New()
	for name, tc := range map[string]struct {
		tel  *telemetry.Telemetry
		logs *telemetrytest.Recorder // nil: the key manager's
	}{
		"without a telemetry": {nil, nil},
		"with its own":        {sourcesTel, sources},
	} {
		t.Run(name, func(t *testing.T) {
			managersTel, managers := telemetrytest.New()
			src := crypto.NewPollingWatcher(breaks{newPollSource(map[int]string{1: secretV1}, 1)}, pollInterval, tc.tel)
			km, err := crypto.NewDefaultKeyManager(t.Context(), crypto.KeyManagerConfig{}, src, managersTel)
			require.NoError(t, err)
			watchUntilEnd(t, km.Watch)

			want, other := managers, sources
			if tc.logs != nil {
				want, other = sources, managers
			}
			require.Eventually(t, func() bool { return len(failed(want)) > 0 }, 5*time.Second, pollInterval)
			assert.Equal(t, "crypto", failed(want)[0].Fields[telemetry.FieldComponent])
			assert.Empty(t, failed(other))
		})
	}
}

// decoding is an application's source that embeds a PollingWatcher and
// changes what it loads.
type decoding struct{ *crypto.PollingWatcher }

func (decoding) Load(context.Context) (map[int]string, int, error) {
	return map[int]string{1: secretV2}, 1, nil
}

// A source that embeds one with WithTelemetry stays the source that is loaded.
// A source without the method is returned as it is.
func TestSourceWithTelemetryKeepsAnEmbeddingSource(t *testing.T) {
	tel, _ := telemetrytest.New()
	outer := decoding{crypto.NewPollingWatcher(newPollSource(map[int]string{1: secretV1}, 1), pollInterval, nil)}
	secrets, _, err := crypto.SourceWithTelemetry(outer, tel).Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[int]string{1: secretV2}, secrets)

	static := crypto.StaticSecretSource{Current: 1}
	assert.Equal(t, static, crypto.SourceWithTelemetry(static, tel))
}
