package lab

import (
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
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
	in       string // where a replica runs
	limits   limits // of its container
	gateway  string // in front of the replicas
	secrets  string // where the replicas read the master secrets, when rotates is set

	sessions    time.Duration // how long a session lasts, or 0 for Behemoth's default
	connections int           // the most connections of a replica to a SQL database, or 0 for the lab's default
	hashCost    bool          // whether password hashing has its default cost
	calls       time.Duration // the limit of a call to another service, or 0 for Behemoth's default
	events      bool          // whether a Bubble sends events
	noEvents    bool          // whether Run sends no events
	rotates     bool          // whether the master secrets can change
	empty       bool          // whether the database has no tables and no replica runs
}

// name is the name of the subtest that runs on c.
func (c combination) name() string {
	name := c.database.Name + "," + c.router.name + "," + c.kv
	if c.gateway != gatewayNone {
		name += "," + c.gateway
	}
	if c.replicas > 1 {
		name += fmt.Sprintf(",replicas=%d", c.replicas)
	}
	if c.in == inContainer {
		name += "," + c.in
	}
	if c.rotates && c.secrets == secretsFiles {
		name += "," + c.secrets
	}
	return name
}

// The values of -kv.
const (
	kvNone  = "none"
	kvRedis = "redis"
)

// The values of -in.
const (
	inProcess   = "process"
	inContainer = "container"
)

// defaultLimits are the limits of a replica in a container, unless the scenario
// sets others. The race detector needs several times the memory.
func defaultLimits() limits {
	if raceDetector() {
		return limits{memory: 2048, cpus: 2}
	}
	return limits{memory: 512, cpus: 1}
}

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
	database, router, kv, in, gateway, secrets choice
	replicas                                   *string
	seed                                       *uint64
	keep                                       *bool
	target, targetBaseURL                      *string
	targetIsTest                               *bool
}

// choices are what the flags say.
type choices struct {
	combinations []combination
	seed         uint64      // of the random choices in every run
	keep         bool        // whether Keep runs
	target       *deployment // where the scenarios run in place of the combinations, or nil
}

// variableReplicas is the variable of the flag -replicas.
const variableReplicas = "BEHEMOTH_LAB_REPLICAS"

func newOptions() *options {
	o := &options{
		database: choice{flag: "db", variable: "BEHEMOTH_LAB_DB", usage: "the storage adapter and its database", fallback: "sql/sqlite"},
		router:   choice{flag: "router", variable: "BEHEMOTH_LAB_ROUTER", usage: "the router", fallback: "nethttp"},
		kv:       choice{flag: "kv", variable: "BEHEMOTH_LAB_KV", usage: "the key-value storage", fallback: kvNone, values: []string{kvNone, kvRedis}},
		in:       choice{flag: "in", variable: "BEHEMOTH_LAB_IN", usage: "where a replica runs", fallback: inProcess, values: []string{inProcess, inContainer}},
		gateway:  choice{flag: "gateway", variable: "BEHEMOTH_LAB_GATEWAY", usage: "the gateway in front of the replicas", fallback: gatewayNone, values: []string{gatewayNone}},
		secrets:  choice{flag: "secrets", variable: "BEHEMOTH_LAB_SECRETS", usage: "where a replica reads the master secrets, in a scenario that rotates them", fallback: secretsManager, values: []string{secretsManager, secretsFiles}},
	}
	for _, database := range testutils.Databases() {
		o.database.values = append(o.database.values, database.Name)
	}
	for _, router := range routers() {
		o.router.values = append(o.router.values, router.name)
	}
	for _, gateway := range gateways() {
		o.gateway.values = append(o.gateway.values, gateway.name)
	}
	return o
}

// register adds the flags to flags. A flag that isn't given takes its value
// from its variable, for a run of several packages: go test passes a flag to
// all of them, and the others don't know it.
func (o *options) register(flags *flag.FlagSet) {
	for _, c := range []*choice{&o.database, &o.router, &o.kv, &o.in, &o.gateway, &o.secrets} {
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
	o.seed = flags.Uint64("seed", rand.Uint64(), "the start of the random choices in a scenario, to make the same ones again")
	o.keep = flags.Bool("keep", false, "make TestKeep start a system and leave it running until Ctrl+C")
	o.target = flags.String("target", "", "the URL of a deployment that runs already: the scenarios run there, and the lab starts nothing for them. A path in it replaces "+basePath)
	o.targetBaseURL = flags.String("target-base-url", "", "the base_url of the deployment, when it isn't the URL that the lab reaches it at")
	o.targetIsTest = flags.Bool("target-is-a-test-system", false, "confirm that -target is no production system: the lab signs users up there, and sends load")
}

// choices returns what the flags say.
func (o *options) choices() (choices, error) {
	found, err := o.combinations()
	if err != nil {
		return choices{}, err
	}
	target, err := o.deployment()
	return choices{combinations: found, seed: *o.seed, keep: *o.keep, target: target}, err
}

// deployment returns the deployment that -target names, or nil without one.
func (o *options) deployment() (*deployment, error) {
	switch {
	case *o.target == "" && (*o.targetBaseURL != "" || *o.targetIsTest):
		return nil, errors.New("-target-base-url and -target-is-a-test-system go with -target, which is missing")
	case *o.target == "":
		return nil, nil
	case !*o.targetIsTest:
		return nil, errNoTestSystem
	case *o.keep:
		return nil, errKeepTarget
	}
	return newDeployment(*o.target, *o.targetBaseURL)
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
	places, err := o.in.chosen()
	if err != nil {
		return nil, err
	}
	if slices.Contains(places, inContainer) && runtime.GOOS != "linux" {
		return nil, fmt.Errorf("-in %s needs Linux: the container runs this binary", inContainer)
	}
	inFront, err := o.gateway.chosen()
	if err != nil {
		return nil, err
	}
	if !slices.Equal(inFront, []string{gatewayNone}) && runtime.GOOS != "linux" {
		return nil, fmt.Errorf("-gateway needs Linux: the gateway's container reaches the replicas at this machine's address")
	}
	sources, err := o.secrets.chosen()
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
				for _, in := range places {
					for _, gateway := range inFront {
						for _, source := range sources {
							found = append(found, combination{
								database: database, router: router, kv: kv, replicas: replicas, in: in, limits: defaultLimits(), gateway: gateway, secrets: source,
							})
						}
					}
				}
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
