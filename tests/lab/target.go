package lab

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// deployment is a system that runs already, which the scenarios get in place of
// one that the lab starts. The flag -target names it.
type deployment struct {
	at        *url.URL // where the lab sends its requests
	public    *url.URL // the address that the deployment calls its own: its base_url
	basePath  string   // of Behemoth's routes
	transport http.RoundTripper
	answers   func() error // whether Behemoth answers there; it asks once
}

// newDeployment returns the deployment at an address. public is its base_url, or
// empty when that is the address. A path in the address is the base path.
func newDeployment(at, public string) (*deployment, error) {
	d := &deployment{}
	for _, one := range []struct {
		flag, value string
		to          **url.URL
	}{{"target", at, &d.at}, {"target-base-url", cmp.Or(public, at), &d.public}} {
		parsed, err := url.Parse(one.value)
		if err != nil {
			return nil, fmt.Errorf("-%s: %w", one.flag, err)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" {
			return nil, fmt.Errorf("-%s is %q: it takes a URL, such as https://auth.example.com", one.flag, one.value)
		}
		*one.to = &url.URL{Scheme: parsed.Scheme, Host: parsed.Host}
		if one.flag == "target" {
			d.basePath = cmp.Or(strings.TrimSuffix(parsed.Path, "/"), basePath)
		}
	}
	// Each request gets a connection of its own. A Service of Kubernetes chooses a
	// pod for each connection, so the requests of one client reach every replica.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	d.transport = transport
	d.answers = sync.OnceValue(d.ask)
	return d, nil
}

// ask checks that a request without a session gets Behemoth's answer to it.
func (d *deployment) ask() error {
	ctx, cancel := context.WithTimeout(context.Background(), answerLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.public.String()+d.basePath+"/session", nil)
	if err != nil {
		return err
	}
	res, err := d.send(req, "")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<10))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), `"session_missing"`) {
		return fmt.Errorf("GET %s/session without a session got %d and %.200q, want 401 and session_missing", d.basePath, res.StatusCode, body)
	}
	return nil
}

// send sends a request to the deployment. address is the client's, as a gateway
// adds it, or empty.
func (d *deployment) send(req *http.Request, address string) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = d.at.Scheme, d.at.Host, d.public.Host
	if address != "" {
		out.Header.Add("X-Forwarded-For", address) // after a line that the client wrote
	}
	return d.transport.RoundTrip(out)
}

// clientAddresses returns a function that returns the address of client n,
// counted from 1. A deployment remembers the rate limits of an address, so each
// run has addresses of its own. They are in the block for documentation, which no
// proxy of the deployment has.
func clientAddresses() func(n int64) string {
	var b [4]byte
	_, _ = rand.Read(b[:]) // never fails
	run := binary.BigEndian.Uint32(b[:])
	return func(n int64) string { return fmt.Sprintf("2001:db8:%x:%x::%x", run>>16, run&0xffff, n) }
}

// runOn runs a scenario on a deployment.
func runOn(t *testing.T, d *deployment, scenario func(l *Lab), needs []Need) {
	t.Helper()
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	l.target, l.addressOf = d, clientAddresses()
	l.mayBusy = true // it hashes passwords at the full cost, and a load can need too many at once
	l.Cleanup(func() { l.explain(combination{}, chosen.seed) })
	l.needsOwn(unmet(needs))
	if err := d.answers(); err != nil {
		l.Fatalf("lab: no Behemoth answers at %s: %v", d.at, err)
	}
	scenario(l)
	l.checking.Store(true)
	l.checkSystem()
}

// unmet names something that needs asks for and the lab can't give a deployment, or
// returns an empty string. A number of replicas doesn't count: a scenario that has
// to choose a replica is skipped at that point.
func unmet(needs []Need) string {
	c := combination{kv: kvNone, in: inProcess}
	for _, need := range needs {
		need(&c)
	}
	switch {
	case c.empty:
		return "an empty database"
	case c.rotates:
		return "master secrets that it can change"
	case c.kv != kvNone:
		return "a Redis that it can break"
	case c.in != inProcess:
		return "a memory limit of its own"
	case c.sessions != 0:
		return "sessions with another lifetime"
	case c.connections != 0:
		return "another limit of database connections"
	case c.calls != 0:
		return "another limit for calls to other services"
	}
	return ""
}

// needsOwn skips the scenario, or the part of it that runs, when it is on a
// deployment. what is the thing that only a system of the lab's has. An empty what
// skips nothing.
func (l *Lab) needsOwn(what string) {
	l.Helper()
	if l.target != nil && what != "" {
		l.skip("lab: not on a deployment (-target): this needs " + what)
	}
}

// skip skips the part of the scenario that runs, or the scenario when none does. A
// client may be older than the part that uses it, so its own Lab doesn't say which
// part that is.
func (l *Lab) skip(why string) {
	l.Helper()
	if part := l.part.Load(); part != nil {
		part.Skip(why)
	}
	l.Skip(why)
}

// over reports whether the scenario was skipped on a deployment. The visits of a
// Load may still run then, and what they find says nothing.
func (l *Lab) over() bool { return l.target != nil && l.Skipped() }

// fakes returns the fakes of the services around Behemoth.
func (l *Lab) fakes() *outsideServices {
	l.Helper()
	l.needsOwn("the lab's fakes of the mail, webhook, and OAuth services")
	return l.outside
}

// BaseURL returns the public address of the system, such as
// "https://auth.lab.test". Behemoth trusts requests from pages of this origin.
func (l *Lab) BaseURL() string {
	if l.target != nil {
		return l.target.public.String()
	}
	return authURL
}

// overTLS reports whether browsers reach the system over https, so that its cookies
// are Secure. A test system on plain http needs cookie_insecure.
func (l *Lab) overTLS() bool { return strings.HasPrefix(l.BaseURL(), "https://") }

// origin returns the origin of the pages that clients send their requests from.
func (l *Lab) origin() string {
	if l.target != nil {
		return l.BaseURL()
	}
	return appURL
}

// path returns the path of a route in the system.
func (l *Lab) path(route string) string {
	if l.target != nil {
		return l.target.basePath + route
	}
	return basePath + route
}

// missing reports whether a deployment has no such route, because a plugin or one
// of its options is off. A router answers 404 or 405 then, and its answer has no
// code of Behemoth's. The scenario is then skipped, or the part of it that runs. The
// checks at the end go on, and take the answer for a refusal.
func (a *Answer) missing(res *http.Response, body []byte) bool {
	l := a.client.lab
	l.Helper()
	if l.target == nil || res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed || strings.Contains(string(body), `"code"`) {
		return false
	}
	a.Status = res.StatusCode
	if !l.checking.Load() {
		l.skip("lab: the deployment has no route " + a.request + ": a plugin or one of its options is off")
	}
	return true
}

// What is wrong with the flags that go with -target.
var (
	errNoTestSystem = errors.New("-target signs users up and sends load, and nothing tells the lab a test system from production: pass -target-is-a-test-system too")
	errKeepTarget   = errors.New("-keep starts a system, and -target names one that runs: leave one of them out")
)

// limitedAdvice explains a rate limit that the scenario didn't expect.
const limitedAdvice = "the deployment answered rate_limited. It may count all clients of the lab as one, because it doesn't trust the lab's address. Add that address to router.trusted_proxies."
