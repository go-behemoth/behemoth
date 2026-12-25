// Package crypto is Behemoth's cryptography: the contracts the rest of
// Behemoth consumes, such as KeyManager, PasswordHasher, JWTProvider, and
// KeySet, and their implementations. It computes and makes no outbound call:
// keys that come from elsewhere arrive through a KeySource.
//
// It sits below store, which uses its contracts, so it must never import
// github.com/go-behemoth/behemoth/store or any package above it.
package crypto

import (
	"context"
	gocrypto "crypto"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth"
)

// Services bundles the cryptographic services Boot builds: the key manager,
// randomness, secret and password hashing, signing, and encryption at rest.
// AuthContext.Crypto holds it.
type Services struct {
	Keys       KeyManager
	Random     Randomizer
	Secrets    SecretHasher
	Passwords  PasswordHasher
	CookieSign Signer
	JWTSign    Signer
	AtRest     Encryptor
}

// Watch runs the secret watch of the key manager New built until ctx is
// done; see [DefaultKeyManager.Watch]. With any other key manager it returns
// nil at once.
func (s Services) Watch(ctx context.Context) error {
	km, ok := s.Keys.(*DefaultKeyManager)
	if !ok {
		return nil
	}
	return km.Watch(ctx)
}

// Watchable reports whether the key manager has a source to follow
// via a [WatchableSecretSource]. When it is false, Watch returns
// nil immediately, so Boot starts no goroutine for it.
func (s Services) Watchable() bool {
	km, ok := s.Keys.(*DefaultKeyManager)
	return ok && km.Watchable()
}

type KeyPurpose string

const (
	KeyPurposePasswordHash  KeyPurpose = "password_hash"
	KeyPurposeTokenHash     KeyPurpose = "token_hash"      // Token/Session hashing (HMAC)
	KeyPurposeCookieSign    KeyPurpose = "cookie_sign"     // HMAC over cookie payloads
	KeyPurposeEncryptAtRest KeyPurpose = "encrypt_at_rest" // TOTP secrets, OAuth tokens
	KeyPurposeJWTSign       KeyPurpose = "jwt_sign"
	// KeyPurposeJWTExternal derives the Ed25519 seed of the key that signs
	// external JWTs, one per secret version. It must never change: every
	// external key, and every token issued with one, depends on it
	// (ADR-0002).
	KeyPurposeJWTExternal KeyPurpose = "jwt_external"
	// KeyPurposeFingerprint derives the key SecretFingerprint hashes. It
	// signs, hashes, and encrypts nothing else, and must never change.
	KeyPurposeFingerprint KeyPurpose = "secret_fingerprint"
)

// KeyManager is the interface for managing various cryptographic keys used by the system.
// Implementations of this interface are responsible for key rotation, retrieval, and storage.
type KeyManager interface {

	// Current returns the current active key for a purpose, along with its version number.
	Current(purpose KeyPurpose) (key []byte, version int, err error)

	// GetByVersion looks up a specific historical key - required for verifying
	// or decrypting data signed/encrypted before the most recent rotation.
	// A version the manager does not hold is a security error with the code
	// errs.CodeUnknownKeyVersion, which the verifier of an internal JWT
	// turns into a refused token.
	GetByVersion(purpose KeyPurpose, version int) (key []byte, err error)

	CurrentVersion() int

	// Versions returns the versions of the secrets the manager holds, in
	// ascending order. Every one of them can still verify or decrypt what
	// it signed or encrypted.
	Versions() []int

	// RemoveVersion removes a key version.
	RemoveVersion(version int) error

	// OnRotation registers fn, which the manager calls after each rotation
	// it applies, with the versions the rotation added, in ascending order,
	// and the current version after it. A rotation that only moves the
	// current version, such as a rollback, adds none. An update that
	// changes nothing, or that the manager refuses, is no rotation. A
	// manager whose versions never change never calls fn. The engine
	// records the versions through it (ADR-0016).
	OnRotation(fn func(added []int, current int))
}

// PasswordHasher hashes passwords and checks them against stored hashes.
// Services.Passwords is one: New builds an [Argon2idHasher].
type PasswordHasher interface {
	// Hash returns a hash of password that Verify can check later. ctx
	// carries the trace of the operation, and bounds any wait before the
	// hash starts. An implementation that bounds its concurrent hashes, as
	// Argon2idHasher does, returns an error of category
	// errs.CategoryUnavailable when it can't start one in time.
	Hash(ctx context.Context, password string) (string, error)

	// Verify reports whether password matches hash, and must compare in
	// constant time. A mismatch is false with a nil error. ctx is used as
	// in Hash.
	Verify(ctx context.Context, hash, password string) (bool, error)

	// NeedsRehash reports whether an existing hash used weaker parameters
	// than the current ones, or a key version other than the current one.
	// Sign-in calls it after a password matches, and replaces such a hash, so
	// stored hashes move without a mass migration.
	NeedsRehash(hash string) bool
}

// KeyVersionMarker is a PasswordHasher whose hashes name the key version
// they were made under in a fixed piece of text, so that a query can find
// the hashes of a version without reading each one. Argon2idHasher
// implements it.
type KeyVersionMarker interface {
	// KeyVersionMark returns the text that every hash made under version
	// contains, and that no hash made under another version contains.
	KeyVersionMark(version int) string
}

// SecretHasher is a simpler interface for hashing and verifying high-entropy secrets (e.g. TOTP secrets, tokens)
// Implementations should use fast functions like SHA256 or HMAC, rather than slow password hashing functions like bcrypt/argon2.
type SecretHasher interface {
	// Hash returns the hash of secret under the current key, and the key's
	// version, which the caller stores next to the hash.
	Hash(secret string) (string, int, error)
	// Verify reports whether hash is the hash of secret under keyVersion.
	// For a version the key manager doesn't hold, it returns false and the
	// key manager's error, with errs.CodeUnknownKeyVersion: the hash can't
	// be checked. The session, token, and code managers then refuse the
	// secret as one that doesn't match, with that error as the cause.
	Verify(secret, hash string, keyVersion int) (bool, error)
}

// Encryptor encrypts and decrypts data at rest. The store seals secrets
// with it (store.Seal).
type Encryptor interface {
	// Encrypt encrypts plaintext under the current key, bound to
	// associatedData, and returns the version of the key. associatedData is
	// authenticated and not stored: it names what the value is and where it
	// belongs, so that the value opens there and nowhere else.
	Encrypt(plaintext, associatedData []byte) (ciphertext []byte, keyVersion int, err error)
	// Decrypt decrypts a ciphertext Encrypt returned, with the key of
	// keyVersion. associatedData must be what Encrypt was given; any other
	// fails as a changed ciphertext does.
	Decrypt(ciphertext []byte, keyVersion int, associatedData []byte) (plaintext []byte, err error)
}

// SigningKey is a snapshot of key material fixed at the moment it was obtained.
// Calling Version() and Sign() methods stay consistent regardless of KeyManager's status.
// It's useful for operations that need to get the Key version ahead of performing sign.
// (for e.g. to embed "kid" in JWT header but also again to sign the header with payload)
// Independently re-fetching KeyManager.Current() would introduce a risk of a hot rotation in between the calls
// and version and signature mismatch.
type SigningKey interface {
	Version() int
	Sign(payload []byte) []byte
}

type Signer interface {
	Sign(payload []byte) ([]byte, int, error)

	// Implementations of this method should be time consistent
	// MUST not use '==' or bytes.Equal on secret-derived data
	Verify(payload, signature []byte, keyVersion int) (bool, error)

	// PrepareSigning
	PrepareSigning() (SigningKey, error)
}

type JWTKind string

const (
	// JWTInternal: HMAC-signed, internal claims shape
	// Rotation compatible via KeyManager.
	JWTInternal JWTKind = "internal"

	// JWTExternal: EdDSA-signed with a key of an ExternalKeySet, for other
	// services to verify with the published keys, without a call to
	// behemoth.
	JWTExternal JWTKind = "external"
)

// known reports whether k is one of the kinds above.
func (k JWTKind) known() bool { return k == JWTInternal || k == JWTExternal }

// JWTConfig configures the JWTs behemoth issues. It is BootConfig.JWT. A
// configuration file can hold it as a section, where the keys of audiences
// and ttl are the kinds: internal and external.
type JWTConfig struct {
	// Issuer is the iss of every token, and what Verify expects.
	Issuer string `config:"issuer"`
	// Audiences are, per kind, the audiences a token may be issued for. The
	// first is the one a token gets when its request names none. Verify
	// accepts a token whose aud names any of them.
	Audiences map[JWTKind][]string `config:"audiences"`
	// TTL is, per kind, how long a token is valid.
	TTL map[JWTKind]time.Duration `config:"ttl"`

	// JWKSPath is where the public keyset is served. Defaults to the
	// standards convention (RFC 8615 well-known URI), DefaultJWKSPath, so
	// external verifiers can find it without out-of-band configuration.
	JWKSPath string `config:"jwks_path"`
}

// DefaultJWTTTL is how long a token is valid when JWTConfig.TTL names no
// lifetime for its kind. It is also the longest a session token stays valid
// after its session ended.
const DefaultJWTTTL = 15 * time.Minute

// DefaultJWKSPath is where the key set is served when JWTConfig.JWKSPath is
// empty: the well-known URI of RFC 8615.
const DefaultJWKSPath = "/.well-known/jwks.json"

// WithDefaults returns c with every field left at zero set to its default:
// DefaultJWTTTL for each kind, and DefaultJWKSPath.
func (c JWTConfig) WithDefaults() JWTConfig {
	ttl := make(map[JWTKind]time.Duration, 2)
	for kind, d := range c.TTL {
		ttl[kind] = d
	}
	for _, kind := range []JWTKind{JWTInternal, JWTExternal} {
		if ttl[kind] == 0 {
			ttl[kind] = DefaultJWTTTL
		}
	}
	c.TTL = ttl
	if c.JWKSPath == "" {
		c.JWKSPath = DefaultJWKSPath
	}
	return c
}

// ExternalEnabled reports whether external tokens are on: c names at least
// one external audience.
func (c JWTConfig) ExternalEnabled() bool { return len(c.Audiences[JWTExternal]) > 0 }

// Validate reports what in c can't work: a kind other than JWTInternal and
// JWTExternal, a negative lifetime, an empty audience, external tokens
// without an issuer, and a key set path that is not absolute.
func (c JWTConfig) Validate() error {
	for kind, d := range c.TTL {
		if !kind.known() {
			return fmt.Errorf("JWTConfig.TTL names the kind %q; the kinds are %q and %q", kind, JWTInternal, JWTExternal)
		}
		if d < 0 {
			return fmt.Errorf("JWTConfig.TTL[%s] is negative: %s", kind, d)
		}
	}
	for kind, audiences := range c.Audiences {
		if !kind.known() {
			return fmt.Errorf("JWTConfig.Audiences names the kind %q; the kinds are %q and %q", kind, JWTInternal, JWTExternal)
		}
		for i, a := range audiences {
			if a == "" {
				return fmt.Errorf("JWTConfig.Audiences[%s][%d] is empty", kind, i)
			}
		}
	}
	if c.ExternalEnabled() && c.Issuer == "" {
		return errors.New("JWTConfig.Issuer is empty; external tokens need an issuer, which verifiers check")
	}
	if c.JWKSPath != "" && !strings.HasPrefix(c.JWKSPath, "/") {
		return fmt.Errorf("JWTConfig.JWKSPath %q is not an absolute path", c.JWKSPath)
	}
	return nil
}

// JWTRequest is what a token is issued for.
type JWTRequest struct {
	// Subject is the sub claim: who the token is about. Required.
	Subject string
	// Audience is the aud claim. It is one of JWTConfig.Audiences of the
	// kind, and empty means the first of them.
	Audience string
	// SessionID is the sid claim, the session the token was issued for.
	// Empty means none.
	SessionID string
	// Custom holds claims of the caller's own. They travel under "custom",
	// so that none can stand in for a registered claim.
	Custom behemoth.M
}

// Claims are the claims of a verified token.
type Claims struct {
	Issuer    string
	Audience  string // the configured audience the token named
	Subject   string
	SessionID string // sid
	ID        string // jti, a random id of the token
	ExpiresAt time.Time
	IssuedAt  time.Time
	NotBefore time.Time
	Custom    behemoth.M
}

type JWTProvider interface {
	// Sign issues a token of kind for req.
	Sign(ctx context.Context, kind JWTKind, req JWTRequest) (token string, err error)

	// Verify checks token as a token of kind and returns its claims. The
	// algorithm is the kind's, never the header's. A refused token is a
	// CategoryToken error with a code of errs/jwt.go, as VerifyJWT returns
	// them: a key the provider does not hold, such as the key version an
	// internal token's kid names, is errs.CodeJWTUnknownKey.
	Verify(ctx context.Context, kind JWTKind, token string) (claims *Claims, err error)
}

// KeySet holds the public keys tokens are verified with: behemoth's own
// external keys, or the keys another issuer publishes. [VerifyJWT]
// looks a token's key up in it.
type KeySet interface {
	// PublicKey returns the key kid names, to verify a token with. A kid
	// the set lacks is a refused token: a CategoryToken error with
	// ErrorCodeJWTUnknownKey. A set that gets its keys from elsewhere may
	// fetch them again first, and a failure to fetch them is a failure of
	// the system, not a refused token.
	PublicKey(ctx context.Context, kid string) (PublishedKey, error)
	// PublicKeys returns every key of the set: to publish them, or to check
	// a token that names no kid.
	PublicKeys(ctx context.Context) ([]PublishedKey, error)
}

// ExternalKeySet holds the keys of external JWTs: a KeySet whose current key
// also signs new tokens. It signs, and never hands out a private key, so
// that a key held by a KMS or an HSM can implement it (ADR-0002, refined by
// ADR-0003). PublicKeys returns every key a verifier may still need.
type ExternalKeySet interface {
	KeySet
	// CurrentKey returns the key new tokens are signed with, fixed for one
	// token: its id and algorithm go into the header, which is signed with
	// the claims.
	CurrentKey(ctx context.Context) (ExternalSigningKey, error)
}

// ExternalSigningKey is one key of an ExternalKeySet, ready to sign.
type ExternalSigningKey interface {
	KID() string
	// Algorithm is the JWS algorithm the key signs with, such as "EdDSA".
	Algorithm() string
	Sign(ctx context.Context, payload []byte) ([]byte, error)
}

// PublishedKey is the public half of a signing key, as a key set publishes
// it: behemoth's own external keys, or the keys of a JWK set another issuer
// publishes.
type PublishedKey struct {
	// KID is the key's id, which a token names in its header. It may be
	// empty for a key of another issuer's set.
	KID string
	// Algorithm is the JWS algorithm the key signs with, such as "EdDSA".
	// It is empty for an RSA key whose set names none: such a key may sign
	// with any of the RSA algorithms.
	Algorithm string
	// Key is an ed25519.PublicKey, an *ecdsa.PublicKey, or an
	// *rsa.PublicKey. Behemoth's derived keys are Ed25519.
	Key gocrypto.PublicKey
}

type Randomizer interface {
	SecureRandomString(n int) (string, error) // crypto/rand, base64url

	SecureRandomBytes(n int) ([]byte, error)
}

// SecretSource is the pull-based secret source. Every backend(env, key-management-systems) supports this at minimum.
type SecretSource interface {

	// Load returns the full current state, including every valid secrets
	Load(ctx context.Context) (secrets map[int]string, current int, err error)
}

// WatchableSecretSource is an optional contract for sources that report new
// secrets while the process runs. [DefaultKeyManager.Watch] calls its Watch.
// A key manager over a plain SecretSource keeps the secrets of its first load
// until the process restarts.
type WatchableSecretSource interface {
	SecretSource

	// Watch blocks until the context ends and leaves nothing running when it
	// returns. It calls onUpdate each time it reads the source's state.
	//
	// Each call to onUpdate gives the full state, as Load returns it, and may
	// repeat the last one. Watch makes one call at a time, in the order it
	// learned of the states, and none after it returns.
	//
	// Watch returns nil when ctx is done. It returns an error only when it
	// stops before that: at once when it can't watch, such as for a
	// configuration error, or later when the source can no longer report
	// changes. One failed load is not a reason to stop.
	Watch(ctx context.Context, onUpdate func(secrets map[int]string, current int)) error
}
