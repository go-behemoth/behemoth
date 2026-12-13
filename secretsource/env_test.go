package secretsource_test

import (
	"testing"

	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vars is an environment of a test, for an Env's or a Variable's Lookup.
type vars map[string]string

func (v vars) lookup(name string) (string, bool) {
	value, ok := v[name]
	return value, ok
}

// envOf returns an Env over the variables SECRETS and CURRENT of v.
func envOf(v vars) secretsource.Env {
	return secretsource.Env{Secrets: "SECRETS", Current: "CURRENT", Lookup: v.lookup}
}

// An Env reads each "<version>:<secret>" entry, ignores the spaces around an
// entry, and returns the version that the other variable names.
func TestEnvReadsTheVersionsAndTheCurrentOne(t *testing.T) {
	src := envOf(vars{"SECRETS": " 1:" + secretV1 + " ,\t2:" + secretV2, "CURRENT": " 2\n"})
	secrets, current, err := src.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, current)
	assert.Equal(t, map[int]string{1: secretV1, 2: secretV2}, secrets)
}

// Without Lookup, an Env reads the process's environment.
func TestEnvReadsTheEnvironmentByDefault(t *testing.T) {
	t.Setenv("BEHEMOTH_TEST_SECRETS", "1:"+secretV1)
	t.Setenv("BEHEMOTH_TEST_SECRET_CURRENT", "1")
	secrets, current, err := secretsource.Env{Secrets: "BEHEMOTH_TEST_SECRETS", Current: "BEHEMOTH_TEST_SECRET_CURRENT"}.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, current)
	assert.Equal(t, map[int]string{1: secretV1}, secrets)
}

// An Env refuses a variable it can't read whole. Each error is a
// configuration error that names the variable, and the entry's version or
// position, and holds no part of a secret.
func TestEnvRefuses(t *testing.T) {
	cases := []struct {
		name string
		src  secretsource.Env
		want []string
	}{
		{"no names", secretsource.Env{}, []string{"Secrets and Current must both name a variable"}},
		{"no name for the current version", secretsource.Env{Secrets: "SECRETS"}, []string{"must both name"}},
		{"versions not set", envOf(vars{"CURRENT": "1"}), []string{"SECRETS is not set"}},
		{"empty versions", envOf(vars{"SECRETS": "", "CURRENT": "1"}), []string{"SECRETS is empty"}},
		{"a trailing comma", envOf(vars{"SECRETS": "1:" + secretV1 + ",", "CURRENT": "1"}), []string{"SECRETS: entry 2 is empty"}},
		{"a secret without a version", envOf(vars{"SECRETS": pasted, "CURRENT": "1"}), []string{"SECRETS: entry 1 has no version"}},
		{"a version that is not a number", envOf(vars{"SECRETS": "1:" + secretV1 + ",v2:" + pasted, "CURRENT": "1"}), []string{"entry 2 has no version"}},
		{"version zero", envOf(vars{"SECRETS": "0:" + pasted, "CURRENT": "1"}), []string{"entry 1 has no version"}},
		{"a leading zero", envOf(vars{"SECRETS": "01:" + pasted, "CURRENT": "1"}), []string{"entry 1 has no version"}},
		{"an empty version", envOf(vars{"SECRETS": "1:", "CURRENT": "1"}), []string{"SECRETS: version 1 is empty"}},
		{"a version twice", envOf(vars{"SECRETS": "1:" + secretV1 + ",1:" + pasted, "CURRENT": "1"}), []string{"SECRETS: version 1 appears twice"}},
		{"current not set", envOf(vars{"SECRETS": "1:" + secretV1}), []string{"CURRENT is not set"}},
		{"a secret in current", envOf(vars{"SECRETS": "1:" + secretV1, "CURRENT": pasted}), []string{"CURRENT must hold the current version's number"}},
		{"current naming a version not held", envOf(vars{"SECRETS": "1:" + secretV1, "CURRENT": "2"}), []string{"CURRENT names version 2, which SECRETS does not hold"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := c.src.Load(t.Context())
			assertConfigError(t, err, c.want, secretV1, pasted)
		})
	}
}

// A Variable returns the variable's value as version 1, the current one,
// and reads the process's environment without Lookup.
func TestVariableReadsOneSecret(t *testing.T) {
	secrets, current, err := secretsource.Variable{Name: "CLIENT_SECRET", Lookup: vars{"CLIENT_SECRET": pasted}.lookup}.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, current)
	assert.Equal(t, map[int]string{1: pasted}, secrets)

	t.Setenv("BEHEMOTH_TEST_CLIENT_SECRET", pasted)
	secrets, _, err = secretsource.Variable{Name: "BEHEMOTH_TEST_CLIENT_SECRET"}.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[int]string{1: pasted}, secrets)
}

// A Variable refuses an empty name, a variable that is not set, and an empty
// one.
func TestVariableRefuses(t *testing.T) {
	cases := []struct {
		name string
		src  secretsource.Variable
		want string
	}{
		{"no name", secretsource.Variable{}, "Name is empty"},
		{"not set", secretsource.Variable{Name: "CLIENT_SECRET", Lookup: vars{}.lookup}, "CLIENT_SECRET is not set"},
		{"empty", secretsource.Variable{Name: "CLIENT_SECRET", Lookup: vars{"CLIENT_SECRET": ""}.lookup}, "CLIENT_SECRET is empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := c.src.Load(t.Context())
			assertConfigError(t, err, []string{c.want})
		})
	}
}
