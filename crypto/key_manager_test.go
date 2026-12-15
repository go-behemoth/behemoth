package crypto

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
)

// Helper function to create hex-encoded secrets for testing
func hexSecret(data []byte) string {
	return hex.EncodeToString(data)
}

// Helper to create test secrets
func createTestSecrets(versions ...int) map[int]string {
	secrets := make(map[int]string)
	for _, v := range versions {
		// Create deterministic key material: "key-v{version}" repeated to meet min length
		key := []byte("key-v" + string(rune('0'+v)))
		// Pad to at least minSecretBytes (assuming 32 bytes min)
		for len(key) < 32 {
			key = append(key, key...)
		}
		secrets[v] = hexSecret(key[:32])
	}
	return secrets
}

func TestNewDefaultKeyManager(t *testing.T) {
	tests := []struct {
		name        string
		cfg         KeyManagerConfig
		source      SecretSource
		expectError bool
		errContains string
	}{
		{
			name:        "valid initialization",
			cfg:         KeyManagerConfig{},
			source:      NewSecretSource(nil),
			expectError: false,
		},
		{
			name:        "no secrets",
			cfg:         KeyManagerConfig{},
			source:      NewSecretSource(&TestParam{EmptySecret: true}),
			expectError: true,
		},
		{
			name:        "current version not in secrets",
			cfg:         KeyManagerConfig{},
			source:      NewSecretSource(&TestParam{NoCurrent: true}),
			expectError: true,
			errContains: "current version",
		},
		{
			name:        "invalid hex in secret",
			cfg:         KeyManagerConfig{},
			source:      NewSecretSource(&TestParam{InvalidHex: true}),
			expectError: true,
			errContains: "not valid hex",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			km, err := NewDefaultKeyManager(t.Context(), tt.cfg, tt.source, tel)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				assert.Nil(t, km)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, km)
			}
		})
	}
}

// A source whose first load fails stops the key manager, with an error that
// holds the source's own message, since that message names what an operator
// has to fix.
func TestNewDefaultKeyManager_ReportsTheSourcesError(t *testing.T) {
	cause := errors.New("/run/secrets/behemoth/1 has mode 0644")
	km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{}, failingSource{cause}, tel)
	assert.Nil(t, km)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.EqualError(t, err, "KeyManager.Load: initial secret load failed: /run/secrets/behemoth/1 has mode 0644")
	assert.ErrorIs(t, err, cause)
}

// failingSource is a SecretSource whose every load returns err.
type failingSource struct{ err error }

func (s failingSource) Load(context.Context) (map[int]string, int, error) { return nil, 0, s.err }

// A master secret has at least 32 bytes, in every version. MinSecretBytes
// can raise that floor. An empty secret gets an error that says it is
// empty. A nonzero MinSecretBytes under 32, negative included, is a
// configuration error, and the source is not loaded.
func TestNewDefaultKeyManager_SecretFloor(t *testing.T) {
	source := func(size int) StaticSecretSource {
		return StaticSecretSource{Secrets: map[int]string{1: hex.EncodeToString(bytes.Repeat([]byte{7}, size))}, Current: 1}
	}
	for name, tc := range map[string]struct {
		min, size int
		want      string // the error, or "" for none
	}{
		"32 bytes":             {0, 32, ""},
		"31 bytes":             {0, 31, "KeyManager.Load: version 1 is 31 bytes, need >= 32"},
		"an empty secret":      {0, 0, "KeyManager.Load: version 1 is empty"},
		"empty, with a floor":  {64, 0, "KeyManager.Load: version 1 is empty"},
		"a floor of 32":        {32, 32, ""},
		"a raised floor":       {64, 64, ""},
		"under a raised floor": {64, 63, "KeyManager.Load: version 1 is 63 bytes, need >= 64"},
	} {
		km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{MinSecretBytes: tc.min}, source(tc.size), tel)
		if tc.want == "" {
			assert.NoError(t, err, name)
			assert.NotNil(t, km, name)
			continue
		}
		assert.Nil(t, km, name)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.EqualError(t, err, tc.want, name)
	}

	for _, floor := range []int{-1, 1, 16, 31} {
		src := &countingSource{}
		km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{MinSecretBytes: floor}, src, tel)
		assert.Nil(t, km, "MinSecretBytes %d", floor)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "MinSecretBytes %d: %v", floor, err)
		assert.EqualError(t, err, fmt.Sprintf("crypto.KeyManagerConfig: MinSecretBytes %d is under 32: "+
			"a master secret has at least 32 bytes, and MinSecretBytes can only raise that", floor))
		assert.Zero(t, src.loads, "MinSecretBytes %d: the source is not loaded", floor)
	}
}

// An update with a secret under the floor is refused whole, as at the
// first load, and the key manager keeps its secrets and current version.
// A raised floor holds for updates too, and an empty secret gets the same
// error as at the first load.
func TestDefaultKeyManager_RefusesAShortSecretInAnUpdate(t *testing.T) {
	secret := func(b byte, size int) string { return hex.EncodeToString(bytes.Repeat([]byte{b}, size)) }
	for name, tc := range map[string]struct {
		min, held, short int
		want             string // the reason in the Error line
	}{
		"the default floor": {0, 32, 31, "version 2 is 31 bytes, need >= 32"},
		"a raised floor":    {64, 64, 63, "version 2 is 63 bytes, need >= 64"},
		"an empty secret":   {0, 32, 0, "version 2 is empty"},
	} {
		tel, rec := telemetrytest.New()
		km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{MinSecretBytes: tc.min},
			StaticSecretSource{Secrets: map[int]string{1: secret(1, tc.held)}, Current: 1}, tel)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		km.applyUpdate(map[int]string{1: secret(1, tc.held), 2: secret(2, tc.short)}, 2)

		assert.Equal(t, 1, km.CurrentVersion(), name)
		assert.Equal(t, []int{1}, km.Versions(), name)
		lines := rec.Logger.At(slog.LevelError)
		if assert.Len(t, lines, 1, name) {
			assert.Equal(t, "rejected invalid secret rotation update", lines[0].Message, name)
			assert.Contains(t, fmt.Sprint(lines[0].Fields), tc.want, name)
		}
	}
}

// countingSource counts the times it is loaded, and gives no secrets.
type countingSource struct{ loads int }

func (s *countingSource) Load(context.Context) (map[int]string, int, error) {
	s.loads++
	return nil, 0, nil
}

func TestDefaultKeyManager_Current(t *testing.T) {
	cfg := KeyManagerConfig{}

	km, err := NewDefaultKeyManager(t.Context(), cfg, NewSecretSource(&TestParam{Len: 2}), tel)
	assert.NoError(t, err)

	key, version, err := km.Current(KeyPurposeTokenHash)
	assert.NoError(t, err)
	assert.Equal(t, 2, version)
	assert.NotEmpty(t, key)

	// Test retrieving version 1 (historical)
	key1, err := km.GetByVersion(KeyPurposeCookieSign, 1)
	assert.NoError(t, err)
	assert.NotEmpty(t, key1)

	// Test retrieving version 2 (current)
	key2, err := km.GetByVersion(KeyPurposeCookieSign, 2)
	assert.NoError(t, err)
	assert.NotEmpty(t, key2)

	// Test version doesn't exist
	_, err = km.GetByVersion(KeyPurposeCookieSign, 99)
	assert.Error(t, err)
}

func TestDefaultKeyManager_SameSecretRegeneratesSameKey(t *testing.T) {
	// First instance
	cfg1 := KeyManagerConfig{}

	km1, err := NewDefaultKeyManager(t.Context(), cfg1, NewSecretSource(&TestParam{Len: 1}), tel)
	assert.NoError(t, err)

	key1, version1, err := km1.Current(KeyPurposeTokenHash)
	assert.NoError(t, err)
	assert.Equal(t, 1, version1)

	// Second instance with same secret
	cfg2 := KeyManagerConfig{}

	km2, err := NewDefaultKeyManager(t.Context(), cfg2, NewSecretSource(&TestParam{Len: 1}), tel)
	assert.NoError(t, err)

	key2, version2, err := km2.Current(KeyPurposeTokenHash)
	assert.NoError(t, err)
	assert.Equal(t, 1, version2)

	// Keys should be identical
	assert.Equal(t, key1, key2, "Same secret should produce same key")
}

func TestDefaultKeyManager_DifferentSecretProducesDifferentKey(t *testing.T) {
	cfg1 := KeyManagerConfig{}

	km1, err := NewDefaultKeyManager(t.Context(), cfg1, NewSecretSource(&TestParam{Len: 1}), tel)
	assert.NoError(t, err)

	key1, _, err := km1.Current(KeyPurposeTokenHash)
	assert.NoError(t, err)

	cfg2 := KeyManagerConfig{}

	km2, err := NewDefaultKeyManager(t.Context(), cfg2, NewSecretSource(&TestParam{Len: 2}), tel)
	assert.NoError(t, err)

	key2, _, err := km2.Current(KeyPurposeTokenHash)
	assert.NoError(t, err)

	// Keys should be different
	assert.NotEqual(t, key1, key2, "Different secrets should produce different keys")
}

// func TestDefaultKeyManager_Caching(t *testing.T) {
// 	cfg := KeyManagerConfig{
// 		Secrets: map[int]string{
// 			1: hex32("cached-secret"),
// 		},
// 		CurrentVersion: 1,
// 	}

// 	km, err := NewDefaultKeyManager(cfg)
// 	require.NoError(t, err)

// 	// First call - should compute
// 	key1, version1, err := km.Current(KeyPurposeTokenHash)
// 	require.NoError(t, err)

// 	// Second call - should return cached
// 	key2, version2, err := km.Current(KeyPurposeTokenHash)
// 	require.NoError(t, err)

// 	// Should be identical and cached
// 	assert.Equal(t, key1, key2)
// 	assert.Equal(t, version1, version2)
// }

func TestDefaultKeyManager_ConcurrentAccess(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping concurrent test in short mode")
	}

	cfg := KeyManagerConfig{}

	km, err := NewDefaultKeyManager(t.Context(), cfg, NewSecretSource(nil), tel)
	assert.NoError(t, err)

	const goroutines = 50
	errChan := make(chan error, goroutines*2)

	for range goroutines {
		// Concurrent Current calls
		go func() {
			_, _, err := km.Current(KeyPurposeTokenHash)
			errChan <- err
		}()

		// Concurrent GetByVersion calls
		go func() {
			_, err := km.GetByVersion(KeyPurposeTokenHash, 1)
			errChan <- err
		}()
	}

	// Collect results
	for range goroutines * 2 {
		err := <-errChan
		assert.NoError(t, err)
	}
}

// While rotations run, every key Current returns is the key of the version
// it returns with it. Current reads the current version once, under the
// lock; reading it twice could pair one version's key with the other's
// number, and a signature would name a key that did not make it. Run with
// -race, the test also catches an unlocked read.
func TestDefaultKeyManager_CurrentDuringRotation(t *testing.T) {
	secrets := createTestSecrets(1, 2)
	km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{}, StaticSecretSource{Secrets: secrets, Current: 1}, tel)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
				km.applyUpdate(secrets, 1+i%2)
			}
		}
	}()
	for range 20000 {
		key, version, err := km.Current(KeyPurposeTokenHash)
		if err != nil {
			t.Fatal(err)
		}
		want, err := km.GetByVersion(KeyPurposeTokenHash, version)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(key, want) {
			t.Fatalf("Current returned version %d with another version's key", version)
		}
	}
	close(done)
	<-stopped
}

// An update that changes nothing, such as a poll that found the same
// secrets, is not a rotation: it is neither logged nor audited. A new
// current version and a new secret are.
func TestDefaultKeyManager_UpdateThatChangesNothing(t *testing.T) {
	tel, rec := telemetrytest.New()
	secrets := createTestSecrets(1, 2)
	km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{}, StaticSecretSource{Secrets: secrets, Current: 2}, tel)
	if err != nil {
		t.Fatal(err)
	}
	rotations := func() int { return len(rec.Audit.OfType(telemetry.AuditSecretRotated)) }

	km.applyUpdate(secrets, 2)
	km.applyUpdate(map[int]string{2: secrets[2]}, 2)
	assert.Zero(t, rotations(), "the same secrets, or fewer of them")

	km.applyUpdate(secrets, 1)
	assert.Equal(t, 1, rotations(), "another current version")
	assert.Equal(t, 1, km.CurrentVersion())

	km.applyUpdate(createTestSecrets(1, 2, 3), 1)
	assert.Equal(t, 2, rotations(), "a new secret")
	assert.Equal(t, []int{1, 2, 3}, km.Versions())

	applied := 0
	for _, line := range rec.Logger.Entries() {
		if line.Message == "secret rotation applied" {
			applied++
		}
	}
	assert.Equal(t, 2, applied)
}

// An update that gives a version the key manager holds another secret is
// refused whole and logged at Error, even when it also adds a version or
// moves the current one: the manager keeps its secrets and the keys derived
// from them. A version names one secret for good.
func TestDefaultKeyManager_RefusesANewSecretForAHeldVersion(t *testing.T) {
	tel, rec := telemetrytest.New()
	secrets := createTestSecrets(1, 2)
	km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{}, StaticSecretSource{Secrets: secrets, Current: 2}, tel)
	if err != nil {
		t.Fatal(err)
	}
	before, err := km.GetByVersion(KeyPurposeTokenHash, 2)
	if err != nil {
		t.Fatal(err)
	}
	other := createTestSecrets(7)[7]

	for name, update := range map[string]struct {
		secrets map[int]string
		current int
	}{
		"version 2 changed":                        {map[int]string{1: secrets[1], 2: other}, 2},
		"version 2 changed, version 3 added":       {map[int]string{1: secrets[1], 2: other, 3: createTestSecrets(3)[3]}, 3},
		"version 1 changed, the current moved":     {map[int]string{1: other, 2: secrets[2]}, 1},
		"version 2 changed, only it in the update": {map[int]string{2: other}, 2},
	} {
		rec.Logger.Reset()
		km.applyUpdate(update.secrets, update.current)

		assert.Equal(t, 2, km.CurrentVersion(), name)
		assert.Equal(t, []int{1, 2}, km.Versions(), name)
		key, err := km.GetByVersion(KeyPurposeTokenHash, 2)
		assert.NoError(t, err, name)
		assert.Equal(t, before, key, "%s: the derived key is the held secret's", name)

		lines := rec.Logger.At(slog.LevelError)
		if assert.Len(t, lines, 1, name) {
			assert.Equal(t, "rejected invalid secret rotation update", lines[0].Message)
			assert.Contains(t, fmt.Sprint(lines[0].Fields), "never changes", name)
			assert.NotContains(t, fmt.Sprint(lines[0].Fields), other, "%s: the line does not carry the secret", name)
		}
	}
	assert.Empty(t, rec.Audit.OfType(telemetry.AuditSecretRotated), "no rotation took effect")

	km.applyUpdate(createTestSecrets(1, 2, 3), 3)
	assert.Equal(t, 3, km.CurrentVersion(), "an update that only adds a version is applied")
}

// OnRotation's functions run after each rotation that is applied, in the
// order they were given, with the versions it added in ascending order and
// the current version. They see the rotation in place, and can read the key
// manager, which holds no lock while they run. Each gets its own copy of the
// added versions. An update that changes nothing, or that is refused, calls
// none.
func TestDefaultKeyManager_OnRotation(t *testing.T) {
	held := createTestSecrets(1, 2)
	km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{}, StaticSecretSource{Secrets: held, Current: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	type call struct {
		name     string
		added    []int
		current  int
		seen     int   // km.CurrentVersion() in the call
		versions []int // km.Versions() in the call
	}
	var calls []call
	listen := func(name string) func([]int, int) {
		return func(added []int, current int) {
			calls = append(calls, call{name, slices.Clone(added), current, km.CurrentVersion(), km.Versions()})
			for i := range added {
				added[i] = -1 // the next function's copy keeps its values
			}
		}
	}
	km.OnRotation(listen("first"))
	km.OnRotation(nil)
	km.OnRotation(listen("second"))

	apply := func(secrets map[int]string, current int) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			km.applyUpdate(secrets, current)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("applyUpdate did not return: a function ran under the lock")
		}
	}
	three := createTestSecrets(1, 2, 3)
	// Nothing changes.
	apply(held, 2)
	// Version 3 is added, then the current version moves back to 1.
	apply(three, 3)
	apply(three, 1)
	// Refused: version 1 gets another secret, then one that isn't hex.
	apply(map[int]string{1: createTestSecrets(7)[7], 2: three[2], 3: three[3]}, 3)
	apply(map[int]string{1: three[1], 6: "not hex"}, 6)
	// Versions 4 and 5 are added.
	apply(createTestSecrets(1, 2, 3, 4, 5), 5)

	assert.Equal(t, []call{
		{"first", []int{3}, 3, 3, []int{1, 2, 3}},
		{"second", []int{3}, 3, 3, []int{1, 2, 3}},
		{"first", nil, 1, 1, []int{1, 2, 3}},
		{"second", nil, 1, 1, []int{1, 2, 3}},
		{"first", []int{4, 5}, 5, 5, []int{1, 2, 3, 4, 5}},
		{"second", []int{4, 5}, 5, 5, []int{1, 2, 3, 4, 5}},
	}, calls)
}

// Versions are numbered from 1. A version under 1 is a configuration error
// at the first load, and an update that holds one is refused whole and
// logged at Error, like any invalid update.
func TestDefaultKeyManager_RefusesAVersionUnder1(t *testing.T) {
	for name, secrets := range map[string]map[int]string{
		"version 0":      createTestSecrets(1),
		"a negative one": createTestSecrets(1),
	} {
		bad := 0
		if name == "a negative one" {
			bad = -1
		}
		secrets[bad] = secrets[1]
		_, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{}, StaticSecretSource{Secrets: secrets, Current: 1}, nil)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, "under 1", name)
	}

	tel, rec := telemetrytest.New()
	km, err := NewDefaultKeyManager(t.Context(), KeyManagerConfig{}, StaticSecretSource{Secrets: createTestSecrets(1), Current: 1}, tel)
	if err != nil {
		t.Fatal(err)
	}
	update := createTestSecrets(1, 2)
	update[0] = update[2]
	km.applyUpdate(update, 2)
	assert.Equal(t, 1, km.CurrentVersion())
	assert.Equal(t, []int{1}, km.Versions())
	lines := rec.Logger.At(slog.LevelError)
	if assert.Len(t, lines, 1) {
		assert.Contains(t, fmt.Sprint(lines[0].Fields), "under 1")
	}
}

// Benchmark tests
func BenchmarkDefaultKeyManager_Current(b *testing.B) {

	cfg := KeyManagerConfig{}

	for b.Loop() {
		km, err := NewDefaultKeyManager(b.Context(), cfg, NewSecretSource(nil), tel)
		if err != nil {
			b.Fatal(err)
		}

		_, _, err = km.Current(KeyPurposeTokenHash)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDefaultKeyManager_GetByVersion(b *testing.B) {

	cfg := KeyManagerConfig{}

	for b.Loop() {
		km, err := NewDefaultKeyManager(b.Context(), cfg, NewSecretSource(nil), tel)
		if err != nil {
			b.Fatal(err)
		}

		_, err = km.GetByVersion(KeyPurposeTokenHash, 1)
		if err != nil {
			b.Fatal(err)
		}
	}
}

type MockSecretSource struct {
	secrets map[int]string
	current int
}

type TestParam struct {
	Len         int
	EmptySecret bool
	NoCurrent   bool
	InvalidHex  bool
}

func NewSecretSource(param *TestParam) *MockSecretSource {
	ss := &MockSecretSource{}
	ss.secrets = make(map[int]string)

	targetVersion := 11
	insertInvalidTarget := false
	invalidHex := false

	if param != nil {
		if param.Len > 0 {
			targetVersion = param.Len
		}

		if param.EmptySecret {
			return ss
		} else if param.NoCurrent {
			insertInvalidTarget = true
		} else if param.InvalidHex {
			invalidHex = true
		}
	}

	// valid path

	for i := 1; i <= targetVersion; i++ { // versions are numbered from 1
		if invalidHex {
			ss.secrets[i] = fmt.Sprintf("secretsecretsecretsecretsecretsecret-%d", i)
		} else {
			ss.secrets[i] = hexSecret(fmt.Appendf(nil, "secretsecretsecretsecretsecretsecret-%d", i))
		}
	}
	ss.current = targetVersion

	if insertInvalidTarget {
		// add one to targetVersion so that it's not in the secrets
		ss.current = targetVersion + 1
	}
	return ss
}

func (m *MockSecretSource) Load(ctx context.Context) (map[int]string, int, error) {
	return m.secrets, m.current, nil
}

var tel = telemetry.New(nil, nil, nil)
