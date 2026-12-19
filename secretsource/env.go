package secretsource

import (
	"context"
	"strings"

	"github.com/go-behemoth/behemoth/crypto"
)

// Env reads versioned secrets from two environment variables that the caller
// names. Secrets holds the versions, as "1:<hex>,2:<hex>", and Current holds
// the current version's number, such as "2". A comma separates the entries,
// and spaces around an entry are ignored.
//
// A process's environment doesn't change while the process runs, so an Env
// can't be watched, and a rotation takes a restart. Rotate in two rollouts,
// as with a Dir: one that adds the version, then one that makes it current.
//
// Child processes inherit the environment, and tools such as docker inspect
// show it. Prefer a Dir where the platform can mount files.
type Env struct {
	// Secrets names the variable that holds the versions, such as
	// BEHEMOTH_SECRETS. Required.
	Secrets string `config:"secrets"`

	// Current names the variable that holds the current version, such as
	// BEHEMOTH_SECRET_CURRENT. Required.
	Current string `config:"current"`

	// Lookup reads a variable. Nil means os.LookupEnv. A test sets it to give
	// each case its own values. Only code can set it.
	Lookup func(name string) (string, bool) `config:"-"`
}

// Load reads both variables. An error names the variable, and the entry's
// version, or its position when it has no version, such as
// "BEHEMOTH_SECRETS: entry 2 has no version". It never quotes a value.
func (e Env) Load(context.Context) (map[int]string, int, error) {
	const op = "secretsource.Env"
	if e.Secrets == "" || e.Current == "" {
		return nil, 0, configError(op, "Secrets and Current must both name a variable")
	}
	lookup := lookupOr(e.Lookup)

	raw, err := lookupValue(op, lookup, e.Secrets)
	if err != nil {
		return nil, 0, err
	}
	entries := strings.Split(raw, ",")
	secrets := make(map[int]string, len(entries))
	for i, entry := range entries {
		position := i + 1
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, 0, configError(op, "%s: entry %d is empty", e.Secrets, position)
		}
		// An entry without a colon may be a secret pasted alone, so nothing
		// of it goes in the error.
		number, secret, found := strings.Cut(entry, ":")
		version, ok := parseVersion(number)
		if !found || !ok {
			return nil, 0, configError(op, "%s: entry %d has no version: write it as <version>:<secret>, such as 1:<hex>", e.Secrets, position)
		}
		if secret == "" {
			return nil, 0, configError(op, "%s: version %d is empty", e.Secrets, version)
		}
		if _, dup := secrets[version]; dup {
			return nil, 0, configError(op, "%s: version %d appears twice", e.Secrets, version)
		}
		secrets[version] = secret
	}

	raw, err = lookupValue(op, lookup, e.Current)
	if err != nil {
		return nil, 0, err
	}
	current, ok := parseVersion(strings.TrimSpace(raw))
	if !ok {
		return nil, 0, configError(op, "%s must hold the current version's number, such as 2", e.Current)
	}
	if _, ok := secrets[current]; !ok {
		return nil, 0, configError(op, "%s names version %d, which %s does not hold", e.Current, current, e.Secrets)
	}
	return secrets, current, nil
}

// Variable holds one secret, as version 1: the value of the environment
// variable that Name names, read at each Load. It suits a secret without
// versions, such as an OAuth client secret.
type Variable struct {
	// Name names the variable, such as GITHUB_CLIENT_SECRET. Required.
	Name string

	// Lookup reads the variable. Nil means os.LookupEnv. A test sets it to
	// give each case its own value.
	Lookup func(name string) (string, bool)
}

// Load reads the variable and returns its value as version 1, the current
// version. A variable that is not set, or that is empty, is an error.
func (v Variable) Load(context.Context) (map[int]string, int, error) {
	const op = "secretsource.Variable"
	if v.Name == "" {
		return nil, 0, configError(op, "Name is empty")
	}
	secret, err := lookupValue(op, lookupOr(v.Lookup), v.Name)
	if err != nil {
		return nil, 0, err
	}
	return map[int]string{1: secret}, 1, nil
}

// lookupValue returns the value of the variable name, or an error when it is
// not set or is empty.
func lookupValue(op string, lookup func(string) (string, bool), name string) (string, error) {
	value, ok := lookup(name)
	if !ok {
		return "", configError(op, "%s is not set", name)
	}
	if value == "" {
		return "", configError(op, "%s is empty", name)
	}
	return value, nil
}

// Compile-time checks that Env and Variable implement crypto.SecretSource.
var (
	_ crypto.SecretSource = Env{}
	_ crypto.SecretSource = Variable{}
)
