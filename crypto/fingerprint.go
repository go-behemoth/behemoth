package crypto

import (
	"crypto/sha256"
	"encoding/hex"
)

// SecretFingerprint returns a fingerprint of the master secret keys holds
// as version, in 64 hex characters. Two processes with the same fingerprint
// for a version hold the same secret under it. The engine stores it in
// secret_versions, and compares it at each start.
//
// It is the SHA-256 of a key derived for KeyPurposeFingerprint, which
// nothing else uses, so it reveals neither the secret nor another key. The
// derivation must never change: every recorded version would then seem to
// have a different secret, and no application would start.
//
// A version keys doesn't hold returns the error of
// [KeyManager.GetByVersion].
func SecretFingerprint(keys KeyManager, version int) (string, error) {
	key, err := keys.GetByVersion(KeyPurposeFingerprint, version)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:]), nil
}
