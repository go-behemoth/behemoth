package crypto_test

import (
	"testing"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fingerprint of a known secret is the one another implementation of
// HKDF-SHA256 and SHA-256 computes. A change to it makes every application
// refuse to start, since each recorded version then seems to have a
// different secret.
func TestSecretFingerprintKnownAnswer(t *testing.T) {
	assert.Equal(t, crypto.KeyPurpose("secret_fingerprint"), crypto.KeyPurposeFingerprint, "the purpose string never changes")
	km, _ := newKeys(t, map[int]string{
		1: "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
		2: "abababababababababababababababababababababababababababababababab",
	}, 2)

	for version, want := range map[int]string{
		1: "b963a89d8b6fa8fbbef00f278f778d7abce7c8e41fbf2ec12070a93c2c0edc46",
		2: "d2b4a303eb3fa558be0c579c71adbd2609155e41d79cd17e3d231cc4b5ccb3c1",
	} {
		got, err := crypto.SecretFingerprint(km, version)
		require.NoError(t, err)
		assert.Equal(t, want, got, "version %d", version)
	}

	_, err := crypto.SecretFingerprint(km, 3)
	securityError(t, err, errs.CodeUnknownKeyVersion, "a version the key manager doesn't hold")
}
