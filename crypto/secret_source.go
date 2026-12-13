package crypto

import (
	"context"
)

// StaticSecretSource serves a fixed set of hex-encoded secrets, keyed by
// version, that the program already holds, as a test does. It can't be
// watched, so a new secret takes a restart.
//
// Package [github.com/go-behemoth/behemoth/secretsource] reads the secrets
// from mounted files or the environment instead, and its Dir picks up a
// rotation without a restart.
type StaticSecretSource struct {
	// Secrets holds each version's secret, in hex.
	Secrets map[int]string
	// Current is the version that new values are hashed, signed and
	// encrypted with. Secrets must hold it.
	Current int
}

// Load returns Secrets and Current as they are. The key manager checks them.
func (s StaticSecretSource) Load(context.Context) (map[int]string, int, error) {
	return s.Secrets, s.Current, nil
}

var _ SecretSource = StaticSecretSource{}
