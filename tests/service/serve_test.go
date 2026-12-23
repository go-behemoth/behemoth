package service_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/webhook"
)

// webhookSecret signs the messages that the service posts.
const webhookSecret = "whsec_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

// process is the program, run in the background with the file of a
// deployment. Its log is JSON lines on standard output.
type process struct {
	t      *testing.T
	cmd    *exec.Cmd
	stderr bytes.Buffer
	done   chan struct{} // closed once the program has exited and its log is read

	mu       sync.Mutex
	lines    []map[string]any
	notJSON  []string
	exitCode int
}

// start runs a command of the program, with an address that lets the system
// pick a free port, and the variables in env (name=value). The test's end
// kills it.
func (d deployment) start(command string, env ...string) *process {
	d.t.Helper()
	p := &process{t: d.t, done: make(chan struct{})}
	p.cmd = exec.Command(os.Args[0], command, "-config", filepath.Join(d.dir, "config.yaml"))
	p.cmd.Env = append(append(os.Environ(), runAsProgram+"=1", "BEHEMOTH_CONFIG__SERVER__ADDRESS=127.0.0.1:0"), env...)
	p.cmd.Stderr = &p.stderr
	stdout, err := p.cmd.StdoutPipe()
	require.NoError(d.t, err)
	require.NoError(d.t, p.cmd.Start())
	go func() {
		defer close(p.done)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			var fields map[string]any
			p.mu.Lock()
			if json.Unmarshal(scanner.Bytes(), &fields) == nil {
				p.lines = append(p.lines, fields)
			} else {
				p.notJSON = append(p.notJSON, scanner.Text())
			}
			p.mu.Unlock()
		}
		_ = p.cmd.Wait() // after the last read, as exec asks
		p.mu.Lock()
		p.exitCode = p.cmd.ProcessState.ExitCode()
		p.mu.Unlock()
	}()
	d.t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.done
	})
	return p
}

// line returns the first line of the log whose msg is msg, or nil.
func (p *process) line(msg string) map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, line := range p.lines {
		if line["msg"] == msg {
			return line
		}
	}
	return nil
}

// log returns the log so far, for a failure's message.
func (p *process) log() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	for _, line := range p.lines {
		text, _ := json.Marshal(line)
		b.Write(text)
		b.WriteByte('\n')
	}
	return b.String() + strings.Join(p.notJSON, "\n")
}

// waitFor waits for the line whose msg is msg, and returns it.
func (p *process) waitFor(msg string) map[string]any {
	p.t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		if line := p.line(msg); line != nil {
			return line
		}
		select {
		case <-p.done:
			p.t.Fatalf("the program exited without the line %q:\n%s%s", msg, p.log(), p.stderr.String())
		case <-deadline:
			p.t.Fatalf("no line %q:\n%s", msg, p.log())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// exited reports whether the program has exited.
func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// wait waits for the program to exit, and returns its exit code. Every line
// of its log has to be JSON.
func (p *process) wait() int {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		p.t.Fatalf("the program didn't exit:\n%s", p.log())
	}
	assert.Empty(p.t, p.notJSON, "lines of the log that aren't JSON")
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitCode
}

// receiver is the service that the mail is posted to. It holds each request
// until the test releases it.
type receiver struct {
	*httptest.Server
	arrived chan string // the recipient of each message, when it arrives
	release chan struct{}

	mu       sync.Mutex
	received []string // the recipients of the messages that were answered
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{arrived: make(chan string, 10), release: make(chan struct{})}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil || webhook.Verify(req.Header, body, time.Now(), webhookSecret) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var message struct {
			Data struct {
				To string `json:"to"`
			} `json:"data"`
		}
		_ = json.Unmarshal(body, &message)
		r.arrived <- message.Data.To
		<-r.release
		r.mu.Lock()
		r.received = append(r.received, message.Data.To)
		r.mu.Unlock()
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) answered() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.received...)
}

// writeSecrets writes the master secret of the file that configure writes,
// and the secret of the mail sender, in the file mail.
func (d deployment) writeSecrets() {
	d.t.Helper()
	require.NoError(d.t, os.Mkdir(filepath.Join(d.dir, "nowhere"), 0o700))
	for name, content := range map[string]string{"nowhere/1": strings.Repeat("ab", 32), "nowhere/current": "1", "mail": webhookSecret} {
		require.NoError(d.t, os.WriteFile(filepath.Join(d.dir, name), []byte(content), 0o600))
	}
}

// introspected checks that a service with key learns of a sign-out at once,
// whether it names the session of cookie by its token or by its ID. An ID that
// a database could fail on, or could take for another one, is no session.
func introspected(t *testing.T, base, key string, cookie *http.Cookie) {
	t.Helper()
	// ask returns whether the session that body names is active, and its ID.
	ask := func(body map[string]string) (active bool, id string) {
		t.Helper()
		data, err := json.Marshal(body)
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/session/introspect", bytes.NewReader(data))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+key)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode, "%q", body)
		var answer struct {
			Active  bool
			Session struct{ ID string }
		}
		require.NoError(t, json.NewDecoder(response.Body).Decode(&answer))
		return answer.Active, answer.Session.ID
	}
	active, id := ask(map[string]string{"token": cookie.Value})
	require.True(t, active)
	require.NotEmpty(t, id)
	active, _ = ask(map[string]string{"session_id": id})
	assert.True(t, active)
	for _, other := range []string{strings.ToUpper(id), id + " ", id + "\x00", "\x00", strings.Repeat("a", 10_000), "é"} {
		active, _ = ask(map[string]string{"session_id": other})
		assert.False(t, active, "%.50q", other)
	}

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/sign-out", nil)
	require.NoError(t, err)
	request.AddCookie(cookie)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)
	for name, value := range map[string]string{"token": cookie.Value, "session_id": id} {
		active, _ = ask(map[string]string{name: value})
		assert.False(t, active, "by %s, after the sign-out", name)
	}
}

// serve runs the service on a database: a start that the missing migration
// refuses, then a sign-up and a sign-in, and a stop on SIGTERM. During the
// stop's delay, /readyz fails and a sign-in still works. Then the stop
// finishes a request in progress and sends the mail that is still on its way.
func serve(t *testing.T, dialect dialect, dsn string) {
	mail := newReceiver(t)
	d := newDeployment(t, dialect.adapter, dsn)
	const delay = 2 * time.Second
	d.configure("{}", "{emailpassword: , magiclink: {link_url: https://app.example.com/auth/magic}}",
		"mail: {url: "+mail.URL+"/mail, secret: {file: "+d.dir+"/mail}}", "server: {shutdown_delay: "+delay.String()+"}",
		"services: {orders: {key: {file: "+d.dir+"/orders}, permissions: ['session:introspect']}}")
	d.writeSecrets()
	serviceKey := core.ServiceKeyPrefix + strings.Repeat("cd", 32)
	require.NoError(t, os.WriteFile(filepath.Join(d.dir, "orders"), []byte(serviceKey+"\n"), 0o600))

	// Before its migration, the service doesn't start.
	refused := d.start("serve")
	assert.Equal(t, 1, refused.wait())
	line := refused.line("the service can't start")
	require.NotNil(t, line, refused.log())
	assert.Contains(t, line["error"], "the database needs a migration. It lacks: table ")
	assert.Nil(t, refused.line("serving"))

	d.succeeds("migrate", "-confirm")
	p := d.start("serve")
	address := p.waitFor("serving")["address"].(string)
	base := "http://" + address + "/api/auth"
	// send sends a request with client and the headers in header, and
	// returns the answer, its body read.
	send := func(client *http.Client, method, url, body string, header ...string) *http.Response {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(header); i += 2 {
			request.Header.Set(header[i], header[i+1])
		}
		response, err := client.Do(request)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, response.Body)
		require.NoError(t, response.Body.Close())
		return response
	}
	post := func(path, body string) int {
		t.Helper()
		return send(http.DefaultClient, http.MethodPost, base+path, body).StatusCode
	}
	probe := func(client *http.Client, path string) int {
		t.Helper()
		return send(client, http.MethodGet, "http://"+address+path, "").StatusCode
	}
	assert.Equal(t, http.StatusOK, probe(http.DefaultClient, "/healthz"))
	assert.Equal(t, http.StatusOK, probe(http.DefaultClient, "/readyz"), "the database doesn't answer")
	const credentials = `{"email": "ada@example.com", "password": "correct horse battery staple"}`
	assert.Equal(t, http.StatusCreated, post("/sign-up/email", credentials))
	assert.Equal(t, http.StatusOK, post("/sign-in/email", credentials))

	// A front end on the trusted origin signs in as a browser does: a
	// preflight, then the request, whose answer sets the session cookie.
	const app = "https://app.example.com"
	allowed := send(http.DefaultClient, http.MethodOptions, base+"/sign-in/email", "",
		"Origin", app, "Access-Control-Request-Method", "POST", "Access-Control-Request-Headers", "content-type")
	assert.Equal(t, http.StatusNoContent, allowed.StatusCode)
	assert.Equal(t, app, allowed.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "true", allowed.Header.Get("Access-Control-Allow-Credentials"))
	assert.Contains(t, allowed.Header.Get("Access-Control-Allow-Methods"), "POST")
	signedIn := send(http.DefaultClient, http.MethodPost, base+"/sign-in/email", credentials, "Origin", app)
	assert.Equal(t, http.StatusOK, signedIn.StatusCode)
	assert.Equal(t, app, signedIn.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "true", signedIn.Header.Get("Access-Control-Allow-Credentials"))
	require.NotEmpty(t, signedIn.Cookies(), "the sign-in set no cookie")

	introspected(t, base, serviceKey, signedIn.Cookies()[0])

	// The mail of a magic link is sent in the background. The receiver holds
	// it until the end.
	assert.Equal(t, http.StatusOK, post("/sign-in/magic-link", `{"email": "ada@example.com"}`))
	select {
	case to := <-mail.arrived:
		assert.Equal(t, "ada@example.com", to)
	case <-time.After(10 * time.Second):
		t.Fatal("no mail arrived")
	}

	// A sign-in whose body is still on its way when the stop begins.
	body, writer := io.Pipe()
	wroteHeaders := make(chan struct{})
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{WroteHeaders: func() { close(wroteHeaders) }})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/sign-in/email", body)
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	status := make(chan int, 1)
	go func() {
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			status <- 0
			return
		}
		_ = response.Body.Close()
		status <- response.StatusCode
	}()
	<-wroteHeaders
	_, err = writer.Write([]byte(credentials[:20]))
	require.NoError(t, err)
	// Time for the service to take the connection and read the headers. A
	// connection that it hasn't taken yet is refused when the stop begins.
	time.Sleep(200 * time.Millisecond)

	// The delay begins after the signal arrives, so it ends after
	// signaled+delay.
	signaled := time.Now()
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	p.waitFor("stopping")

	// During the delay, the platform sees that the service isn't ready, and
	// the requests that it still sends get their answers. A client of its own
	// has no connection that the stop closed.
	during := &http.Client{Transport: &http.Transport{}}
	defer during.CloseIdleConnections()
	assert.Equal(t, http.StatusServiceUnavailable, probe(during, "/readyz"))
	assert.Equal(t, http.StatusOK, probe(during, "/healthz"))
	signIn := send(during, http.MethodPost, base+"/sign-in/email", credentials)
	assert.Equal(t, http.StatusOK, signIn.StatusCode)
	assert.True(t, signIn.Close, "the connection stays open after the answer")
	assert.Less(t, time.Since(signaled), delay, "the requests took longer than the delay")

	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", address)
		if err == nil {
			_ = conn.Close()
		}
		return err != nil
	}, delay+5*time.Second, 20*time.Millisecond, "the service still takes connections")
	assert.GreaterOrEqual(t, time.Since(signaled), delay, "the service stopped taking connections before the delay ended")

	_, err = writer.Write([]byte(credentials[20:]))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	assert.Equal(t, http.StatusOK, <-status, "the request in progress didn't finish")

	// The service waits for the mail before it closes the database.
	time.Sleep(300 * time.Millisecond)
	assert.False(t, p.exited(), "the program exited before the mail was sent")
	assert.Empty(t, mail.answered())
	close(mail.release)
	assert.Equal(t, 0, p.wait(), p.log())
	assert.Equal(t, []string{"ada@example.com"}, mail.answered())
	assert.NotNil(t, p.line("stopped"))
	assert.Empty(t, p.stderr.String())
}
