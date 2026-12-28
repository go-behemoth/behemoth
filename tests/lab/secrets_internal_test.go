package lab

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/secretsource"
)

// The files are what the kubelet writes: the real source reads them, and each
// change replaces the folder that ..data leads to.
func TestMountedSecrets(t *testing.T) {
	k, err := newSecretKeeper(masterSecrets{Secrets: map[int]string{1: masterSecret()}, Current: 1}, 2, t.TempDir())
	require.NoError(t, err)
	load := func(n int) masterSecrets {
		t.Helper()
		secrets, current, err := secretsource.Dir{Path: k.at(n)}.Load(t.Context())
		require.NoError(t, err)
		return masterSecrets{Secrets: secrets, Current: current}
	}
	assert.Equal(t, k.now, load(1))
	assert.Equal(t, k.now, load(2))
	first, err := os.Readlink(filepath.Join(k.at(1), "..data"))
	require.NoError(t, err)

	k.behind[2] = true
	require.NoError(t, k.change(func(now *masterSecrets) { now.Secrets[2], now.Current = masterSecret(), 2 }))
	assert.Equal(t, k.now, load(1))
	assert.Equal(t, 1, load(2).Current, "it is held back")
	assert.True(t, k.lacks(2, 2))
	require.NoError(t, k.change(func(now *masterSecrets) { delete(now.Secrets, 1) }))
	assert.Equal(t, k.now, load(1))
	assert.Len(t, load(1).Secrets, 1)
	assert.NoFileExists(t, filepath.Join(k.at(1), "1"))
	assert.NoDirExists(t, filepath.Join(k.at(1), first), "the kubelet removes the old folder")
}

// Await notices a replica that doesn't hold what it was given. Use with a version
// that a replica lacks is a fault until Restore.
func TestAwaitNoticesAReplicaThatIsBehind(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	components := chosen.combinations[0]
	components.replicas, components.gateway = 2, gatewayNone
	NeedsSecretManager(&components)
	l.start(components)

	secrets := l.Secrets()
	secrets.HoldBack(2)
	next := secrets.Add()
	assert.False(t, l.faulted(), "nobody uses it yet")
	secrets.Use(next)
	assert.True(t, l.broken())
	secrets.Await()
	l.Restore()
	assert.False(t, l.broken())
	held, err := l.replicas[1].call(t.Context(), controlSecrets, controlRequest{})
	require.NoError(t, err)
	assert.Equal(t, controlAnswer{Versions: []int{1, 2}, Current: 2}, held)

	l.recoveryLimit = time.Second
	l.SecretManager().At("/2").Refuse()
	require.NoError(t, l.secrets.change(func(now *masterSecrets) { now.Current = 1 })) // which replica 2 can't hear of
	err = l.try(func(l *Lab) error { l.Secrets().Await(); return nil })
	assert.ErrorContains(t, err, "replica 2: it uses version 2 of the master secret, and version 1 is the current one")
	l.stopAll(t)
}
