package crypto_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/crypto"
)

// keepsKey reports whether ParseJWKSet keeps the key with these members, and
// checks that MarshalJWKSet writes key exactly when it does.
func keepsKey(t *testing.T, members map[string]any, key any) bool {
	t.Helper()
	read, err := crypto.ParseJWKSet(jwkSet(t, members))
	require.NoError(t, err)
	_, err = crypto.MarshalJWKSet([]crypto.PublishedKey{{KID: "k", Key: key}})
	assert.Equal(t, len(read) == 1, err == nil, "ParseJWKSet and MarshalJWKSet disagree: %v", err)
	return len(read) == 1
}

func keepsEd25519(t *testing.T, key ed25519.PublicKey) bool {
	t.Helper()
	return keepsKey(t, map[string]any{"kty": "OKP", "crv": "Ed25519", "x": b64url(key)}, key)
}

// smallOrderKeys are the encodings of Ed25519's eight points of small order,
// without the sign of x: y is 0, 1, -1, and the two of order 8, and 0 and 1
// written as the prime and the prime plus 1. No other y below 2^255 is one of
// these modulo the prime.
var smallOrderKeys = []string{
	"0000000000000000000000000000000000000000000000000000000000000000",
	"0100000000000000000000000000000000000000000000000000000000000000",
	"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
	"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a",
	"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05",
	"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
	"eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
}

// An Ed25519 key of small order is left out, with either sign. For each one,
// the test makes a signature that crypto/ed25519 accepts without any private
// key, which is why it has to be.
func TestEd25519KeysOfSmallOrderAreRefused(t *testing.T) {
	forged := make([]byte, ed25519.SignatureSize) // R is the identity and S is 0
	forged[0] = 1
	for _, encoding := range smallOrderKeys {
		for _, sign := range []byte{0, 0x80} {
			key, err := hex.DecodeString(encoding)
			require.NoError(t, err)
			key[31] |= sign
			assert.False(t, keepsEd25519(t, key), "%x", key)

			accepted := false
			for i := uint64(0); i < 1000 && !accepted; i++ {
				accepted = ed25519.Verify(key, binary.BigEndian.AppendUint64(nil, i), forged)
			}
			assert.True(t, accepted, "crypto/ed25519 accepts no forgery under %x", key)
		}
	}
}

// Generated keys are kept. So is a key of mixed order: the private key's
// holder alone can sign for it.
func TestEd25519KeysThatAreKept(t *testing.T) {
	for i := range uint64(200) {
		seed := sha512.Sum512_256(binary.BigEndian.AppendUint64(nil, i))
		key := ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey)
		assert.True(t, keepsEd25519(t, key), "%x", key)
	}
	mixed, err := hex.DecodeString("15deb30729eb3e465c88f11b57d0c8d36eb0f670c3b22d2f80ea6049eeb2c23b") // Wycheproof's
	require.NoError(t, err)
	assert.True(t, keepsEd25519(t, mixed))
}

// A y without a point on the curve is left out. Of the values from 2 to 9,
// the curve has a point for 3, 4, 5, 6, and 9.
func TestEd25519KeysOffTheCurveAreRefused(t *testing.T) {
	for y, onCurve := range map[byte]bool{2: false, 3: true, 4: true, 5: true, 6: true, 7: false, 8: false, 9: true} {
		for _, sign := range []byte{0, 0x80} {
			key := make([]byte, ed25519.PublicKeySize)
			key[0], key[31] = y, sign
			assert.Equal(t, onCurve, keepsEd25519(t, key), "y = %d", y)
		}
	}
}

// rocaPrime returns a prime of the given size that is a power of 65537
// modulo each prime up to maxPrime, the way the library with the ROCA
// weakness made its primes: k*M + (65537^a mod M), where M is the product of
// the primes up to maxPrime.
func rocaPrime(t *testing.T, bits uint, maxPrime int64) *big.Int {
	t.Helper()
	m := big.NewInt(1)
	for p := int64(2); p <= maxPrime; p++ {
		if big.NewInt(p).ProbablyPrime(0) {
			m.Mul(m, big.NewInt(p))
		}
	}
	low := new(big.Int).Lsh(big.NewInt(3), bits-2) // the two top bits, so that a product of two has every bit
	span := new(big.Int).Lsh(big.NewInt(1), bits-2)
	for {
		a, err := rand.Int(rand.Reader, m)
		require.NoError(t, err)
		k, err := rand.Int(rand.Reader, new(big.Int).Div(span, m))
		require.NoError(t, err)
		k.Add(k, new(big.Int).Div(low, m)).Add(k, big.NewInt(1))
		prime := k.Mul(k, m).Add(k, a.Exp(big.NewInt(65537), a, m))
		if prime.BitLen() == int(bits) && prime.ProbablyPrime(20) {
			return prime
		}
	}
}

func keepsRSA(t *testing.T, n *big.Int) bool {
	t.Helper()
	key := &rsa.PublicKey{N: n, E: 65537}
	return keepsKey(t, rsaMembers("k", key), key)
}

// An RSA key with the ROCA weakness is left out, of each size the codec
// reads that has one.
func TestRSAKeysWithTheROCAWeaknessAreRefused(t *testing.T) {
	for _, size := range []struct {
		bits     uint
		maxPrime int64
	}{{2048, 701}, {3072, 701}, {4096, 1427}} {
		n := new(big.Int).Mul(rocaPrime(t, size.bits/2, size.maxPrime), rocaPrime(t, size.bits/2, size.maxPrime))
		require.Equal(t, int(size.bits), n.BitLen())
		assert.False(t, keepsRSA(t, n), "%d bits: %x", size.bits, n)
	}
}

// Other RSA keys are kept: generated ones, one with a single weak prime, and
// one with the weak form modulo every prime up to 683 only. The next prime,
// 691, is the last that tells keys apart: modulo 701, every number is a power
// of 65537.
func TestRSAKeysWithoutTheROCAWeaknessAreKept(t *testing.T) {
	for range 5 {
		assert.True(t, keepsRSA(t, newRSAKey(t, 2048).N))
	}
	other, err := rand.Prime(rand.Reader, 1024)
	require.NoError(t, err)
	assert.True(t, keepsRSA(t, new(big.Int).Mul(rocaPrime(t, 1024, 701), other)), "one weak prime")

	powers := map[int64]bool{}
	for power := int64(1); !powers[power]; power = power * 65537 % 691 {
		powers[power] = true
	}
	require.Len(t, powers, 23)
	for range 100 {
		n := new(big.Int).Mul(rocaPrime(t, 1024, 683), rocaPrime(t, 1024, 683))
		if !powers[new(big.Int).Mod(n, big.NewInt(691)).Int64()] {
			assert.True(t, keepsRSA(t, n), "the form up to 683: %x", n)
			return
		}
	}
	t.Fatal("no modulus without the form modulo 691")
}
