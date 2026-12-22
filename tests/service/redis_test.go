package service_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"

	"github.com/go-behemoth/behemoth/tests/testutils"
)

// proxy is a TCP proxy in front of a server, which a test uses to take the
// server away and give it back at the same address.
type proxy struct {
	t       *testing.T
	address string // where the proxy listens
	target  string

	mu       sync.Mutex
	listener net.Listener
	conns    []net.Conn
	silent   bool // take connections and requests, and answer nothing
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	p := &proxy{t: t, address: "127.0.0.1:0", target: target}
	p.up()
	t.Cleanup(p.refuse)
	return p
}

// up forwards connections to the server, on the address of the first call.
func (p *proxy) up() {
	p.t.Helper()
	p.listen(false)
}

// hang takes connections and requests, and answers nothing.
func (p *proxy) hang() {
	p.t.Helper()
	p.listen(true)
}

// refuse closes every connection, and refuses new ones.
func (p *proxy) refuse() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listener != nil {
		_ = p.listener.Close()
		p.listener = nil
	}
	for _, conn := range p.conns {
		_ = conn.Close()
	}
	p.conns = nil
}

func (p *proxy) listen(silent bool) {
	p.t.Helper()
	p.refuse()
	listener, err := net.Listen("tcp", p.address)
	require.NoError(p.t, err)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listener, p.address, p.silent = listener, listener.Addr().String(), silent
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			p.forward(listener, conn)
		}
	}()
}

// forward copies between conn and a new connection to the server. listener
// is the one that accepted conn: when it is closed by now, so is conn.
func (p *proxy) forward(listener net.Listener, conn net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listener != listener {
		_ = conn.Close()
		return
	}
	p.conns = append(p.conns, conn)
	if p.silent {
		go func() { _, _ = io.Copy(io.Discard, conn) }()
		return
	}
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		_ = conn.Close()
		return
	}
	p.conns = append(p.conns, server)
	for _, pair := range [][2]net.Conn{{conn, server}, {server, conn}} {
		go func() {
			_, _ = io.Copy(pair[0], pair[1])
			_ = conn.Close()
			_ = server.Close()
		}()
	}
}

// replica is one process of the service, for requests to it.
type replica struct {
	*process
	address string
}

// call sends a request with a session's token, which can be empty, and
// returns the answer, its body read.
func (r replica) call(method, path, token, body string) *http.Response {
	r.t.Helper()
	request, err := http.NewRequestWithContext(r.t.Context(), method, "http://"+r.address+path, strings.NewReader(body))
	require.NoError(r.t, err)
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(r.t, err)
	_, _ = io.Copy(io.Discard, response.Body)
	require.NoError(r.t, response.Body.Close())
	return response
}

func (r replica) post(path, token, body string) *http.Response {
	r.t.Helper()
	return r.call(http.MethodPost, "/api/auth"+path, token, body)
}

const adasPassword = `{"email": "ada@example.com", "password": "correct horse battery staple"}`

func (r replica) signIn() *http.Response {
	r.t.Helper()
	return r.post("/sign-in/email", "", adasPassword)
}

// session returns the status of a request that needs the session of token.
// It changes nothing in the session.
func (r replica) session(token string) int {
	r.t.Helper()
	return r.post("/session/token", token, `{"audience": "https://api.example.com"}`).StatusCode
}

func (r replica) ready() int {
	r.t.Helper()
	return r.call(http.MethodGet, "/readyz", "", "").StatusCode
}

// TestReplicasShareRedis runs two replicas of the service on one database and
// one Redis, which their file names in its key_value section:
//
//   - A session that one revokes is refused by the other, and the attempts on
//     both count against one rate limit.
//   - While Redis is down, both serve what doesn't need it, and answer 503
//     to the rest. They recover on their own once it is back.
//
// The database is PostgreSQL alone, since the storage has no part in what
// differs between databases.
func TestReplicasShareRedis(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn, stopDatabase := testutils.StartPostgres(t, ctx)
	t.Cleanup(stopDatabase)
	db := openDatabase(t, "postgres", dsn)
	_, redisURL, stopRedis := testutils.StartRedis(t, ctx, testcontainers.WithCmdArgs("--requirepass", "s/cret"))
	t.Cleanup(stopRedis)
	server, err := url.Parse(redisURL)
	require.NoError(t, err)
	redis := newProxy(t, server.Host)

	d := newDeployment(t, "postgres", dsn)
	d.configure("{}", "{emailpassword: }",
		"key_value: {adapter: redis, url: {file: "+d.dir+"/redis-url}}",
		"jwt: {audiences: {external: [https://api.example.com]}}",
		// The route that session calls stays open without its counter, so
		// that it shows whether the session itself is accepted.
		"rate_limit: {rules: {core.signin.address: {limit: {max: 3, window: 1h}}, core.session_token.address: {failure_mode: fail_open}}}")
	d.writeSecrets()
	writeURL := func(password string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(d.dir, "redis-url"), []byte("redis://:"+password+"@"+redis.address+"/2\n"), 0o600))
	}

	// The migration doesn't read the URL, whose file doesn't exist yet.
	d.succeeds("migrate", "-confirm")

	writeURL("wrong-hunter2")
	code, _, stderr := d.run("config validate", "-database")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "open the redis storage: ping Redis: WRONGPASS")
	assert.NotContains(t, stderr, "hunter2")
	writeURL("s%2Fcret")
	d.succeeds("config validate", "-database")

	serve := func() *process { return d.start("serve", "BEHEMOTH_CONFIG__ROUTER__CARRIER__DELIVERY=header") }
	var replicas [2]replica
	for i, p := range []*process{serve(), serve()} {
		replicas[i] = replica{p, p.waitFor("serving")["address"].(string)}
	}
	a, b := replicas[0], replicas[1]
	assert.Equal(t, http.StatusOK, a.ready())
	require.Equal(t, http.StatusCreated, a.post("/sign-up/email", "", adasPassword).StatusCode)
	// signedIn signs in on r, and returns the session's token.
	signedIn := func(r replica) string {
		t.Helper()
		response := r.signIn()
		require.Equal(t, http.StatusOK, response.StatusCode)
		token := response.Header.Get("Set-Auth-Token")
		require.NotEmpty(t, token)
		return token
	}

	// A sign-out on one replica ends the session on the other.
	first := signedIn(a)
	assert.Equal(t, http.StatusOK, b.session(first))
	assert.Equal(t, http.StatusOK, a.post("/sign-out", first, "").StatusCode)
	assert.Equal(t, http.StatusUnauthorized, b.session(first))

	// A replica reads the copy in Redis, so it accepts a session whose row is
	// gone.
	second := signedIn(b)
	_, err = db.ExecContext(ctx, "DELETE FROM sessions")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, a.session(second))

	// The fourth sign-in is over the limit of three, on either replica, and
	// the database counted none of them.
	third := signedIn(a)
	assert.Equal(t, http.StatusTooManyRequests, a.signIn().StatusCode)
	assert.Equal(t, http.StatusTooManyRequests, b.signIn().StatusCode)
	var counters int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM rate_limits").Scan(&counters))
	assert.Zero(t, counters)

	// Redis hangs. A request waits for its counter no longer than the rule's
	// timeout, 500 ms, and a probe no longer than 800 ms.
	redis.hang()
	for _, r := range replicas {
		start := time.Now()
		assert.Equal(t, http.StatusServiceUnavailable, r.signIn().StatusCode)
		assert.Equal(t, http.StatusServiceUnavailable, r.ready())
		assert.Less(t, time.Since(start), 3*time.Second)
	}

	// Redis refuses connections.
	redis.refuse()
	for _, r := range replicas {
		refused := r.signIn()
		assert.Equal(t, http.StatusServiceUnavailable, refused.StatusCode)
		assert.Equal(t, "1", refused.Header.Get("Retry-After"))
		assert.Equal(t, http.StatusServiceUnavailable, r.ready())
		assert.Equal(t, http.StatusOK, r.call(http.MethodGet, "/healthz", "", "").StatusCode)
		assert.Contains(t, r.waitFor("not ready")["error"], "key-value storage: ")
		assert.Equal(t, "go-redis", r.waitFor("go-redis reported a problem")["component"])
		assert.Equal(t, http.StatusOK, r.session(third), "the session is in the database")
	}
	// The sign-out revokes the row, and can't update the copy.
	assert.Equal(t, http.StatusServiceUnavailable, a.post("/sign-out", third, "").StatusCode)
	assert.Equal(t, http.StatusUnauthorized, b.session(third))

	// A replica doesn't start without Redis.
	late := serve()
	assert.Equal(t, 1, late.wait())
	line := late.line("the service can't start")
	require.NotNil(t, line, late.log())
	assert.Contains(t, line["error"], "open the redis storage: ping Redis: ")
	assert.Empty(t, late.stderr.String())

	// Redis is back, with what it held: the limit still counts the three
	// sign-ins, and the sign-out can be finished.
	redis.up()
	for _, r := range replicas {
		require.Eventually(t, func() bool { return r.ready() == http.StatusOK }, 15*time.Second, 100*time.Millisecond, r.log())
		r.waitFor("ready again")
		assert.Equal(t, http.StatusTooManyRequests, r.signIn().StatusCode)
	}
	assert.Equal(t, http.StatusOK, a.post("/sign-out", third, "").StatusCode)
	assert.Equal(t, http.StatusUnauthorized, b.session(third))

	// A stop is clean with Redis, and without it.
	require.NoError(t, a.cmd.Process.Signal(syscall.SIGTERM))
	assert.Equal(t, 0, a.wait(), a.log())
	redis.hang()
	require.NoError(t, b.cmd.Process.Signal(syscall.SIGTERM))
	assert.Equal(t, 0, b.wait(), b.log())
	for _, r := range replicas {
		assert.NotNil(t, r.line("stopped"))
		assert.Empty(t, r.stderr.String())
		assert.NotContains(t, r.log(), "cret@")
	}
}
