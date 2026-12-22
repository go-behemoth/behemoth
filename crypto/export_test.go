package crypto

import "github.com/go-behemoth/behemoth/telemetry"

// NewKeyManagerOverSecret returns a key manager whose only version, 1, has
// secret as its master secret, without the checks of NewDefaultKeyManager.
// It lets a test derive keys from a published input key those checks
// refuse, such as the 22-byte key of RFC 5869's test case 3.
func NewKeyManagerOverSecret(secret []byte) *DefaultKeyManager {
	km, err := buildKeyManager(map[int][]byte{1: secret}, 1, nil, KeyManagerConfig{MinSecretBytes: minSecretBytes}, telemetry.OrDefault(nil))
	if err != nil {
		panic(err) // version 1 is always present
	}
	return km
}

// AsymmetricAlgs is asymmetricAlgs, for the tests of golang-jwt.
var AsymmetricAlgs = asymmetricAlgs
