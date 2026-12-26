package lab

import (
	"flag"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/tests/testutils"
)

// choose returns the names of the combinations that the arguments choose.
func choose(t *testing.T, args ...string) ([]string, error) {
	t.Helper()
	options, flags := newOptions(), flag.NewFlagSet("lab", flag.ContinueOnError)
	options.register(flags)
	require.NoError(t, flags.Parse(args))
	found, err := options.combinations()
	var names []string
	for _, c := range found {
		names = append(names, c.name())
	}
	return names, err
}

// A need replaces what the flags chose. A scenario still runs once for each
// combination that is left.
func TestNeeds(t *testing.T) {
	database, _ := databaseNamed("sql/sqlite")
	gin, _ := routerNamed("gin")
	both := []combination{
		{database: database, router: gin, kv: kvNone, replicas: 1, gateway: gatewayNone},
		{database: database, router: gin, kv: kvRedis, replicas: 1, gateway: gatewayNone},
	}
	assert.Len(t, meeting(nil, both), 2)
	met := meeting([]Need{NeedsRedis, NeedsReplicas(2), SessionsLast(time.Minute), MaxConnections(5)}, both)
	require.Len(t, met, 1)
	assert.Equal(t, "sql/sqlite,gin,redis,replicas=2", met[0].name())
	assert.Equal(t, time.Minute, met[0].sessions)
	assert.Equal(t, 5, met[0].connections)

	small := meeting([]Need{NeedsMemoryLimit(280), DefaultHashCost}, both)
	require.Len(t, small, 2)
	assert.Equal(t, "sql/sqlite,gin,none,container", small[0].name())
	assert.Equal(t, limits{memory: 280}, small[0].limits, "every processor")
	assert.True(t, small[0].hashCost)

	both[0].replicas, both[1].replicas = 3, 3
	assert.Equal(t, 3, meeting([]Need{NeedsReplicas(2)}, both)[0].replicas, "more than it needs")
	assert.Equal(t, kvNone, both[0].kv, "the flags' own combinations stay as they were")

	manager, files := both[0], both[0]
	manager.secrets, files.secrets = secretsManager, secretsFiles
	sources := []combination{manager, files}
	assert.Len(t, meeting(nil, sources), 1, "the secrets don't change")
	assert.Len(t, meeting([]Need{NeedsSecretManager}, sources), 1)
	met = meeting([]Need{RotatesSecrets}, sources)
	require.Len(t, met, 2)
	assert.Equal(t, "sql/sqlite,gin,none,replicas=3", met[0].name())
	assert.Equal(t, "sql/sqlite,gin,none,replicas=3,files", met[1].name())
}

func TestOptions(t *testing.T) {
	for _, name := range []string{"BEHEMOTH_LAB_DB", "BEHEMOTH_LAB_ROUTER", "BEHEMOTH_LAB_KV", "BEHEMOTH_LAB_IN", "BEHEMOTH_LAB_GATEWAY", "BEHEMOTH_LAB_SECRETS", variableReplicas} {
		t.Setenv(name, "") // a run may have them set
	}
	names, err := choose(t)
	require.NoError(t, err)
	assert.Equal(t, []string{"sql/sqlite,nethttp,none"}, names, "the defaults need no Docker")

	names, err = choose(t, "-db", "mongo,bun/sqlserver", "-router", "gin", "-kv", "all")
	require.NoError(t, err)
	assert.Equal(t, []string{"bun/sqlserver,gin,none", "bun/sqlserver,gin,redis", "mongo,gin,none", "mongo,gin,redis"}, names)

	names, err = choose(t, "-db", "all", "-router", "all", "-kv", "all")
	require.NoError(t, err)
	assert.Len(t, names, 13*5*2)

	_, err = choose(t, "-db", "sql/sqlserverr")
	assert.ErrorContains(t, err, `-db has no value "sql/sqlserverr": it takes sql/sqlite, gorm/sqlite`)
	_, err = choose(t, "-router", "")
	assert.Error(t, err)

	names, err = choose(t, "-replicas", "3")
	require.NoError(t, err)
	assert.Equal(t, []string{"sql/sqlite,nethttp,none,replicas=3"}, names)
	for _, given := range []string{"0", "two", ""} {
		_, err = choose(t, "-replicas", given)
		assert.ErrorContains(t, err, "it takes a number from 1", given)
	}

	if runtime.GOOS == "linux" {
		names, err = choose(t, "-in", "container")
		require.NoError(t, err)
		assert.Equal(t, []string{"sql/sqlite,nethttp,none,container"}, names)
		names, err = choose(t, "-gateway", "all", "-replicas", "2")
		require.NoError(t, err)
		assert.Equal(t, []string{
			"sql/sqlite,nethttp,none,replicas=2", "sql/sqlite,nethttp,none,nginx,replicas=2",
			"sql/sqlite,nethttp,none,traefik,replicas=2", "sql/sqlite,nethttp,none,haproxy,replicas=2",
		}, names)
	}

	t.Setenv("BEHEMOTH_LAB_DB", "gorm/mysql")
	names, err = choose(t)
	require.NoError(t, err)
	assert.Equal(t, []string{"gorm/mysql,nethttp,none"}, names, "the variable")
	names, err = choose(t, "-db", "sql/postgres")
	require.NoError(t, err)
	assert.Equal(t, []string{"sql/postgres,nethttp,none"}, names, "the flag comes before the variable")
	t.Setenv(variableReplicas, "2")
	names, err = choose(t)
	require.NoError(t, err)
	assert.Equal(t, []string{"gorm/mysql,nethttp,none,replicas=2"}, names)
}

// The nightly workflow names every database and every gateway, since a matrix
// can't ask for them. It has the lab read the master secrets from each source.
func TestNightlyRunHasEveryComponent(t *testing.T) {
	workflow, err := os.ReadFile("../../.github/workflows/scenarios.yml")
	require.NoError(t, err)
	for _, database := range testutils.Databases() {
		assert.Contains(t, string(workflow), "\n        - "+database.Name+"\n")
	}
	for _, gateway := range gateways() {
		assert.Contains(t, string(workflow), "\n          gateway: "+gateway.name+"\n")
	}
	assert.Contains(t, string(workflow), " -secrets all")
}
