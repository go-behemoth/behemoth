package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/telemetry"
)

// logBuffer holds what a command that runs in another goroutine writes.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lines returns the JSON lines written so far. Every line has to be JSON.
func (b *logBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for line := range strings.Lines(b.String()) {
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &fields), "a line that isn't JSON: %s", line)
		lines = append(lines, fields)
	}
	return lines
}

// messages returns the msg of each line written so far.
func (b *logBuffer) messages(t *testing.T) []string {
	t.Helper()
	var msgs []string
	for _, line := range b.lines(t) {
		msgs = append(msgs, line["msg"].(string))
	}
	return msgs
}

// withMessage returns the lines written so far whose msg is msg.
func (b *logBuffer) withMessage(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range b.lines(t) {
		if line["msg"] == msg {
			found = append(found, line)
		}
	}
	return found
}

// background is a serve command that runs in a goroutine of its own.
type background struct {
	signal context.CancelFunc // stands for SIGTERM
	exit   chan int
	stdout *logBuffer
	stderr *logBuffer
}

// noCgroup is a file system at "/" without the files of a cgroup, so that
// serve finds no memory limit and leaves the Go runtime's alone.
var noCgroup = fstest.MapFS{}

// serveInBackground runs the serve command with the configuration file
// (file) on db. The test's end stops it.
func serveInBackground(t *testing.T, file string, db *testDatabase) *background {
	t.Helper()
	return serveInBackgroundOn(t, file, db, noCgroup)
}

// serveInBackgroundOn is serveInBackground with root as the file system at
// "/", and environ as the environment.
func serveInBackgroundOn(t *testing.T, file string, db *testDatabase, root fs.FS, environ ...string) *background {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	b := &background{signal: cancel, exit: make(chan int, 1), stdout: &logBuffer{}, stderr: &logBuffer{}}
	args := []string{"-config", writeFile(t, file)}
	go func() {
		b.exit <- serve(ctx, args, environ, root, b.stdout, b.stderr, db.parts())
	}()
	t.Cleanup(cancel)
	return b
}

// address waits for the line that says the command serves, and returns the
// address that it names.
func (b *background) address(t *testing.T) string {
	t.Helper()
	var address string
	require.Eventually(t, func() bool {
		if lines := b.stdout.withMessage(t, logServing); len(lines) > 0 {
			address, _ = lines[0]["address"].(string)
			return true
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "no line says that the service serves:\n%s%s", b.stdout, b.stderr)
	return address
}

// wait returns the command's exit code.
func (b *background) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-b.exit:
		return code
	case <-time.After(10 * time.Second):
		t.Fatalf("the command didn't end:\n%s", b.stdout)
		return 0
	}
}

// status sends GET url, and returns the status of the answer.
func status(t *testing.T, url string) int {
	t.Helper()
	response, err := http.Get(url)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	return response.StatusCode
}

// The whole life of a service: it takes a free port, serves the routes of
// its plugins and the probes, and on SIGTERM stops and closes the database.
func TestServe(t *testing.T) {
	db := &testDatabase{events: &events{}}
	cmd := serveInBackground(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": "{address: '127.0.0.1:0'}"}), db)
	base := "http://" + cmd.address(t)
	url := base + "/api/auth/sign-in/email"

	// The route is mounted, for POST.
	response, err := http.Get(url)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
	assert.Equal(t, "POST", response.Header.Get("Allow"))
	assert.Empty(t, db.events.all())

	// The probes are outside the base path. /readyz reads the database.
	assert.Equal(t, http.StatusOK, status(t, base+pathHealthz))
	assert.Equal(t, http.StatusOK, status(t, base+pathReadyz))
	db.adapter.failFind(errors.New("the disk is full"))
	assert.Equal(t, http.StatusServiceUnavailable, status(t, base+pathReadyz))
	assert.Equal(t, http.StatusOK, status(t, base+pathHealthz))
	db.adapter.failFind(nil)
	assert.Equal(t, http.StatusOK, status(t, base+pathReadyz))
	lines := cmd.stdout.withMessage(t, logNotReady)
	require.Len(t, lines, 1, cmd.stdout.String())
	assert.Equal(t, "database: the disk is full", lines[0]["error"])
	assert.Len(t, cmd.stdout.withMessage(t, logReady), 1)

	cmd.signal()
	assert.Equal(t, 0, cmd.wait(t), cmd.stdout.String())
	assert.Equal(t, []string{"database closed"}, db.events.all())
	_, err = http.Get(url)
	assert.Error(t, err, "the listener is still open")

	msgs := cmd.stdout.messages(t)
	assert.Contains(t, msgs, "behemoth booted", "Boot's own lines are in the same log")
	// The secret watch can log after the line that says the service serves.
	serving, stopping := slices.Index(msgs, logServing), slices.Index(msgs, logStopping)
	assert.True(t, 0 <= serving && serving < stopping, "%q", msgs)
	assert.Equal(t, logStopped, msgs[len(msgs)-1])
	assert.Equal(t, program, cmd.stdout.withMessage(t, logServing)[0]["component"])
	assert.Empty(t, cmd.stderr.String())
}

// log.level sets the lowest level of the lines in the log. The router writes
// a request that it refused as a line at Debug.
func TestServeLogsAtTheLevelOfTheFile(t *testing.T) {
	for level, want := range map[string]int{"debug": 1, "info": 0, "": 0} {
		t.Run("level "+level, func(t *testing.T) {
			db := &testDatabase{events: &events{}}
			cmd := serveInBackground(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{
				"server": "{address: '127.0.0.1:0'}",
				"log":    "{level: '" + level + "'}",
			}), db)
			response, err := http.Post("http://"+cmd.address(t)+"/api/auth/sign-in/email", "application/json", strings.NewReader("not JSON"))
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			assert.Equal(t, http.StatusBadRequest, response.StatusCode)
			cmd.signal()
			assert.Equal(t, 0, cmd.wait(t), cmd.stdout.String())
			lines := cmd.stdout.withMessage(t, "request rejected")
			require.Len(t, lines, want, cmd.stdout.String())
			if want > 0 {
				assert.Equal(t, "DEBUG", lines[0]["level"])
			}
		})
	}
}

// A level above Info leaves out the lines of the start and the stop, and
// keeps the problems of the file, which come before the level is known.
func TestServeAtTheErrorLevel(t *testing.T) {
	path := writeFile(t, fileWith(map[string]string{"log": "{level: error}", "router": ""}))
	stdout := &logBuffer{}
	assert.Equal(t, 1, serve(failingStart(t), []string{"-config", path}, nil, noCgroup, stdout, &logBuffer{}, Builtin()))
	assert.Equal(t, []string{"the configuration can't be used"}, stdout.messages(t))

	db := &testDatabase{events: &events{}}
	stdout = &logBuffer{}
	file := startFile(secretFiles(t), "https://m.example.com", map[string]string{"log": "{level: error}", "server": "{address: '127.0.0.1:0'}"})
	ctx, stop := context.WithCancel(t.Context())
	stop() // a stop that comes at once, so that the service stops after its start
	assert.Equal(t, 0, serve(ctx, []string{"-config", writeFile(t, file)}, nil, noCgroup, stdout, &logBuffer{}, db.parts()))
	assert.Empty(t, stdout.String())
}

// Each problem of the file is a line of the log, with the place to correct.
func TestServeLogsTheProblemsOfTheFile(t *testing.T) {
	path := writeFile(t, fileWith(map[string]string{"router": "", "server": "{idle_timeout: 0s}"}))
	stdout, stderr := &logBuffer{}, &logBuffer{}
	code := serve(failingStart(t), []string{"-config", path}, nil, noCgroup, stdout, stderr, Builtin())
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr.String())
	lines := stdout.lines(t)
	require.Len(t, lines, 2, stdout.String())
	for i, want := range []string{path + ": server.idle_timeout: it is 0s", path + ": router.base_url: it is required"} {
		assert.Equal(t, "the configuration can't be used", lines[i]["msg"])
		assert.Equal(t, "ERROR", lines[i]["level"])
		assert.True(t, strings.HasPrefix(lines[i]["error"].(string), want), lines[i]["error"])
	}
}

// failingStart returns the context of a serve that the test expects to fail
// at its start. A serve that starts anyway stops at the deadline, with code
// 0, instead of serving until the test binary times out.
func failingStart(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A port that is taken stops the start before the database is opened.
func TestServeOnAPortInUse(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer taken.Close()

	db := &testDatabase{events: &events{}}
	file := startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": "{address: '" + taken.Addr().String() + "'}"})
	stdout := &logBuffer{}
	code := serve(failingStart(t), []string{"-config", writeFile(t, file)}, nil, noCgroup, stdout, &logBuffer{}, db.parts())
	assert.Equal(t, 1, code)
	lines := stdout.withMessage(t, "the service can't listen")
	require.Len(t, lines, 1, stdout.String())
	assert.Contains(t, lines[0]["error"], "address already in use")
	assert.Empty(t, db.dsn, "the database was opened")
}

// The messages of go-redis are lines of the service's log. go-redis writes one
// for a connection that it can't open, here to a port where nothing listens.
func TestServeLogsTheMessagesOfGoRedis(t *testing.T) {
	dir := secretFiles(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kv"), []byte("redis://:hunter2@127.0.0.1:1/0"), 0o600))
	db := &testDatabase{events: &events{}}
	parts := db.parts()
	parts.KeyValueStorages = Builtin().KeyValueStorages
	file := startFile(dir, "https://m.example.com", map[string]string{
		"server": "{address: '127.0.0.1:0'}", "key_value": "{adapter: redis, url: {file: " + dir + "/kv}}",
	})
	stdout, stderr := &logBuffer{}, &logBuffer{}
	code := serve(failingStart(t), []string{"-config", writeFile(t, file)}, nil, noCgroup, stdout, stderr, parts)
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr.String())

	lines := stdout.withMessage(t, logRedisFailed)
	require.NotEmpty(t, lines, stdout.String())
	assert.Equal(t, "WARN", lines[0]["level"])
	assert.Equal(t, "go-redis", lines[0]["component"])
	assert.Contains(t, lines[0]["error"], "connection refused")
	failed := stdout.withMessage(t, "the service can't start")
	require.Len(t, failed, 1, stdout.String())
	assert.Contains(t, failed[0]["error"], "keyvalue.Open: open the redis storage: ping Redis: ")
	assert.NotContains(t, stdout.String(), "hunter2")
	assert.Equal(t, []string{"database closed"}, db.events.all())
}

// A start that fails gives the port back, and closes the database.
func TestServeWhenTheStartFails(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := free.Addr().String()
	require.NoError(t, free.Close())

	db := &testDatabase{events: &events{}, lacksTable: "sessions"}
	file := startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": "{address: '" + address + "'}"})
	stdout := &logBuffer{}
	code := serve(failingStart(t), []string{"-config", writeFile(t, file)}, nil, noCgroup, stdout, &logBuffer{}, db.parts())
	assert.Equal(t, 1, code)
	lines := stdout.withMessage(t, "the service can't start")
	require.Len(t, lines, 1, stdout.String())
	assert.Contains(t, lines[0]["error"], "the database needs a migration. It lacks: table sessions.")
	assert.Equal(t, []string{"database closed"}, db.events.all())

	again, err := net.Listen("tcp", address)
	require.NoError(t, err, "the port is still taken")
	require.NoError(t, again.Close())
}

// A body over server.max_body_bytes doesn't reach the route when its
// Content-Length shows it. Sent in chunks, it reaches the route, whose
// decoder fails at the limit.
func TestServeLimitsTheBody(t *testing.T) {
	db := &testDatabase{events: &events{}}
	cmd := serveInBackground(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": "{address: '127.0.0.1:0', max_body_bytes: 64}"}), db)
	url := "http://" + cmd.address(t) + "/api/auth/sign-in/email"
	post := func(content io.Reader) (int, map[string]any, http.Header) {
		t.Helper()
		response, err := http.Post(url, "application/json", content)
		require.NoError(t, err)
		defer response.Body.Close()
		var answer map[string]any
		require.NoError(t, json.NewDecoder(response.Body).Decode(&answer))
		return response.StatusCode, answer, response.Header
	}

	// The route would answer this body with 400, since it isn't JSON.
	code, answer, header := post(strings.NewReader(strings.Repeat("a", 65)))
	require.Equal(t, http.StatusRequestEntityTooLarge, code, answer)
	assert.Equal(t, "request_too_large", answer["code"])
	assert.Regexp(t, "^[0-9a-f]{32}$", header.Get("X-Request-ID"))

	// Valid JSON, cut off at the limit. io.MultiReader hides the length, so
	// the client sends the body in chunks.
	body := `{"email": "ada@example.com", "password": "` + strings.Repeat("a", 64) + `"}`
	code, answer, _ = post(io.MultiReader(strings.NewReader(body)))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "request_validation_error", answer["code"])
}

// A front end on a trusted origin can call the service: its preflight lists
// the methods of the mounted routes, and it can read the answer of the body
// limit, which comes after CORS.
func TestServeAnswersCORS(t *testing.T) {
	db := &testDatabase{events: &events{}}
	cmd := serveInBackground(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{
		"server": "{address: '127.0.0.1:0', max_body_bytes: 64}",
		"router": "{base_url: https://auth.example.com, trusted_origins: ['" + trustedOrigin + "']}",
	}), db)
	base := "http://" + cmd.address(t)
	send := func(method, path string, header http.Header, body string) *http.Response {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		require.NoError(t, err)
		request.Header = header
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, response.Body)
		require.NoError(t, response.Body.Close())
		return response
	}

	answer := send(http.MethodOptions, "/api/auth/sign-in/email", preflight(trustedOrigin), "")
	assert.Equal(t, http.StatusNoContent, answer.StatusCode)
	assert.Equal(t, trustedOrigin, answer.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "GET, POST", answer.Header.Get("Access-Control-Allow-Methods"), "the methods of the routes")
	assert.Equal(t, "true", answer.Header.Get("Access-Control-Allow-Credentials"), "the default delivery is the cookie")

	answer = send(http.MethodPost, "/api/auth/sign-in/email", http.Header{"Origin": {trustedOrigin}}, strings.Repeat("a", 65))
	assert.Equal(t, http.StatusRequestEntityTooLarge, answer.StatusCode)
	assert.Equal(t, trustedOrigin, answer.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "Set-Auth-Token, Retry-After, X-Request-ID", answer.Header.Get("Access-Control-Expose-Headers"))

	answer = send(http.MethodOptions, "/api/auth/sign-in/email", preflight("https://evil.example.com"), "")
	assert.Equal(t, http.StatusForbidden, answer.StatusCode)
	assert.Empty(t, answer.Header.Get("Access-Control-Allow-Origin"))

	answer = send(http.MethodGet, pathHealthz, http.Header{}, "")
	assert.Equal(t, http.StatusOK, answer.StatusCode)
	assert.Equal(t, "Origin", answer.Header.Get("Vary"))
}

// tlsSection returns the server section that serves on a free port of
// 127.0.0.1 with the files of settings.
func tlsSection(settings TLS) string {
	return fmt.Sprintf("{address: '127.0.0.1:0', tls: {cert_file: %s, key_file: %s, interval: %s}}",
		settings.CertFile, settings.KeyFile, settings.Interval)
}

// With server.tls, the service serves its pair over TLS 1.2 or later, with
// HTTP/2, and serves a new pair once the files change.
func TestServeTLS(t *testing.T) {
	first := newPair(t, time.Now().Add(time.Hour))
	second := newPair(t, time.Now().Add(2*time.Hour))
	m := newMount(t, first.certPEM, first.keyPEM)
	db := &testDatabase{events: &events{}}
	cmd := serveInBackground(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{
		"server": tlsSection(m.settings(10 * time.Millisecond)),
	}), db)
	address := cmd.address(t)

	roots := x509.NewCertPool()
	roots.AddCert(first.cert)
	roots.AddCert(second.cert)
	// send sends GET /healthz with client, and returns the answer.
	send := func(client *http.Client) *http.Response {
		t.Helper()
		response, err := client.Get("https://" + address + pathHealthz)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, response.Body)
		require.NoError(t, response.Body.Close())
		return response
	}
	newClient := func() *http.Client {
		return &http.Client{
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true},
			Timeout:   5 * time.Second,
		}
	}
	// get sends GET /healthz on a connection of its own.
	get := func() *http.Response {
		t.Helper()
		client := newClient()
		defer client.CloseIdleConnections()
		return send(client)
	}
	answer := get()
	assert.Equal(t, http.StatusOK, answer.StatusCode)
	assert.Equal(t, "HTTP/2.0", answer.Proto)
	assert.Equal(t, first.cert.SerialNumber, answer.TLS.PeerCertificates[0].SerialNumber)
	loaded := cmd.stdout.withMessage(t, logCertificateLoaded)
	require.Len(t, loaded, 1, cmd.stdout.String())
	assert.Equal(t, first.expiresInLog, loaded[0]["expires"])

	_, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", address,
		&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11})
	assert.ErrorContains(t, err, "protocol version")

	m.put(t, second.certPEM, second.keyPEM, 0o600)
	require.Eventually(t, func() bool {
		return get().TLS.PeerCertificates[0].SerialNumber.Cmp(second.cert.SerialNumber) == 0
	}, 5*time.Second, 10*time.Millisecond, cmd.stdout.String())

	// An HTTP/2 connection that is idle when the stop begins stays open
	// until Shutdown, which closes it with a GOAWAY.
	idle := newClient()
	defer idle.CloseIdleConnections()
	require.Equal(t, "HTTP/2.0", send(idle).Proto)
	cmd.signal()
	assert.Equal(t, 0, cmd.wait(t), cmd.stdout.String())
	assert.Len(t, cmd.stdout.withMessage(t, logCertificateLoaded), 2)
	assert.Empty(t, cmd.stdout.withMessage(t, logCertificateFailed))
}

// A pair that can't be served stops the start before the database is opened.
func TestServeWithACertificateThatCantBeServed(t *testing.T) {
	first := newPair(t, time.Now().Add(time.Hour))
	m := newMount(t, first.certPEM, first.keyPEM)
	m.put(t, first.certPEM, first.keyPEM, 0o644)
	db := &testDatabase{events: &events{}}
	file := startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": tlsSection(m.settings(0))})
	stdout := &logBuffer{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second) // a start that works serves until then
	defer cancel()
	code := serve(ctx, []string{"-config", writeFile(t, file)}, nil, noCgroup, stdout, &logBuffer{}, db.parts())
	assert.Equal(t, 1, code)
	lines := stdout.withMessage(t, "the certificate can't be loaded")
	require.Len(t, lines, 1, stdout.String())
	assert.Equal(t, "ERROR", lines[0]["level"])
	assert.Contains(t, lines[0][telemetry.FieldError], "server.tls.key_file: ")
	assert.Contains(t, lines[0][telemetry.FieldError], "which lets other users read it")
	assert.Empty(t, db.dsn, "the database was opened")
	assert.Empty(t, stdout.withMessage(t, logServing))
}

// A route at the path of a probe makes the start fail, and the log names it.
// With external tokens on, the key set is at jwt.jwks_path, which the file
// sets.
func TestServeRefusesARouteAtTheProbesPath(t *testing.T) {
	db := &testDatabase{events: &events{}}
	file := startFile(secretFiles(t), "https://m.example.com", map[string]string{
		"server": "{address: '127.0.0.1:0'}",
		"jwt":    "{audiences: {external: [https://api.example.com]}, jwks_path: " + pathHealthz + "}",
	})
	stdout := &logBuffer{}
	code := serve(failingStart(t), []string{"-config", writeFile(t, file)}, nil, noCgroup, stdout, &logBuffer{}, db.parts())
	assert.Equal(t, 1, code)
	lines := stdout.withMessage(t, "the service can't start")
	require.Len(t, lines, 1, stdout.String())
	assert.Contains(t, lines[0]["error"], "nethttp: cannot mount GET /healthz: ")
	assert.Equal(t, []string{"database closed"}, db.events.all())
}

// A stop that fails ends the command with 1, and the log says what failed.
func TestServeWhenTheStopFails(t *testing.T) {
	db := &testDatabase{events: &events{}, closeErr: errors.New("the pool is stuck")}
	cmd := serveInBackground(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": "{address: '127.0.0.1:0'}"}), db)
	cmd.address(t)
	cmd.signal()
	assert.Equal(t, 1, cmd.wait(t))
	lines := cmd.stdout.withMessage(t, "the service didn't stop cleanly")
	require.Len(t, lines, 1, cmd.stdout.String())
	assert.Equal(t, "close the database: the pool is stuck", lines[0]["error"])
	assert.Empty(t, cmd.stdout.withMessage(t, logStopped))
}

// prepare joins its problems, and a lone error is one problem.
func TestProblemsOf(t *testing.T) {
	first, second := errors.New("first"), errors.New("second")
	assert.Equal(t, []error{first, second}, problemsOf(errors.Join(first, second)))
	assert.Equal(t, []error{first}, problemsOf(first))
}

func TestServeUsage(t *testing.T) {
	code, _, stderr := runWith([]string{"serve", "-h"})
	assert.Equal(t, 0, code)
	assert.True(t, strings.HasPrefix(stderr, "Usage: behemothd serve [-config file]\n"), stderr)
	assert.Contains(t, stderr, `(default "/etc/behemoth/config.yaml")`)

	code, stdout, stderr := runWith([]string{"serve", "config.yaml"})
	assert.Equal(t, 2, code)
	assert.Empty(t, stdout)
	assert.True(t, strings.HasPrefix(stderr, `behemothd serve: unexpected argument "config.yaml"`), stderr)

	code, stdout, stderr = runWith([]string{"serve", "-port", "8080"})
	assert.Equal(t, 2, code)
	assert.Empty(t, stdout)
	assert.True(t, strings.HasPrefix(stderr, "flag provided but not defined: -port"), stderr)
}

func TestHTTPServerTakesTheSettings(t *testing.T) {
	settings := Server{ReadHeaderTimeout: 1 * time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 4 * time.Second}
	errorLog := log.New(&logBuffer{}, "", 0)
	server := settings.httpServer(http.NotFoundHandler(), errorLog)
	assert.Equal(t, settings.ReadHeaderTimeout, server.ReadHeaderTimeout)
	assert.Equal(t, settings.ReadTimeout, server.ReadTimeout)
	assert.Equal(t, settings.WriteTimeout, server.WriteTimeout)
	assert.Equal(t, settings.IdleTimeout, server.IdleTimeout)
	assert.Same(t, errorLog, server.ErrorLog)
	assert.NotNil(t, server.Handler)
}

// untilSettings returns the settings of serveUntil's tests, with the time
// that a stop may take.
func untilSettings(shutdown time.Duration) Server {
	return Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: time.Minute, ShutdownTimeout: shutdown}
}

// serveUntilInBackground runs serveUntil on listener with handler and
// settings. It returns the channel that receives serveUntil's result.
func serveUntilInBackground(ctx context.Context, listener net.Listener, handler http.Handler, settings Server, notReady func(), stop func(context.Context) error) <-chan error {
	result := make(chan error, 1)
	go func() {
		result <- serveUntil(ctx, listener, settings.httpServer(handler, nil), settings, quiet().Logger, notReady, stop)
	}()
	return result
}

// slowRequest is a handler that waits for the test to release it.
type slowRequest struct {
	entered  chan struct{} // closed when the request reaches the handler
	release  chan struct{} // closed by the test
	happened *events
}

func newSlowRequest(happened *events) *slowRequest {
	return &slowRequest{entered: make(chan struct{}), release: make(chan struct{}), happened: happened}
}

func (s *slowRequest) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	close(s.entered)
	<-s.release
	s.happened.add("request finished")
	w.WriteHeader(http.StatusNoContent)
}

// get sends a request to address in the background. It returns a channel
// that receives the status of the answer, or 0 when the request failed.
func get(address string) <-chan int {
	status := make(chan int, 1)
	go func() {
		response, err := http.Get("http://" + address)
		if err != nil {
			status <- 0
			return
		}
		_ = response.Body.Close()
		status <- response.StatusCode
	}()
	return status
}

// within returns what arrives on c, or fails the test after 5 seconds.
func within[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived")
		var zero T
		return zero
	}
}

// stopRecorder is the stop of serveUntil's tests. It records when it ran,
// and whether its context had already ended.
type stopRecorder struct {
	happened *events
	ran      time.Time
	ctxErr   error
	deadline time.Time
}

func (s *stopRecorder) stop(ctx context.Context) error {
	s.happened.add("stop")
	s.ran = time.Now()
	s.ctxErr = ctx.Err()
	s.deadline, _ = ctx.Deadline()
	return nil
}

// The stop waits for the request in progress, and closes the instance and the
// database after it.
func TestServeUntilFinishesTheRequestsBeforeTheStop(t *testing.T) {
	happened := &events{}
	handler, recorder := newSlowRequest(happened), &stopRecorder{happened: happened}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	ctx, signal := context.WithCancel(t.Context())
	settings := untilSettings(5 * time.Second)
	result := serveUntilInBackground(ctx, listener, handler, settings, func() {}, recorder.stop)

	status := get(address)
	<-handler.entered
	signaled := time.Now()
	signal()
	// The server takes no connection once the stop has begun.
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", address)
		if err == nil {
			_ = conn.Close()
		}
		return err != nil
	}, 5*time.Second, 10*time.Millisecond)
	assert.Empty(t, happened.all(), "the stop ran before the request finished")

	close(handler.release)
	assert.Equal(t, http.StatusNoContent, within(t, status))
	require.NoError(t, within(t, result))
	returned := time.Now()
	assert.Equal(t, []string{"request finished", "stop"}, happened.all())
	assert.NoError(t, recorder.ctxErr)
	// The stop began between the signal and the return, and its deadline is
	// ShutdownTimeout after that, however long the steps between took.
	assert.WithinRange(t, recorder.deadline, signaled.Add(settings.ShutdownTimeout), returned.Add(settings.ShutdownTimeout))
}

// When the time runs out, the request's connection is closed, and the
// instance and the database are closed all the same.
func TestServeUntilCutsOffARequestThatTakesTooLong(t *testing.T) {
	happened := &events{}
	handler, recorder := newSlowRequest(happened), &stopRecorder{happened: happened}
	defer close(handler.release)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, signal := context.WithCancel(t.Context())
	result := serveUntilInBackground(ctx, listener, handler, untilSettings(50*time.Millisecond), func() {}, recorder.stop)

	status := get(listener.Addr().String())
	<-handler.entered
	signal()
	err = within(t, result)
	assert.ErrorContains(t, err, "the requests in progress didn't finish: ")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, 0, within(t, status), "the request got an answer")
	assert.Equal(t, []string{"stop"}, happened.all())
	assert.ErrorIs(t, recorder.ctxErr, context.DeadlineExceeded)
}

// During the delay, /readyz fails and the server still answers, each time on
// a connection that it closes after the answer. The delay comes before the
// time of the stop, and isn't part of it.
func TestServeUntilServesDuringTheDelay(t *testing.T) {
	happened := &events{}
	recorder := &stopRecorder{happened: happened}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	url := "http://" + listener.Addr().String()
	settings := untilSettings(5 * time.Second)
	settings.ShutdownDelay = 300 * time.Millisecond
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	ctx, signal := context.WithCancel(t.Context())
	result := serveUntilInBackground(ctx, listener, handler, settings, func() { happened.add("not ready") }, recorder.stop)

	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	answer := func() *http.Response {
		t.Helper()
		response, err := client.Get(url)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusNoContent, response.StatusCode)
		return response
	}
	assert.False(t, answer().Close, "the connection closes before the stop")

	signaled := time.Now()
	signal()
	require.Eventually(t, func() bool { return len(happened.all()) > 0 }, 5*time.Second, time.Millisecond)
	assert.True(t, answer().Close, "the connection stays open during the delay")
	assert.Equal(t, []string{"not ready"}, happened.all(), "the stop ran during the delay")

	require.NoError(t, within(t, result))
	assert.Equal(t, []string{"not ready", "stop"}, happened.all())
	assert.GreaterOrEqual(t, recorder.ran.Sub(signaled), settings.ShutdownDelay)
	assert.False(t, recorder.deadline.Before(signaled.Add(settings.ShutdownDelay+settings.ShutdownTimeout)),
		"the delay is part of the time of the stop: %s", recorder.deadline.Sub(signaled))
}

// A listener that fails during the delay ends it.
func TestServeUntilEndsTheDelayWhenTheListenerFails(t *testing.T) {
	happened := &events{}
	recorder := &stopRecorder{happened: happened}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	settings := untilSettings(5 * time.Second)
	settings.ShutdownDelay = time.Minute
	ctx, signal := context.WithCancel(t.Context())
	result := serveUntilInBackground(ctx, listener, http.NotFoundHandler(), settings, func() { happened.add("not ready") }, recorder.stop)

	signal()
	require.Eventually(t, func() bool { return len(happened.all()) > 0 }, 5*time.Second, time.Millisecond)
	require.NoError(t, listener.Close())
	err = within(t, result)
	assert.ErrorContains(t, err, "the listener failed: ")
	assert.ErrorIs(t, err, net.ErrClosed)
	assert.Equal(t, []string{"not ready", "stop"}, happened.all())
}

// failingListener fails each Accept. The first failures can be temporary,
// which net/http logs and retries.
type failingListener struct {
	mu        sync.Mutex
	temporary int // the number of temporary failures left
}

type temporaryError struct{}

func (temporaryError) Error() string   { return "too many open files" }
func (temporaryError) Timeout() bool   { return false }
func (temporaryError) Temporary() bool { return true }

func (l *failingListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.temporary > 0 {
		l.temporary--
		return nil, temporaryError{}
	}
	return nil, errors.New("the socket is gone")
}

func (*failingListener) Close() error   { return nil }
func (*failingListener) Addr() net.Addr { return &net.TCPAddr{} }

// A listener that fails stops the service as a signal does, and the failure
// is reported. net/http's own messages go to the error log.
func TestServeUntilStopsWhenTheListenerFails(t *testing.T) {
	happened := &events{}
	recorder := &stopRecorder{happened: happened}
	errorLog := &logBuffer{}
	settings := untilSettings(time.Second)
	err := serveUntil(t.Context(), &failingListener{temporary: 1}, settings.httpServer(http.NotFoundHandler(), log.New(errorLog, "", 0)),
		settings, quiet().Logger, func() { happened.add("not ready") }, recorder.stop)
	assert.EqualError(t, err, "the listener failed: the socket is gone")
	assert.Equal(t, []string{"stop"}, happened.all())
	assert.NoError(t, recorder.ctxErr)
	assert.Contains(t, errorLog.String(), "Accept error: too many open files")
}
