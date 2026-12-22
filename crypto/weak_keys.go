package crypto

import (
	"crypto/ed25519"
	"errors"
	"math/big"
	"slices"
)

// The checks of a public key's value that the JWK codec makes and the
// standard library's verification doesn't: whether a private key can be
// computed from it, or whether anyone can sign without one. The keys are
// public, so nothing here runs in constant time.

// maxROCAPrime is the largest prime that hasROCAWeakness checks. It is the
// 126th prime. The weak library built the primes of every key of 1984 bits
// or more on at least the first 126.
const maxROCAPrime = 701

// hasROCAWeakness reports whether n, an RSA modulus of at least minRSABits,
// has the form that the Infineon library RSALib gave its keys
// (CVE-2017-15361, called ROCA). The private key of such a modulus can be
// computed from it.
//
// Both primes of a weak key are a power of 65537 modulo each small prime, so
// their product n is one too. This is the published fingerprint test (Nemec
// et al., "The Return of Coppersmith's Attack", CCS 2017, section 2), with
// all the primes that a key of this size was built on. A modulus of another
// origin passes for a weak one with a probability of about 2^-167.
func hasROCAWeakness(n *big.Int) bool {
	prime, rest := new(big.Int), new(big.Int)
	for p := int64(3); p <= maxROCAPrime; p += 2 {
		if prime.SetInt64(p); !prime.ProbablyPrime(0) { // exact below 2^64
			continue
		}
		if !isPowerOf65537(rest.Mod(n, prime).Int64(), p) {
			return false
		}
	}
	return true
}

// isPowerOf65537 reports whether r is a power of 65537 modulo the prime p.
func isPowerOf65537(r, p int64) bool {
	for power := int64(1); ; {
		if power == r {
			return true
		}
		if power = power * 65537 % p; power == 1 {
			return false // the powers repeat from here
		}
	}
}

// The field of Ed25519's curve, -x^2 + y^2 = 1 + d*x^2*y^2 with
// d = -121665/121666 (RFC 8032, section 5.1).
var (
	ed25519Prime = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))

	// ed25519Order8 is the y of four of the curve's points of order 8. The
	// other four have its negative.
	ed25519Order8, _ = new(big.Int).SetString("7a03ac9277fdc74ec6cc392cfa53202a0f67100d760b3cba4fd84d3d706a17c7", 16)
)

// checkEd25519 refuses an Ed25519 key of the wrong size, one that is not a
// point on the curve, and one of the curve's eight points of small order.
// For a key of small order, anyone can make a signature that crypto/ed25519
// accepts.
//
// A key of mixed order, which is a usable key plus a point of small order, is
// not refused. Signing for it still takes its private key.
func checkEd25519(key ed25519.PublicKey) error {
	if len(key) != ed25519.PublicKeySize {
		return errors.New("Ed25519 key: wrong size")
	}
	// The key is y, little-endian, with the sign of x in the top bit.
	// crypto/ed25519 also accepts a y that is not reduced modulo the prime.
	b := slices.Clone(key)
	b[len(b)-1] &= 0x7f
	slices.Reverse(b)
	y := new(big.Int).SetBytes(b)
	y.Mod(y, ed25519Prime)

	minusOne := new(big.Int).Sub(ed25519Prime, big.NewInt(1))
	minusOrder8 := new(big.Int).Sub(ed25519Prime, ed25519Order8)
	for _, small := range []*big.Int{big.NewInt(0), big.NewInt(1), minusOne, ed25519Order8, minusOrder8} {
		if y.Cmp(small) == 0 {
			return errors.New("Ed25519 key: a point of small order")
		}
	}

	// The curve has a point with this y when x^2 = (y^2-1) / (d*y^2+1) is a
	// square. A quotient is a square when the product is, and the divisor
	// is (121666 - 121665*y^2) / 121666.
	y2 := new(big.Int).Mul(y, y)
	product := new(big.Int).Sub(y2, big.NewInt(1))
	divisor := new(big.Int).Mul(y2, big.NewInt(121665))
	divisor.Sub(big.NewInt(121666), divisor)
	product.Mul(product, divisor).Mul(product, big.NewInt(121666)).Mod(product, ed25519Prime)
	if big.Jacobi(product, ed25519Prime) != 1 {
		return errors.New("Ed25519 key: a point that is not on the curve")
	}
	return nil
}
