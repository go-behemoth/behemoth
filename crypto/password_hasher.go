package crypto

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/sync/semaphore"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
)

// Params holds the Argon2id configuration. A zero field takes the value of
// DefaultParams, so a Params that sets only Memory is complete. A
// configuration file can hold it as a section.
//
// NewArgon2idHasher refuses, as a configuration error, a SaltLength or a
// KeyLength under 16 bytes, and a Memory under 8 KiB per lane
// (Parallelism), the least Argon2id allows. These floors apply to the
// hasher's own params: a stored hash made with other params still verifies.
//
// Boot warns at each start while Memory is under what OWASP recommends at
// least for Iterations passes: 46 MiB for 1, 19 MiB for 2, 12 MiB for 3, 9
// MiB for 4, and 7 MiB for 5 or more. OWASP counts these as equally strong.
type Params struct {
	// Memory is what one hash holds while it runs, in KiB. Its key in a
	// configuration file names the unit, since a value meant as MiB would
	// give a weak hash.
	Memory uint32 `config:"memory_kib"`
	// Iterations is the number of passes over the memory.
	Iterations uint32 `config:"iterations"`
	// Parallelism is the number of lanes, which are computed at once.
	Parallelism uint8 `config:"parallelism"`
	// SaltLength is the length of the random salt, in bytes.
	SaltLength uint32 `config:"salt_length"`
	// KeyLength is the length of the hash, in bytes.
	KeyLength uint32 `config:"key_length"`
}

// DefaultParams provides reasonable interactive defaults
// (≈64 MiB, 3 iterations, parallelism 4). A zero field of a Params takes its
// value from here.
var DefaultParams = &Params{
	Memory:      64 * 1024,
	Iterations:  3,
	Parallelism: 4,
	SaltLength:  16,
	KeyLength:   32,
}

// The floors of Params, in bytes. RFC 9106 recommends a 128-bit salt for
// password hashing, and a key of 128 bits or more.
const (
	minSaltLength = 16
	minKeyLength  = 16
)

// WithDefaults returns p with each zero field set to the value of
// DefaultParams. A nil p has only zero fields.
func (p *Params) WithDefaults() Params {
	out := *DefaultParams
	if p != nil {
		if p.Memory != 0 {
			out.Memory = p.Memory
		}
		if p.Iterations != 0 {
			out.Iterations = p.Iterations
		}
		if p.Parallelism != 0 {
			out.Parallelism = p.Parallelism
		}
		if p.SaltLength != 0 {
			out.SaltLength = p.SaltLength
		}
		if p.KeyLength != 0 {
			out.KeyLength = p.KeyLength
		}
	}
	return out
}

// checked returns p with its defaults set (WithDefaults). A value under a
// floor is a configuration error, reported when the hasher is built and not
// at the first sign-in: argon2 panics on zero iterations or a zero key
// length, hashes without a salt on a zero salt length, and silently raises a
// memory under 8 KiB per lane, so the hash string would not say what ran.
func (p *Params) checked() (*Params, error) {
	out := p.WithDefaults()

	var problem string
	switch {
	case out.SaltLength < minSaltLength:
		problem = fmt.Sprintf("SaltLength %d is under %d bytes", out.SaltLength, minSaltLength)
	case out.KeyLength < minKeyLength:
		problem = fmt.Sprintf("KeyLength %d is under %d bytes", out.KeyLength, minKeyLength)
	case out.Memory < 8*uint32(out.Parallelism):
		problem = fmt.Sprintf("Memory %d KiB is under 8 KiB for each of the %d lanes", out.Memory, out.Parallelism)
	default:
		return &out, nil
	}
	return nil, errs.NewConfigurationError("crypto.Params", "the password hash params are invalid: "+problem, nil)
}

// PasswordLimit bounds the password hashes that run at once in one process.
// An Argon2id hash holds Params.Memory for as long as it runs, 64 MiB with
// DefaultParams, so without a bound a burst of sign-ins can exhaust the
// process's memory before a rate limit refuses a request.
//
// A Hash or Verify call over the bound waits for a running hash to finish.
// A call that waits longer than MaxWait fails with an error of category
// errs.CategoryUnavailable and code errs.CodeServerBusy, whose RetryAfter is
// MaxWait. Over HTTP it is a 503 with a Retry-After header. A call whose
// context ends while it waits returns the context's error. A hash that has
// started runs to the end.
//
// The bound holds per process: each replica of a deployment has its own. A
// configuration file can hold it as a section.
type PasswordLimit struct {
	// MaxConcurrent is how many hashes made with the hasher's Params may run
	// at once. Zero means a default, set when the hasher is built. It is
	// runtime.GOMAXPROCS(0) when the Go runtime has no memory limit. With one,
	// set by GOMEMLIMIT or debug.SetMemoryLimit, the running hashes hold at
	// most half of it: the default is the limit divided by twice
	// Params.Memory, at least 1 and at most runtime.GOMAXPROCS(0).
	// Verifying a stored hash that was made with more memory than
	// Params.Memory counts for more than one hash, so the memory the running
	// hashes hold stays within MaxConcurrent × Params.Memory.
	MaxConcurrent int `config:"max_concurrent"`

	// MaxWait is how long a call waits for its turn. Zero means two seconds.
	MaxWait time.Duration `config:"max_wait"`
}

const defaultPasswordMaxWait = 2 * time.Second

// check reports a negative field as a configuration error, so that it fails
// when the hasher is built and not at the first sign-in.
func (l PasswordLimit) check() error {
	if l.MaxConcurrent < 0 || l.MaxWait < 0 {
		return errs.NewConfigurationError("crypto.PasswordLimit",
			fmt.Sprintf("the password limit is invalid: MaxConcurrent %d, MaxWait %s", l.MaxConcurrent, l.MaxWait), nil)
	}
	return nil
}

// withDefaults returns l with its zero fields filled in. hashKiB is the
// memory of one hash made with the hasher's Params. l has passed check.
func (l PasswordLimit) withDefaults(hashKiB uint32, process processLimits) PasswordLimit {
	if l.MaxConcurrent == 0 {
		l.MaxConcurrent = defaultMaxConcurrent(hashKiB, process)
	}
	if l.MaxWait == 0 {
		l.MaxWait = defaultPasswordMaxWait
	}
	return l
}

// processLimits is what the default of PasswordLimit.MaxConcurrent depends
// on. A test passes its own, so that none changes the process's settings.
type processLimits struct {
	// procs is runtime.GOMAXPROCS(0).
	procs int
	// memory is the Go runtime's memory limit in bytes, math.MaxInt64 when
	// it has none.
	memory int64
}

// currentProcessLimits reads the limits of this process. Go doesn't set its
// memory limit from a container's: GOMEMLIMIT or debug.SetMemoryLimit does.
// See ADR-0019.
func currentProcessLimits() processLimits {
	return processLimits{procs: runtime.GOMAXPROCS(0), memory: debug.SetMemoryLimit(-1)}
}

// defaultMaxConcurrent returns the default bound for hashes of hashKiB each:
// procs without a memory limit, and otherwise as many as fit in half of the
// limit, at least 1 and at most procs. The other half is for the rest of the
// process, and for the memory of finished hashes that the garbage collector
// hasn't freed yet.
func defaultMaxConcurrent(hashKiB uint32, process processLimits) int {
	if process.memory == math.MaxInt64 {
		return process.procs
	}
	hash := max(int64(hashKiB), 1) * 1024
	return int(min(int64(process.procs), max(1, process.memory/2/hash)))
}

// Argon2idHasher implements PasswordHasher using Argon2id + PHC string format.
// It bounds the hashes that run at once as its PasswordLimit says, and
// traces each Hash and Verify under the caller's context.
type Argon2idHasher struct {
	params *Params
	km     KeyManager
	tel    *telemetry.Telemetry

	// room is the memory, in KiB, that running hashes may hold together:
	// MaxConcurrent × Params.Memory. A hash takes the memory it is made
	// with, which for Verify is the stored hash's, so the bound holds while
	// hashes made with older params remain in the database. Nothing rehashes
	// them at sign-in yet. See ADR-0010.
	room     *semaphore.Weighted
	roomSize int64
	maxWait  time.Duration
}

// NewArgon2idHasher returns a hasher that uses the supplied parameters and
// bounds its concurrent hashes with limit. If params is nil, DefaultParams
// is used, and a zero field of params takes DefaultParams' value. The hasher
// keeps a copy, so a later change to params does not reach it. tel may be
// nil. Params under their floors (see [Params]) and a negative field of
// limit are configuration errors.
func NewArgon2idHasher(params *Params, limit PasswordLimit, km KeyManager, tel *telemetry.Telemetry) (*Argon2idHasher, error) {
	return newArgon2idHasher(params, limit, km, tel, currentProcessLimits())
}

// newArgon2idHasher is NewArgon2idHasher with the process's limits as a
// parameter.
func newArgon2idHasher(params *Params, limit PasswordLimit, km KeyManager, tel *telemetry.Telemetry, process processLimits) (*Argon2idHasher, error) {
	params, err := params.checked()
	if err != nil {
		return nil, err
	}
	if err := limit.check(); err != nil {
		return nil, err
	}
	limit = limit.withDefaults(params.Memory, process)
	size := int64(limit.MaxConcurrent) * max(int64(params.Memory), 1)
	return &Argon2idHasher{
		params:   params,
		km:       km,
		tel:      telemetry.OrDefault(tel),
		room:     semaphore.NewWeighted(size),
		roomSize: size,
		maxWait:  limit.MaxWait,
	}, nil
}

// Hash produces a PHC-formatted Argon2id hash of the password. It waits for
// room as the hasher's PasswordLimit says.
func (h *Argon2idHasher) Hash(ctx context.Context, password string) (hash string, err error) {
	ctx, span := h.tel.StartSpan(ctx, telemetry.SpanPasswordHash, nil)
	defer func() { telemetry.FinishSpan(span, err) }()

	pepper, version, err := h.km.Current(KeyPurposePasswordHash)
	if err != nil {
		return "", fmt.Errorf("get current pepper: %w", err)
	}

	salt := make([]byte, h.params.SaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}

	// Derive a peppered password (HMAC-SHA256) before Argon2.
	peppered := hmacSHA256(pepper, []byte(password))

	key, err := h.deriveKey(ctx, "Argon2idHasher.Hash", peppered, salt, h.params)
	if err != nil {
		return "", err
	}

	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Key := base64.RawStdEncoding.EncodeToString(key)

	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d,kv=%d$%s$%s",
		argon2.Version,
		h.params.Memory,
		h.params.Iterations,
		h.params.Parallelism,
		version,
		b64Salt,
		b64Key,
	), nil
}

// Verify performs a constant-time comparison of the password against the
// stored PHC hash. It returns false for any malformed hash or mismatch. It
// waits for room as the hasher's PasswordLimit says, for the memory the
// stored hash was made with.
func (h *Argon2idHasher) Verify(ctx context.Context, hash, password string) (ok bool, err error) {
	ctx, span := h.tel.StartSpan(ctx, telemetry.SpanPasswordVerify, nil)
	defer func() { telemetry.FinishSpan(span, err) }()

	params, keyVersion, salt, key, err := decodeHash(hash)
	if err != nil {
		return false, err
	}

	pepper, err := h.km.GetByVersion(KeyPurposePasswordHash, keyVersion)
	if err != nil {
		return false, err
	}

	peppered := hmacSHA256(pepper, []byte(password))

	otherKey, err := h.deriveKey(ctx, "Argon2idHasher.Verify", peppered, salt, params)
	if err != nil {
		return false, err
	}

	return subtle.ConstantTimeCompare(key, otherKey) == 1, nil
}

// deriveKey runs Argon2id with params once there is room for it. The room
// is given back by a defer, so a panic in argon2 does not keep it. The
// hasher's own params can't cause one (Params.checked); a stored hash
// whose params were edited in the database can.
func (h *Argon2idHasher) deriveKey(ctx context.Context, op string, password, salt []byte, params *Params) ([]byte, error) {
	release, err := h.acquire(ctx, op, params.Memory)
	if err != nil {
		return nil, err
	}
	defer release()
	return argon2.IDKey(password, salt, params.Iterations, params.Memory, params.Parallelism, params.KeyLength), nil
}

// acquire waits for room for a hash of memory KiB, for at most maxWait and
// while ctx lasts, and returns the function that gives the room back. The
// semaphore serves waiters in order, so a large hash is not overtaken by
// small ones.
func (h *Argon2idHasher) acquire(ctx context.Context, op string, memory uint32) (release func(), err error) {
	// A stored hash that needs more than the whole room takes all of it: a
	// larger request would wait until its deadline every time.
	n := min(max(int64(memory), 1), h.roomSize)
	release = func() { h.room.Release(n) }
	if h.room.TryAcquire(n) {
		h.observeWait(ctx, 0)
		return release, nil
	}

	start := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, h.maxWait)
	defer cancel()
	err = h.room.Acquire(waitCtx, n)
	h.observeWait(ctx, time.Since(start))
	switch {
	case err == nil:
		return release, nil
	case ctx.Err() != nil:
		// The caller gave up, or its deadline passed: nobody waits for a
		// busy answer.
		return nil, fmt.Errorf("%s: wait for room to hash: %w", op, ctx.Err())
	default:
		if h.tel.MetricsEnabled() {
			h.tel.Count(ctx, telemetry.MetricPasswordBusy, nil)
		}
		return nil, errs.NewServerBusy(op, h.maxWait)
	}
}

func (h *Argon2idHasher) observeWait(ctx context.Context, waited time.Duration) {
	if h.tel.MetricsEnabled() {
		h.tel.Metrics.Histogram(ctx, telemetry.MetricPasswordWait, waited.Seconds(), nil)
	}
}

// KeyVersionMark returns ",kv=<version>$": the end of the parameters of a
// hash made under version, which the salt and the key, in unpadded base64,
// can't contain. A hash made under another version, such as 10 for 1,
// doesn't contain it.
func (h *Argon2idHasher) KeyVersionMark(version int) string {
	return fmt.Sprintf(",kv=%d$", version)
}

// NeedsRehash reports whether the stored hash used weaker Argon2 parameters
// than the current ones, or a pepper version other than the current one. A
// newer version counts too: after a rotation is rolled back, hashes made
// under the version that left current move back to it.
func (h *Argon2idHasher) NeedsRehash(hash string) bool {
	params, keyVersion, _, _, err := decodeHash(hash)
	if err != nil {
		return true
	}

	_, currentVersion, err := h.km.Current(KeyPurposePasswordHash)
	if err != nil {
		return true
	}

	return keyVersion != currentVersion ||
		params.Memory < h.params.Memory ||
		params.Iterations < h.params.Iterations ||
		params.Parallelism < h.params.Parallelism ||
		params.KeyLength < h.params.KeyLength
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func decodeHash(encoded string) (params *Params, keyVersion int, salt, key []byte, err error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 {
		return nil, 0, nil, nil, errors.New("invalid hash format")
	}
	if parts[1] != "argon2id" {
		return nil, 0, nil, nil, errors.New("unsupported algorithm")
	}

	var version int
	if _, err = fmt.Sscanf(parts[2], "v=%d", &version); err != nil {
		return nil, 0, nil, nil, err
	}
	if version != argon2.Version {
		return nil, 0, nil, nil, errors.New("incompatible argon2 version")
	}

	params = &Params{}
	// Accept both old format (no kv) and new format (with kv=).
	n, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d,kv=%d",
		&params.Memory, &params.Iterations, &params.Parallelism, &keyVersion)
	if err != nil || n != 4 {
		// fallback for hashes created without a key version
		if _, err = fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d",
			&params.Memory, &params.Iterations, &params.Parallelism); err != nil {
			return nil, 0, nil, nil, err
		}
		keyVersion = 0 // treat as unversioned / legacy
	}

	salt, err = base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return nil, 0, nil, nil, err
	}
	key, err = base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return nil, 0, nil, nil, err
	}

	params.SaltLength = uint32(len(salt))
	params.KeyLength = uint32(len(key))
	return params, keyVersion, salt, key, nil
}
