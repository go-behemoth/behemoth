package lab

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A replica in a container has its memory limit, no privileges, and no port that
// other machines reach.
func TestContainer(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	l.start(meeting([]Need{NeedsMemoryLimit(200)}, chosen.combinations[:1])[0])
	l.Client().SignUp(l.NewUser()).MustBeDone()
	replica := l.replicas[0]
	settings, err := docker("inspect", "--format", "{{.HostConfig.Memory}} {{.HostConfig.ReadonlyRootfs}} {{.HostConfig.CapDrop}} {{.HostConfig.SecurityOpt}} {{.HostConfig.PortBindings}}", replica.now.Load().container)
	require.NoError(t, err)
	assert.Equal(t, "209715200 true [ALL] [no-new-privileges] map[]", settings)
	replica.kill()
	assert.Equal(t, "was killed by the lab", replica.exited())
	_, err = docker("inspect", replica.now.Load().container)
	assert.Error(t, err, "the container is removed")
}

// The lab says that a replica ran out of memory. This one can't hold one hash.
func TestContainerOutOfMemory(t *testing.T) {
	mem := 40
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	l.start(meeting([]Need{NeedsMemoryLimit(mem), DefaultHashCost}, chosen.combinations[:1])[0])
	l.TB = &complaints{TB: t} // hears about the answer that did not arrive
	assert.True(t, l.On(1).Client().SignUp(l.NewUser()).Unknown())
	require.Eventually(t, func() bool { return l.replicas[0].exited() != "" }, dockerLimit, 10*time.Millisecond)
	assert.Contains(t, l.replicas[0].exited(), fmt.Sprintf("because it used more memory than its limit of %d MiB", mem))
}

// The timeline holds what happened, in order, and the artifact folder has it
// next to the log of each replica.
func TestArtifacts(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	components := chosen.combinations[0]
	components.replicas, components.gateway = 1, gatewayNone
	l.start(components)
	l.TB = &complaints{TB: t}
	c, u := l.SignedIn()
	l.Database().Refuse()
	c.Session()
	l.Restore()
	c.MustBe(u)
	l.Errorf("two\nlines")
	require.NoError(t, l.replicas[0].stop())
	folder := t.TempDir()
	require.NoError(t, l.saveArtifacts(folder, "the command"))

	text, err := os.ReadFile(filepath.Join(folder, "timeline.txt"))
	require.NoError(t, err)
	rest := string(text)
	for _, want := range []string{
		"the command\n", "replica 1 starts", "replica 1 answers", "asked replica 1: POST /api/auth/sign-in/email: 200, after",
		"the database is unreachable", "the faults end", "GET /api/auth/session: 200", "FAILURE in TestArtifacts: two\n            lines", "replica 1 ended with exit status 0",
	} {
		before, after, found := strings.Cut(rest, want)
		require.True(t, found, "%q in this order, and not only in %s", want, before)
		rest = after
	}
	log, err := os.ReadFile(filepath.Join(folder, "replica-1.log"))
	require.NoError(t, err)
	assert.Contains(t, string(log), logServing)
}

func TestCommandOf(t *testing.T) {
	c := chosen.combinations[0]
	c.kv, c.replicas, c.in, c.gateway = kvRedis, 2, inContainer, "traefik"
	command := commandOf("TestFlows/sql/sqlite,nethttp,redis,replicas=2,container", nil, c, 7)
	assert.Contains(t, command, " ./lab -run '^TestFlows$' -count 1 -artifacts -db "+c.database.Name+" ")
	assert.Contains(t, command, " -kv redis -replicas 2 -in container -gateway traefik -seed 7")
	assert.NotContains(t, command, "-secrets")
	c.rotates, c.secrets = true, secretsFiles
	assert.Contains(t, commandOf("TestMasterSecretRotation", nil, c, 7), " -secrets files")
}
