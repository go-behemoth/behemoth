package crypto

import (
	"reflect"

	"github.com/go-behemoth/behemoth/telemetry"
)

// LoggingSecretSource is an optional contract for sources that log on their
// own, such as a watch that logs each read that fails. Whoever loads and
// watches the source hands it a telemetry through [SourceWithTelemetry].
// secretsource.Dir and [PollingWatcher] implement it.
type LoggingSecretSource interface {
	SecretSource

	// WithTelemetry returns the source with tel as its telemetry, or the
	// source as it is when it has one already. It returns the same type as
	// the source it is called on, and leaves that source as it is.
	WithTelemetry(tel *telemetry.Telemetry) SecretSource
}

// SourceWithTelemetry returns source with tel as its telemetry, when source is
// a [LoggingSecretSource] that has none. Any other source is returned as it
// is. [NewDefaultKeyManager] calls it on the source of the master secret, and
// engine.Boot on the source of each service's keys.
//
// A type that embeds a LoggingSecretSource, to change what it loads, has the
// embedded source's WithTelemetry too, which returns the embedded source alone.
// SourceWithTelemetry then returns the outer source as it is, without tel.
func SourceWithTelemetry(source SecretSource, tel *telemetry.Telemetry) SecretSource {
	logging, ok := source.(LoggingSecretSource)
	if !ok {
		return source
	}
	with := logging.WithTelemetry(tel)
	if reflect.TypeOf(with) != reflect.TypeOf(source) {
		return source
	}
	return with
}
