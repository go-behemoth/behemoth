package lab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"time"

	"github.com/go-behemoth/behemoth/errs"
)

// answerLimit is how long a client waits for an answer, and for a message.
const answerLimit = 30 * time.Second

// sessionCookie is the cookie that carries the session token.
const sessionCookie = "session_token"

// Client is a browser: it keeps cookies, and sends the Origin of the
// application's pages. Each has an address of its own, so the rate limits of
// one client don't stop another.
//
// It has a method for each route of Behemoth, which returns the Answer. The
// method also records what the answer means, such as that a session ended, and
// the lab checks that at the end of the scenario. A client is for one
// goroutine.
type Client struct {
	lab     *Lab
	address string
	http    *http.Client
	jar     *cookiejar.Jar
	bearer  string      // the key of a service, for a client that is one
	headers http.Header // see Header
	kept    string      // the session token that Copy keeps, or empty

	// only is the replica that takes the client's requests. Nil means that
	// the replicas take turns.
	only     *Replica
	failover bool // see Lab.Failover

	user *User // who signed in here last
	load *Load // counts the client's answers, or is nil
}

// Client returns a new client, with nobody signed in.
func (l *Lab) Client() *Client {
	n := l.clients.Add(1)
	jar, _ := cookiejar.New(nil) // never fails
	c := &Client{lab: l, only: l.only, failover: l.failover, address: l.addressOf(n), jar: jar, headers: http.Header{}}
	c.http = &http.Client{Jar: jar, Timeout: answerLimit, Transport: toReplica{c}}
	return c
}

// clientAddress returns the address of client n, counted from 1.
func clientAddress(n int64) string {
	return fmt.Sprintf("10.%d.%d.%d", n>>16&0xff, n>>8&0xff, n&0xff)
}

// Address returns the client's address, as a gateway sees it.
func (c *Client) Address() string { return c.address }

// Header makes the client send a header with each request from now on, with a
// line for each value, and returns the client. It replaces a header that a
// browser sends, such as Origin. Without a value, the client sends what a
// browser does.
func (c *Client) Header(name string, values ...string) *Client {
	c.headers[http.CanonicalHeaderKey(name)] = values
	return c
}

// askedReplica is the context key of a *string. toReplica sets the string to the
// name of the replica or the gateway that gets the request, for the timeline.
type askedReplica struct{}

// toReplica sends each request of a client to the gateway. Without one, it goes
// to the replica whose turn it is, or to the client's only one.
type toReplica struct{ *Client }

func (t toReplica) RoundTrip(req *http.Request) (*http.Response, error) {
	asked, ok := req.Context().Value(askedReplica{}).(*string)
	if !ok {
		asked = new(string)
	}
	if g := t.lab.gateway; g != nil && (t.only == nil || t.only.lane > 0) {
		switch {
		case t.failover:
			*asked = "replica 1 or another through " + g.name
			return g.send(req, t.address, g.failover)
		case t.only == nil:
			*asked = g.name
			return g.send(req, t.address, 0)
		}
		*asked = t.only.name + " through " + g.name
		return g.send(req, t.address, t.only.lane)
	}
	if d := t.lab.target; d != nil {
		*asked = "the deployment"
		return d.send(req, t.address)
	}
	replica := t.lab.next(t.only)
	if t.failover {
		replica = t.lab.first()
	}
	*asked = replica.name
	res, err := t.toOne(req, replica)
	if err != nil && t.failover && replica.away.Load() {
		replica = t.lab.first()
		*asked += " and then " + replica.name
		return t.toOne(req, replica)
	}
	return res, err
}

// toOne sends a request to a replica without a gateway.
func (t toReplica) toOne(req *http.Request, replica *Replica) (*http.Response, error) {
	out := req.Clone(req.Context())
	if req.GetBody != nil { // this may be the second time that the body is sent
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		out.Body = body
	}
	out.Header.Add("X-Forwarded-For", t.address) // after a line that the client wrote
	return replica.ask(out)
}

// On makes replica n take the client's requests from now on, and returns the
// client. The first replica is 1.
func (c *Client) On(n int) *Client {
	c.lab.Helper()
	c.only, c.failover = c.lab.replica(n), false
	return c
}

// Twin returns a client that sends what c would, from the same address and with
// the same cookies and headers. With it, a scenario sends one request twice at the
// same time.
func (c *Client) Twin() *Client {
	other := c.lab.Client()
	other.only, other.failover, other.address = c.only, c.failover, c.address
	other.user, other.kept, other.bearer, other.headers = c.user, c.kept, c.bearer, c.headers.Clone()
	u, _ := url.Parse(c.lab.BaseURL()) // parsed before
	for _, cookie := range c.jar.Cookies(u) {
		other.jar.SetCookies(u, []*http.Cookie{{Name: cookie.Name, Value: cookie.Value, Path: "/", Secure: c.lab.overTLS()}})
	}
	return other
}

// Copy returns a client that holds the same session token, and keeps it as
// someone who stole it does. A browser drops the cookie when it expires, or when
// Behemoth removes it.
func (c *Client) Copy() *Client {
	other := c.lab.Client()
	other.only, other.failover = c.only, c.failover
	other.user, other.kept = c.user, c.token()
	other.hold(other.kept)
	return other
}

// SessionEnds returns the date of the cookie with the client's session. The
// session ends within the second that follows.
func (c *Client) SessionEnds() time.Time {
	c.lab.record.mu.Lock()
	defer c.lab.record.mu.Unlock()
	return c.lab.record.until[c.token()]
}

// Service returns a client that is another service of the application's, with a
// key that may ask about sessions.
func (l *Lab) Service() *Client {
	l.Helper()
	l.needsOwn("the key of a service")
	c := l.Client()
	c.bearer = serviceKey
	return c
}

// Answer is what a client got for a request.
type Answer struct {
	client  *Client
	request string // the method and the path

	Status int            // 0 when no answer arrived
	Code   string         // the code of an error
	Body   map[string]any // the answer's JSON object
	err    error

	token string // the session token that the answer set
	twice bool   // whether a replica was killed meanwhile, and the request may have reached a second one
}

// Done reports whether Behemoth said that it did what it was asked.
func (a *Answer) Done() bool { return a.Status >= 200 && a.Status < 300 }

// Refused reports whether Behemoth said that it did not.
func (a *Answer) Refused() bool { return a.Status >= 400 && a.Status < 500 }

// Unknown reports whether the change may or may not have happened: the
// request failed, or the answer was a 5xx.
func (a *Answer) Unknown() bool { return !a.Done() && !a.Refused() }

// unsure reports whether the change may have happened, and the answer doesn't say
// so. That is an unknown answer, and also a refusal by the second replica that got
// the request: the first one may have made the change.
func (a *Answer) unsure() bool { return a.Unknown() || a.twice && a.Refused() }

// Busy reports whether Behemoth refused because too much runs at once, such as
// password hashes. Nothing has changed then, and the client may try again.
func (a *Answer) Busy() bool {
	return a.Status == http.StatusServiceUnavailable && a.Code == errs.CodeServerBusy
}

func (a *Answer) String() string {
	if a.err != nil {
		return fmt.Sprintf("%s: %v", a.request, a.err)
	}
	if a.Refused() || a.Unknown() {
		return fmt.Sprintf("%s: %d %s (%v)", a.request, a.Status, a.Code, a.Body["error"])
	}
	return fmt.Sprintf("%s: %d", a.request, a.Status)
}

// MustBeDone ends the test unless Behemoth did what it was asked.
func (a *Answer) MustBeDone() *Answer {
	a.client.lab.Helper()
	if !a.Done() {
		a.client.lab.Fatalf("%s, want it done", a)
	}
	return a
}

// MustBeRefused ends the test unless Behemoth refused with the error code.
func (a *Answer) MustBeRefused(code string) *Answer {
	a.client.lab.Helper()
	if !a.Refused() || a.Code != code {
		a.client.lab.Fatalf("%s, want it refused with %s", a, code)
	}
	return a
}

// MustFail ends the test unless the answer is a 500 or a 503. During an outage,
// a 4xx would tell users that they made a mistake.
func (a *Answer) MustFail() *Answer {
	a.client.lab.Helper()
	if a.Status != http.StatusInternalServerError && a.Status != http.StatusServiceUnavailable {
		a.client.lab.Fatalf("%s, want a 500 or a 503", a)
	}
	return a
}

// Text returns a text field of the answer's body, or an empty text.
func (a *Answer) Text(field string) string {
	text, _ := a.Body[field].(string)
	return text
}

// userID returns the id of the user in the answer's body.
func (a *Answer) userID() string {
	user, _ := a.Body["user"].(map[string]any)
	id, _ := user["id"].(string)
	return id
}

// fields is a request's body.
type fields map[string]any

// get and post send a request to a path below the base path.
func (c *Client) get(path string) *Answer { return c.send(http.MethodGet, c.lab.path(path), nil) }

func (c *Client) post(path string, body fields) *Answer {
	if body == nil {
		body = fields{}
	}
	return c.send(http.MethodPost, c.lab.path(path), body)
}

func (c *Client) send(method, path string, body fields) *Answer {
	a := &Answer{client: c, request: method + " " + path}
	var asked string
	start := time.Now()
	defer func() {
		took := time.Since(start)
		a.twice = c.lab.killedDuring(start, start.Add(took))
		c.lab.timeline.note("%s asked %s: %s, after %s", c.address, asked, a, took.Round(time.Millisecond))
		if c.load != nil {
			c.load.count(a, took)
		}
		if a.Unknown() && !(c.lab.mayBusy && a.Busy()) && !c.lab.excused(start, time.Now()) && !c.lab.lostDeadlock(a, start, time.Now()) {
			c.lab.Errorf("nothing was wrong, and a request had no clear answer: %s", a)
		}
	}()
	c.lab.record.keep(body)
	if c.kept != "" {
		c.hold(c.kept)
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			a.err = err
			return a
		}
		reader = bytes.NewReader(encoded)
	}
	ctx := context.WithValue(c.lab.Context(), askedReplica{}, &asked)
	req, err := http.NewRequestWithContext(ctx, method, c.lab.BaseURL()+path, reader)
	if err != nil {
		a.err = err
		return a
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	} else {
		req.Header.Set("Origin", c.lab.origin())
	}
	for name, values := range c.headers {
		if len(values) > 0 {
			req.Header[name] = values
		}
	}
	res, err := c.http.Do(req)
	if err != nil {
		a.err = err
		return a
	}
	defer res.Body.Close()
	content, err := io.ReadAll(res.Body)
	if err != nil {
		a.err = err
		return a
	}
	if a.missing(res, content) {
		return a
	}
	if err := json.Unmarshal(content, &a.Body); err != nil {
		a.err = fmt.Errorf("status %d with a body that is no JSON object: %.200q", res.StatusCode, content)
		return a
	}
	a.Status, a.Code = res.StatusCode, a.Text("code")
	if a.Code == string(errs.CategoryRateLimited) {
		c.lab.limited.Store(true)
	}
	for _, cookie := range res.Cookies() {
		if cookie.Value == "" {
			continue
		}
		c.lab.record.secret(cookie.Value, "the cookie "+cookie.Name)
		if cookie.Name == sessionCookie {
			if !cookie.HttpOnly || cookie.Secure != c.lab.overTLS() {
				c.lab.Errorf("%s: the session cookie at %s has Secure %t and HttpOnly %t", a.request, c.lab.BaseURL(), cookie.Secure, cookie.HttpOnly)
			}
			a.token = cookie.Value
			c.lab.record.lasts(cookie.Value, cookie.Expires)
			if c.kept != "" {
				c.kept = cookie.Value
			}
		}
	}
	if a.Done() {
		c.lab.record.keep(a.Body)
	}
	return a
}

// token returns the session token that the client holds, or an empty text.
func (c *Client) token() string {
	u, _ := url.Parse(c.lab.BaseURL()) // parsed before
	for _, cookie := range c.jar.Cookies(u) {
		if cookie.Name == sessionCookie {
			return cookie.Value
		}
	}
	return ""
}

// hold makes the client hold a session token, as a browser that has it.
func (c *Client) hold(token string) {
	u, _ := url.Parse(c.lab.BaseURL())
	c.jar.SetCookies(u, []*http.Cookie{{Name: sessionCookie, Value: token, Path: "/", Secure: c.lab.overTLS()}})
}

// message waits for a message of kind to an address or a number.
func (c *Client) message(to, kind string) Message {
	c.lab.Helper()
	ctx, cancel := context.WithTimeout(c.lab.Context(), answerLimit)
	defer cancel()
	message, err := c.lab.fakes().inbox.take(ctx, to, kind)
	if err != nil {
		c.lab.Fatal(err)
	}
	return message
}
