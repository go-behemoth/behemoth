package crypto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
	"golang.org/x/crypto/hkdf"
)

// KeyManagerConfig configures [NewDefaultKeyManager]. Its zero value is the
// default.
type KeyManagerConfig struct {
	// MinSecretBytes is the fewest bytes a master secret may have once its
	// hex is decoded. It applies to every version the source gives, at the
	// first load and in every update. Zero means 32, which is also the least
	// it can be. Each derived key is 32 bytes, and one derived from a shorter
	// secret is only as hard to guess as that secret. Any other value under
	// 32, negative included, is a configuration error.
	MinSecretBytes int
}

// minSecretBytes is the size of the keys derived from a master secret, and
// the fewest bytes the secret may have.
const minSecretBytes = 32

// withDefaults returns c with a zero MinSecretBytes set to minSecretBytes,
// or a configuration error when MinSecretBytes is under it.
func (c KeyManagerConfig) withDefaults() (KeyManagerConfig, error) {
	if c.MinSecretBytes == 0 {
		c.MinSecretBytes = minSecretBytes
	}
	if c.MinSecretBytes < minSecretBytes {
		return c, errs.NewConfigurationError("crypto.KeyManagerConfig", fmt.Sprintf(
			"MinSecretBytes %d is under %d: a master secret has at least %d bytes, and MinSecretBytes can only raise that",
			c.MinSecretBytes, minSecretBytes, minSecretBytes), nil)
	}
	return c, nil
}

type derivedKeyCacheKey struct {
	version int
	purpose KeyPurpose
}

type DefaultKeyManager struct {
	mu           sync.RWMutex
	secrets      map[int][]byte
	secretSource SecretSource
	current      int
	cache        map[derivedKeyCacheKey][]byte
	cfg          KeyManagerConfig
	tel          *telemetry.Telemetry
	onRotation   []func(added []int, current int) // OnRotation's functions, in the order given
}

// NewDefaultKeyManager loads source once, with ctx, and returns a key manager over its secrets.
// It doesn't start any watcher process: See [DefaultKeyManager.Watch].
// Before it loads source, it returns a configuration error for a nonzero MinSecretBytes under 32.
// A source that logs and has no telemetry of its own logs through tel ([SourceWithTelemetry]).
func NewDefaultKeyManager(ctx context.Context, cfg KeyManagerConfig, source SecretSource, tel *telemetry.Telemetry) (*DefaultKeyManager, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	// Before tel is named: the source names the component itself.
	source = SourceWithTelemetry(source, tel)
	tel = telemetry.OrDefault(tel).Named("crypto")
	raw, current, err := source.Load(ctx)
	if err != nil {
		// The source's message names what failed, such as a file and its
		// mode, and is what an operator needs to fix it.
		return nil, errs.NewConfigurationError("KeyManager.Load", fmt.Sprintf("initial secret load failed: %v", err), err)
	}

	decoded, err := decodeAndValidate(raw, current, cfg)
	if err != nil {
		return nil, err
	}

	km, err := buildKeyManager(decoded, current, source, cfg, tel)
	if err != nil {
		return nil, err
	}

	return km, nil
}

// Current reads the current version once, under the lock, so that a
// rotation can't pair the key of one version with the number of another.
func (km *DefaultKeyManager) Current(purpose KeyPurpose) (key []byte, version int, err error) {
	version = km.CurrentVersion()
	key, err = km.deriveKey(purpose, version)
	return key, version, err
}

func (km *DefaultKeyManager) GetByVersion(purpose KeyPurpose, version int) (key []byte, err error) {
	return km.deriveKey(purpose, version)
}

func (km *DefaultKeyManager) CurrentVersion() int {
	km.mu.RLock()
	defer km.mu.RUnlock()
	return km.current
}

// Versions implements [KeyManager].
func (km *DefaultKeyManager) Versions() []int {
	km.mu.RLock()
	defer km.mu.RUnlock()
	versions := make([]int, 0, len(km.secrets))
	for v := range km.secrets {
		versions = append(versions, v)
	}
	slices.Sort(versions)
	return versions
}

// Watch follows the key manager's source until ctx is done, and applies each
// new state it reports. It blocks, and returns nil once ctx is done. Over a
// source that is not a [WatchableSecretSource] it returns nil immediately. When
// the source's watch stops with an error, Watch logs a warning and returns
// the error.
func (km *DefaultKeyManager) Watch(ctx context.Context) error {
	if watchable, ok := km.secretSource.(WatchableSecretSource); ok {
		km.tel.Logger.Info(ctx, "secret hot-rotation enabled", nil)

		// Watch is a blocking call
		if err := watchable.Watch(ctx, km.applyUpdate); err != nil {
			km.tel.Logger.Warn(ctx, "the secret watch stopped; rotation will require a restart", telemetry.ErrorFields(err))
			return err
		}
	} else {
		km.tel.Logger.Info(ctx, "secret source does not support hot rotation; rotation requires a restart", nil)
	}

	return nil
}

// Watchable reports whether the key manager's source is a
// [WatchableSecretSource], which Watch then follows. When it is false, Watch
// returns nil at once.
func (km *DefaultKeyManager) Watchable() bool {
	_, ok := km.secretSource.(WatchableSecretSource)
	return ok
}

// decodeAndValidate decodes the secrets a source gave. It returns a
// configuration error when there are none, when current is not among them,
// or when one of them is empty, is not hex, or decodes to fewer bytes than
// cfg.MinSecretBytes. cfg must already have its defaults: a zero
// MinSecretBytes would let a secret of any length through.
// NewDefaultKeyManager sets them, and keeps that cfg for the updates
// applyUpdate checks.
func decodeAndValidate(raw map[int]string, current int, cfg KeyManagerConfig) (map[int][]byte, error) {
	if len(raw) == 0 {
		return nil, errs.NewConfigurationError("KeyManager.Load", "source returned no secrets", nil)
	}

	if _, ok := raw[current]; !ok {
		return nil, errs.NewConfigurationError("KeyManager.Load",
			fmt.Sprintf("current version %d not present among provided secrets", current), nil)
	}

	decoded := make(map[int][]byte, len(raw))
	for version, value := range raw {
		// Versions are numbered from 1, as the file and environment sources
		// read them. The store refuses a version under 1, in ResealColumn
		// and in secret_versions, so one here would seal values that never
		// move and fail every start.
		if version < 1 {
			return nil, errs.NewConfigurationError("KeyManager.Load",
				fmt.Sprintf("version %d is under 1: versions of the master secret are numbered from 1", version), nil)
		}
		// An empty secret would fail the length check too, as a secret of 0
		// bytes. It gets a message of its own because it usually means a
		// variable that was never set.
		if value == "" {
			return nil, errs.NewConfigurationError("KeyManager.Load",
				fmt.Sprintf("version %d is empty", version), nil)
		}
		b, err := hex.DecodeString(value)
		if err != nil {
			return nil, errs.NewConfigurationError("KeyManager.Load",
				fmt.Sprintf("version %d is not valid hex", version), err)
		}
		if len(b) < cfg.MinSecretBytes {
			return nil, errs.NewConfigurationError("KeyManager.Load",
				fmt.Sprintf("version %d is %d bytes, need >= %d", version, len(b), cfg.MinSecretBytes), nil)
		}
		decoded[version] = b
	}

	return decoded, nil
}

func (km *DefaultKeyManager) deriveKey(purpose KeyPurpose, version int) ([]byte, error) {
	ck := derivedKeyCacheKey{version: version, purpose: purpose}

	km.mu.RLock()
	if derived, ok := km.cache[ck]; ok {
		km.mu.RUnlock()
		return derived, nil
	}
	km.mu.RUnlock()

	km.mu.Lock()
	defer km.mu.Unlock()

	// Check again in case it was added while we were waiting for the lock
	if derived, ok := km.cache[ck]; ok {
		return derived, nil
	}

	masterSecret, ok := km.secrets[version]
	if !ok {
		return nil, errs.NewSecurityError("KeyManager.Derive", errs.CodeUnknownKeyVersion,
			fmt.Errorf("no key material for version %d, purpose %q", version, purpose))
	}

	hk := hkdf.New(sha256.New, masterSecret, nil, []byte(purpose))
	derived := make([]byte, 32)
	if _, err := hk.Read(derived); err != nil {
		return nil, errs.NewSecurityError("KeyManager.Derive", "hkdf_failure", err)
	}

	km.cache[ck] = derived
	return derived, nil
}

// applyUpdate is the hot-reload callback. It's triggered either by a watch callback or manually via an admin API.
// It only adds the new keys in secret. It doesn't remove the "old" keys. Removal must be done via the RemoveVersion function.
// It validates the incoming update before applying to the running KeyManager.
//
// A version's secret never changes. An update that gives a version km holds
// another secret is refused whole, like an invalid one: applying it would
// leave everything hashed, signed, or sealed under that version unverifiable
// or unreadable, and the replicas that did not get the update would disagree
// with the ones that did. A new secret gets a new version.
//
// The functions given to OnRotation run once the rotation is in place and
// the lock is released, so they can read km.
func (km *DefaultKeyManager) applyUpdate(rawSecrets map[int]string, newCurrent int) {
	added, notify, applied := km.apply(rawSecrets, newCurrent)
	if !applied {
		return
	}
	for _, fn := range notify {
		fn(slices.Clone(added), newCurrent)
	}
}

// apply is applyUpdate's part under the lock. It reports whether the update
// was applied, the versions it added in ascending order, and the functions
// to call about it.
func (km *DefaultKeyManager) apply(rawSecrets map[int]string, newCurrent int) (added []int, notify []func([]int, int), applied bool) {
	decoded, err := decodeAndValidate(rawSecrets, newCurrent, km.cfg)
	if err != nil {
		km.tel.Logger.Error(context.Background(), "rejected invalid secret rotation update", telemetry.ErrorFields(err))
		return nil, nil, false // old state keeps serving untouched
	}
	km.mu.Lock()
	defer km.mu.Unlock()

	added, changed := km.compare(decoded)
	if len(changed) > 0 {
		err := errs.NewConfigurationError("KeyManager.Update", fmt.Sprintf(
			"the update gives versions %v, which the key manager holds, another secret; a version's secret never changes, so add a new version instead", changed), nil)
		km.tel.Logger.Error(context.Background(), "rejected invalid secret rotation update", telemetry.ErrorFields(err))
		return nil, nil, false
	}
	// A watcher that polls reports what it loaded, changed or not. An update
	// that changes nothing is not a rotation, and is neither logged nor
	// audited.
	if len(added) == 0 && newCurrent == km.current {
		return nil, nil, false
	}

	// Only new versions are written, so the derived keys in the cache stay
	// those of the secrets km holds.
	for _, version := range added {
		km.secrets[version] = decoded[version]
	}

	km.current = newCurrent
	km.tel.Logger.Info(context.Background(), "secret rotation applied", behemoth.M{"newCurrent": newCurrent})
	km.tel.RecordAudit(context.Background(), telemetry.AuditEvent{
		Type: telemetry.AuditSecretRotated, ActorType: telemetry.ActorSystem,
		Metadata: behemoth.M{"current_version": newCurrent},
	})
	return added, slices.Clone(km.onRotation), true
}

// OnRotation registers fn, which km calls after each rotation it applies
// from its source's watch: an update that adds a version or moves the
// current one. fn gets the versions the rotation added, in ascending order,
// and the current version after it. See [KeyManager.OnRotation].
//
// fn runs on the goroutine of the watch, once the rotation is in place and
// km's lock is released, so it can read km. The rotation waits for it, and
// so does the next one. A nil fn is ignored.
func (km *DefaultKeyManager) OnRotation(fn func(added []int, current int)) {
	if fn == nil {
		return
	}
	km.mu.Lock()
	defer km.mu.Unlock()
	km.onRotation = append(km.onRotation, fn)
}

// compare sorts the versions of decoded against the secrets km holds: added
// are the versions km lacks, and changed the ones it holds with another
// value, both in ascending order. The caller holds the lock.
func (km *DefaultKeyManager) compare(decoded map[int][]byte) (added, changed []int) {
	for version, secret := range decoded {
		held, ok := km.secrets[version]
		switch {
		case !ok:
			added = append(added, version)
		case !bytes.Equal(held, secret):
			changed = append(changed, version)
		}
	}
	slices.Sort(added)
	slices.Sort(changed)
	return added, changed
}

// RemoveVersion is explicit secret removal method
// It's impossible to remove the current secret before adding a new one
func (km *DefaultKeyManager) RemoveVersion(version int) error {
	km.mu.Lock()
	defer km.mu.Unlock()

	if version == km.current {
		return errs.NewValidationError("KeyManager.RemoveVersion", "version",
			fmt.Errorf("cannot remove the current key version (%d)", version))
	}

	if _, ok := km.secrets[version]; !ok {
		return errs.NewNotFound("KeyManager.RemoveVersion", "key_version", nil)
	}

	// remove it from the secret map
	delete(km.secrets, version)

	// delete all keys created with the secret
	for k := range km.cache {
		if k.version == version {
			delete(km.cache, k)
		}
	}

	return nil
}

func buildKeyManager(secrets map[int][]byte, current int, source SecretSource, cfg KeyManagerConfig, tel *telemetry.Telemetry) (*DefaultKeyManager, error) {
	if _, ok := secrets[current]; !ok {
		return nil, errs.NewConfigurationError("KeyManager.Build",
			fmt.Sprintf("current version %d missing after decode", current), nil) // defensive; decodeAndValidate already guarantees this
	}

	return &DefaultKeyManager{
		secrets:      secrets,
		current:      current,
		cache:        make(map[derivedKeyCacheKey][]byte),
		secretSource: source,
		cfg:          cfg,
		tel:          tel,
	}, nil
}
