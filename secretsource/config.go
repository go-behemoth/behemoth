package secretsource

import (
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/telemetry"
)

// Config says where the master secret is. It is a section of a configuration
// file, which config.Decode fills: a directory,
//
//	dir: /run/secrets/behemoth
//	interval: 30s
//
// or two environment variables:
//
//	env:
//	  secrets: BEHEMOTH_SECRETS
//	  current: BEHEMOTH_SECRET_CURRENT
//
// Source returns the source it names, for crypto.Config.Secrets. Both forms
// hold versions, so the master secret can be rotated. A file names a single
// secret, such as an OAuth client secret, through [Decode].
type Config struct {
	// Dir is the absolute path of a directory laid out as [Dir] reads it.
	Dir string `config:"dir"`

	// Interval is how often the directory is read again. Zero means
	// DefaultInterval. It goes with Dir only.
	Interval time.Duration `config:"interval"`

	// Env names the two variables. Each name holds ASCII letters, digits and
	// underscores, and doesn't start with a digit.
	Env Env `config:"env"`
}

// Validate reports the first problem with c that it can find without reading
// the directory or a variable: neither Dir nor Env, or both, a relative path,
// a negative interval, an interval with Env, one name of the two, the same
// name twice, or a name in another form. Its errors don't show the path or a
// name, since a secret could have been written there by mistake. A secret of
// letters, digits and underscores that starts with a letter passes as a name,
// and the error of the first Load then shows it.
func (c Config) Validate() error {
	const op = "secretsource.Config"
	env := c.Env.Secrets != "" || c.Env.Current != ""
	switch {
	case c.Dir == "" && !env:
		return configError(op, "it names no source: set Dir, or the two names in Env")
	case c.Dir != "" && env:
		return configError(op, "both Dir and Env are set: the secret is read from one of them")
	case c.Interval < 0:
		return configError(op, "Interval is negative: %s", c.Interval)
	case c.Dir != "":
		if !rooted(c.Dir) {
			return configError(op, "Dir is not an absolute path")
		}
		return nil
	case c.Interval != 0:
		return configError(op, "Interval is set and Dir is not: an environment is read once, since it doesn't change while the process runs")
	}
	for _, v := range []struct{ field, name, holds string }{
		{"Env.Secrets", c.Env.Secrets, "the versions"},
		{"Env.Current", c.Env.Current, "the current version's number"},
	} {
		if v.name == "" {
			return configError(op, "%s is empty: name the variable that holds %s", v.field, v.holds)
		}
		if problem := nameProblem(v.name); problem != "" {
			return configError(op, "%s is not a variable's name: it %s", v.field, problem)
		}
	}
	if c.Env.Secrets == c.Env.Current {
		return configError(op, "Env.Secrets and Env.Current name the same variable")
	}
	return nil
}

// Source checks c with Validate and returns the source it names: a [Dir],
// which logs each failed read through tel, or an [Env]. With a nil tel, the
// Dir logs through the telemetry of engine.Boot. Source reads nothing itself.
// The source's first Load does, which the key manager makes in engine.Boot,
// and that is where a missing directory or an unset variable fails.
func (c Config) Source(tel *telemetry.Telemetry) (crypto.SecretSource, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.Dir != "" {
		return Dir{Path: c.Dir, Interval: c.Interval, Telemetry: tel}, nil
	}
	return c.Env, nil
}
