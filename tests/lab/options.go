package lab

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/tests/testutils"
)

// all is the value that makes a flag choose every component of its kind.
const all = "all"

// combination holds the components that one run of a scenario uses.
type combination struct {
	database testutils.Database
	router   router
	kv       string
	replicas int

	sessions    time.Duration // how long a session lasts, or 0 for Behemoth's default
	connections int           // the most connections of a replica to a SQL database, or 0 for the lab's default
}

// name is the name of the subtest that runs on c.
func (c combination) name() string {
	name := c.database.Name + "," + c.router.name + "," + c.kv
	if c.replicas > 1 {
		name += fmt.Sprintf(",replicas=%d", c.replicas)
	}
	return name
}

// The values of -kv.
const (
	kvNone  = "none"
	kvRedis = "redis"
)

// choice is a flag that chooses components: one value, several with commas
// between them, or all.
type choice struct {
	flag, variable, usage string
	fallback              string
	values                []string
	given                 *string
}

// options are the flags of the lab.
type options struct {
	database, router, kv choice
	replicas             *string
}

// variableReplicas is the variable of the flag -replicas.
const variableReplicas = "BEHEMOTH_LAB_REPLICAS"

func newOptions() *options {
	o := &options{
		database: choice{flag: "db", variable: "BEHEMOTH_LAB_DB", usage: "the storage adapter and its database", fallback: "sql/sqlite"},
		router:   choice{flag: "router", variable: "BEHEMOTH_LAB_ROUTER", usage: "the router", fallback: "nethttp"},
		kv:       choice{flag: "kv", variable: "BEHEMOTH_LAB_KV", usage: "the key-value storage", fallback: kvNone, values: []string{kvNone, kvRedis}},
	}
	for _, database := range testutils.Databases() {
		o.database.values = append(o.database.values, database.Name)
	}
	for _, router := range routers() {
		o.router.values = append(o.router.values, router.name)
	}
	return o
}

// register adds the flags to flags. A flag that isn't given takes its value
// from its variable, for a run of several packages: go test passes a flag to
// all of them, and the others don't know it.
func (o *options) register(flags *flag.FlagSet) {
	for _, c := range []*choice{&o.database, &o.router, &o.kv} {
		value := c.fallback
		if set := os.Getenv(c.variable); set != "" {
			value = set
		}
		c.given = flags.String(c.flag, value, fmt.Sprintf("%s: %s, several with commas between them, or all (variable %s)",
			c.usage, strings.Join(c.values, ", "), c.variable))
	}
	replicas := "1"
	if set := os.Getenv(variableReplicas); set != "" {
		replicas = set
	}
	o.replicas = flags.String("replicas", replicas, fmt.Sprintf("how many replicas run, at least 1 (variable %s)", variableReplicas))
}

// chosen returns the values that were given, in the order of c.values. It
// returns an error for a value that the flag doesn't have.
func (c *choice) chosen() ([]string, error) {
	if *c.given == all {
		return c.values, nil
	}
	given := strings.Split(*c.given, ",")
	for _, value := range given {
		if !slices.Contains(c.values, value) {
			return nil, fmt.Errorf("-%s has no value %q: it takes %s, or all", c.flag, value, strings.Join(c.values, ", "))
		}
	}
	return slices.DeleteFunc(slices.Clone(c.values), func(value string) bool { return !slices.Contains(given, value) }), nil
}

// combinations returns every combination of the chosen components.
func (o *options) combinations() ([]combination, error) {
	databases, err := o.database.chosen()
	if err != nil {
		return nil, err
	}
	chosenRouters, err := o.router.chosen()
	if err != nil {
		return nil, err
	}
	kvs, err := o.kv.chosen()
	if err != nil {
		return nil, err
	}
	replicas, err := strconv.Atoi(*o.replicas)
	if err != nil || replicas < 1 {
		return nil, fmt.Errorf("-replicas is %q: it takes a number from 1", *o.replicas)
	}
	var found []combination
	for _, name := range databases {
		database, _ := databaseNamed(name)
		for _, name := range chosenRouters {
			router, _ := routerNamed(name)
			for _, kv := range kvs {
				found = append(found, combination{database: database, router: router, kv: kv, replicas: replicas})
			}
		}
	}
	return found, nil
}

func databaseNamed(name string) (testutils.Database, bool) {
	for _, database := range testutils.Databases() {
		if database.Name == name {
			return database, true
		}
	}
	return testutils.Database{}, false
}
