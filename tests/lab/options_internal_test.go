package lab

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestOptions(t *testing.T) {
	for _, name := range []string{"BEHEMOTH_LAB_DB", "BEHEMOTH_LAB_ROUTER", "BEHEMOTH_LAB_KV"} {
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

	t.Setenv("BEHEMOTH_LAB_DB", "gorm/mysql")
	names, err = choose(t)
	require.NoError(t, err)
	assert.Equal(t, []string{"gorm/mysql,nethttp,none"}, names, "the variable")
	names, err = choose(t, "-db", "sql/postgres")
	require.NoError(t, err)
	assert.Equal(t, []string{"sql/postgres,nethttp,none"}, names, "the flag comes before the variable")
}
