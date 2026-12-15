package crypto_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fixtures shared by the tests of the encryptor, the secret hasher, the
// signer, the polling watcher, and the key manager's watch. secretV1 and
// secretV2 are in jwt_test.go.
//
// The known answers in these tests were computed with Python's standard
// library (hmac, hashlib, an HKDF checked against RFC 5869 test case 3) and
// its cryptography package (AES-GCM), not with the code under test.

// waitLimit bounds a wait for something that happens at once when the code
// under test is right. Only a failing test reaches it.
const waitLimit = 5 * time.Second

// rotatingSource is a WatchableSecretSource whose test rotates the secrets.
// rotate hands a state to Watch, which reports it the way a watcher reports a
// change: from Watch's goroutine, one call at a time.
type rotatingSource struct {
	crypto.StaticSecretSource
	t         *testing.T
	rotations chan rotation
}

// rotation is a state rotate hands to Watch. Watch closes applied once the
// key manager's callback has returned.
type rotation struct {
	secrets map[int]string
	current int
	applied chan struct{}
}

func (s *rotatingSource) Watch(ctx context.Context, onUpdate func(map[int]string, int)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-s.rotations:
			onUpdate(r.secrets, r.current)
			close(r.applied)
		}
	}
}

// rotate reports secrets, current being the current version, and returns
// once the key manager that watches s has applied them.
func (s *rotatingSource) rotate(secrets map[int]string, current int) {
	s.t.Helper()
	r := rotation{secrets: secrets, current: current, applied: make(chan struct{})}
	select {
	case s.rotations <- r:
	case <-time.After(waitLimit):
		s.t.Fatal("no key manager watches the source")
	}
	<-r.applied
}

// newKeys returns a key manager over secrets, current being the current
// version, and the source that rotates it. The key manager watches the
// source until the test ends.
func newKeys(t *testing.T, secrets map[int]string, current int) (*crypto.DefaultKeyManager, *rotatingSource) {
	t.Helper()
	src := &rotatingSource{
		StaticSecretSource: crypto.StaticSecretSource{Secrets: secrets, Current: current},
		t:                  t,
		rotations:          make(chan rotation),
	}
	km, err := crypto.NewDefaultKeyManager(t.Context(), crypto.KeyManagerConfig{}, src, nil)
	require.NoError(t, err)
	watchUntilEnd(t, km.Watch)
	return km, src
}

// watchRun is a watch that runs in a goroutine of its own, as Boot runs the
// key manager's.
type watchRun struct {
	done chan struct{} // closed when the watch has returned
	err  error         // what the watch returned, once done is closed
}

// startWatch runs watch on ctx in a new goroutine.
func startWatch(ctx context.Context, watch func(context.Context) error) *watchRun {
	run := &watchRun{done: make(chan struct{})}
	go func() {
		defer close(run.done)
		run.err = watch(ctx)
	}()
	return run
}

// wait returns what the watch returned. It fails the test if the watch has
// not returned within waitLimit.
func (r *watchRun) wait(t *testing.T) error {
	t.Helper()
	waitClosed(t, r.done, "the watch did not return")
	return r.err
}

// watchUntilEnd runs watch on the test's context, which is done when the
// test ends. The test then checks that watch returned nil, as a watch does
// when its context is done.
func watchUntilEnd(t *testing.T, watch func(context.Context) error) {
	t.Helper()
	run := startWatch(t.Context(), watch)
	t.Cleanup(func() {
		assert.NoError(t, run.wait(t), "a watch returns nil when its context is done")
	})
}

// waitClosed waits until ch is closed. It fails the test with msg if ch is
// not closed within waitLimit.
func waitClosed(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(waitLimit):
		t.Fatal(msg)
	}
}

// isClosed reports whether ch is closed, without waiting.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// rotateToV2 rotates a key manager built over secretV1 to secretV2, keeping
// version 1.
func rotateToV2(src *rotatingSource) {
	src.rotate(map[int]string{1: secretV1, 2: secretV2}, 2)
}

// fixedKeys is a KeyManager that returns one key for every purpose and
// version, or fails with err.
type fixedKeys struct {
	key []byte
	err error
}

func (k fixedKeys) Current(crypto.KeyPurpose) ([]byte, int, error)      { return k.key, 1, k.err }
func (k fixedKeys) GetByVersion(crypto.KeyPurpose, int) ([]byte, error) { return k.key, k.err }
func (k fixedKeys) CurrentVersion() int                                 { return 1 }
func (k fixedKeys) Versions() []int                                     { return []int{1} }
func (k fixedKeys) RemoveVersion(int) error                             { return nil }
func (k fixedKeys) OnRotation(func([]int, int))                         {}

// fixedRandom is a Randomizer that returns b, which must be as long as the
// caller asks for, or fails with err.
type fixedRandom struct {
	b   []byte
	err error
}

func (r fixedRandom) SecureRandomBytes(n int) ([]byte, error) {
	if r.err != nil {
		return nil, r.err
	}
	if n != len(r.b) {
		return nil, fmt.Errorf("asked for %d bytes, have %d", n, len(r.b))
	}
	return r.b, nil
}

func (r fixedRandom) SecureRandomString(int) (string, error) {
	return "", errors.New("not used")
}

// securityError asserts that err is a security error with code.
func securityError(t *testing.T, err error, code string, msgAndArgs ...any) {
	t.Helper()
	require.Error(t, err, msgAndArgs...)
	assert.True(t, errs.IsCategory(err, errs.CategorySecurity), "want a security error, got %v", err)
	assert.True(t, errs.IsCode(err, code), "want code %q, got %v", code, err)
}

// errKeys is the failure of a key manager.
var errKeys = errors.New("key manager down")
