package lab

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// startLimit is how long a replica may take to answer requests.
const startLimit = 60 * time.Second

// Replica is one copy of Behemoth. It keeps its name, its place behind the
// gateway, and its log when Restart gives it a new program.
type Replica struct {
	name   string
	lane   int // the gateway's lane that leads here only, or 0 without a gateway
	lines  *logLines
	now    atomic.Pointer[program]
	away   atomic.Bool // whether the lab sends it no requests, because it was killed or is restarting
	frozen atomic.Bool // see Freeze
}

// newReplica returns a replica that runs p, which logs to lines. Without a p, it
// runs nothing until Restart.
func newReplica(name string, lines *logLines, p *program) *Replica {
	r := &Replica{name: name, lines: lines}
	r.now.Store(p)
	r.away.Store(p == nil)
	return r
}

// The program that a replica runs now does these. They are described there.
func (r *Replica) stop() error {
	// The transport may have opened a connection that no request has used. A
	// server that stops waits 5 seconds for one.
	connections.CloseIdleConnections()
	return r.now.Load().stop()
}
func (r *Replica) exited() string {
	if p := r.now.Load(); p != nil {
		return p.exited()
	}
	return "never ran"
}
func (r *Replica) kill() {
	_ = r.thaw() // Docker kills no paused container
	if p := r.now.Load(); p != nil {
		p.kill()
	}
}

// program is one run of a replica, from its start to its end. startProgram runs
// it in a process or a container of its own, and startInside in the test's
// process.
type program struct {
	container string            // the name of its container, or empty
	address   string            // where Behemoth's routes are, or empty for one in the test's process
	public    http.RoundTripper // leads to Behemoth's routes
	control   http.RoundTripper // leads to the operations without a route

	// stop asks the program to stop, and waits for it. It returns an error
	// when the program did not stop as it should.
	stop func() error
	// kill ends the program without asking it. It does nothing after stop.
	kill func()
	// exited returns how the program ended, or an empty text while it runs.
	exited func() string
	// pause stops the program where it is, and resume lets it go on.
	pause, resume func() error
	// printed returns what an ended program wrote to standard error, where a
	// panic and a report of the race detector go.
	printed func() string
}

// logLines are the lines that a replica has logged. As an io.Writer, it takes
// one line in each call, as package slog writes them.
type logLines struct {
	mu  sync.Mutex
	all []string
	cut map[int]bool // the lines that a kill cut off, by their index in all
}

// addCut adds the start of a line whose program was killed while it wrote it.
func (l *logLines) addCut(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cut == nil {
		l.cut = map[int]bool{}
	}
	l.cut[len(l.all)] = true
	l.all = append(l.all, line)
}

// isCut reports whether a kill cut off line n.
func (l *logLines) isCut(n int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cut[n]
}

func (l *logLines) Write(line []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, strings.TrimSuffix(string(line), "\n"))
	return len(line), nil
}

// log returns the lines that the replica has logged.
func (r *Replica) log() []string { return r.lines.copy() }

func (l *logLines) copy() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.all...)
}

// tail returns the last lines, for the message of a failure.
func (l *logLines) tail() string {
	lines := l.copy()
	return strings.Join(lines[max(0, len(lines)-40):], "\n")
}

// killedCode is the exit code of a container whose process was killed.
const killedCode = 128 + 9

// process is a replica's program in a process of its own: the test binary, which
// runs runReplica. For a replica in a container, it is the docker command that
// runs the container. That command passes on the input, the output, SIGTERM, and
// the exit code.
type process struct {
	program
	name   string // of the replica
	lines  *logLines
	memory int // the memory limit of its container, in MiB
	cmd    *exec.Cmd
	stdin  io.Closer
	done   chan struct{} // closed once the process has exited and its output is read
	stderr bytes.Buffer  // read it after done
	how    string        // how it ended; read it after done
	byLab  atomic.Bool   // whether the lab killed its container
}

// startReplica starts a replica at a place, and returns once it answers
// requests. It passes the replica's start and end to note, for the timeline.
func startReplica(t testing.TB, coverDir, name string, cfg systemConfig, at place, note func(format string, args ...any)) (*Replica, error) {
	t.Helper()
	lines := &logLines{}
	p, err := startProgram(t, coverDir, name, cfg, at, lines, note)
	if err != nil {
		return nil, err
	}
	return newReplica(name, lines, p), nil
}

// startProgram starts the program of the replica called name, which logs to
// lines. It does the rest of startReplica.
func startProgram(t testing.TB, coverDir, name string, cfg systemConfig, at place, lines *logLines, note func(format string, args ...any)) (*program, error) {
	t.Helper()
	r, serving, err := launch(t, coverDir, name, cfg, at, lines, logServing, note)
	if err != nil {
		return nil, err
	}
	select {
	case <-serving:
		note("%s answers", name)
		if r.container != "" {
			t.Logf("%s answers at %s, container %s", name, r.address, r.container)
		} else {
			t.Logf("%s answers at %s, process %d", name, r.address, r.cmd.Process.Pid)
		}
		return &r.program, nil
	case <-r.done:
		return nil, fmt.Errorf("%s %s while it started: %s\n%s", name, r.how, r.stderr.String(), lines.tail())
	case <-time.After(startLimit):
		r.end()
		return nil, fmt.Errorf("%s did not start within %s:\n%s", name, startLimit, lines.tail())
	}
}

// launch starts a program, and doesn't wait for it. It closes the channel that it
// returns when the program logs the message awaited.
func launch(t testing.TB, coverDir, name string, cfg systemConfig, at place, lines *logLines, awaited string, note func(format string, args ...any)) (*process, chan struct{}, error) {
	t.Helper()
	config, err := json.Marshal(cfg)
	if err != nil {
		return nil, nil, err
	}
	r := &process{name: name, lines: lines, memory: at.limits.memory, done: make(chan struct{})}
	r.stop, r.kill, r.exited, r.printed = r.terminate, r.end, r.ended, r.stderr.String
	r.pause = func() error { return r.freeze(true) }
	r.resume = func() error { return r.freeze(false) }
	if at.image != "" {
		r.container = at.network + "-" + strings.ReplaceAll(name, " ", "-")
	}
	if r.cmd, err = at.command(r.container, cfg.Listen); err != nil {
		return nil, nil, err
	}
	r.cmd.Env = append(os.Environ(), replicaVariable+"="+string(config))
	if testing.CoverMode() != "" {
		// A binary built with -cover complains on standard error without it.
		r.cmd.Env = append(r.cmd.Env, "GOCOVERDIR="+coverDir)
	}
	r.cmd.Stderr = &r.stderr
	if r.stdin, err = r.cmd.StdinPipe(); err != nil {
		return nil, nil, err
	}
	stdout, err := r.cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := r.cmd.Start(); err != nil {
		return nil, nil, err
	}
	logged := make(chan struct{})
	note("%s starts", name)
	go func() {
		defer close(r.done)
		r.read(stdout, awaited, logged)
		note("%s %s", name, r.how)
	}()
	return r, logged, nil
}

// read collects the log until the process exits, and then removes its container.
// It closes logged when the program logs the message awaited.
func (r *process) read(stdout io.Reader, awaited string, logged chan struct{}) {
	lines := bufio.NewReader(stdout)
	for {
		line, err := lines.ReadString('\n')
		if err != nil && line != "" {
			r.lines.addCut(line)
		} else if line = strings.TrimSuffix(line, "\n"); line != "" {
			_, _ = r.lines.Write([]byte(line))
			var fields struct{ Msg, Address, Control string }
			if logged != nil && json.Unmarshal([]byte(line), &fields) == nil && fields.Msg == awaited {
				r.address, r.public, r.control = fields.Address, reroute{fields.Address}, reroute{fields.Control}
				close(logged)
				logged = nil
			}
		}
		if err != nil {
			break
		}
	}
	_ = r.cmd.Wait()                                    // after the last read, as package exec asks
	r.how = "ended with " + r.cmd.ProcessState.String() // such as "exit status 1" or "signal: killed"
	if r.container == "" {
		return
	}
	overLimit := fmt.Sprintf("because it used more memory than its limit of %d MiB", r.memory)
	full, err := docker("inspect", "--format", "{{.State.OOMKilled}}", r.container)
	switch {
	case err == nil && full == "true":
		r.how += ", " + overLimit
	case r.cmd.ProcessState.ExitCode() != killedCode:
	case r.byLab.Load():
		r.how = "was killed by the lab"
	default:
		r.how += ", probably " + overLimit
	}
	_, _ = docker("rm", "--force", r.container) // Ryuk removes it otherwise
}

// ended is the program's exited.
func (r *process) ended() string {
	select {
	case <-r.done:
		return r.how
	default:
		return ""
	}
}

// terminate is the program's stop. It returns an error when the program had to
// be killed, exited with a failure, or wrote to standard error.
func (r *process) terminate() error {
	_ = r.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-r.done:
	case <-time.After(stopLimit + 5*time.Second):
		r.end()
		return fmt.Errorf("%s did not stop within %s", r.name, stopLimit)
	}
	_ = r.stdin.Close()
	return r.failure()
}

// failure returns an error when a program that has ended exited with a failure, or
// wrote to standard error.
func (r *process) failure() error {
	if r.cmd.ProcessState.ExitCode() != 0 || r.stderr.Len() > 0 {
		return fmt.Errorf("%s %s, and wrote:\n%s", r.name, r.how, r.stderr.String())
	}
	return nil
}

// freeze is the program's pause and resume. The kernel stops a process at once,
// wherever it is, and its connections stay open.
func (r *process) freeze(on bool) error {
	if r.container != "" {
		command := "unpause"
		if on {
			command = "pause"
		}
		_, err := docker(command, r.container)
		return err
	}
	if on {
		return r.cmd.Process.Signal(syscall.SIGSTOP)
	}
	return r.cmd.Process.Signal(syscall.SIGCONT)
}

// end is the program's kill.
func (r *process) end() {
	if r.ended() != "" {
		return
	}
	if r.container != "" {
		// The docker command exits once the container has ended, and then
		// reports how. The container may have ended by itself just before.
		r.byLab.Store(true)
		_, _ = docker("kill", r.container)
		select {
		case <-r.done:
			return
		case <-time.After(dockerLimit):
		}
	}
	_ = r.cmd.Process.Kill()
	<-r.done
}

// ask sends a request to Behemoth's routes in the replica.
func (r *Replica) ask(req *http.Request) (*http.Response, error) {
	return r.send(req, func(p *program) http.RoundTripper { return p.public })
}

// send sends a request to one of the replica's two listeners. A replica that has
// ended refuses it at once. Without that, a request to the address of a container
// that is gone waits until it times out.
func (r *Replica) send(req *http.Request, listener func(p *program) http.RoundTripper) (*http.Response, error) {
	p := r.now.Load()
	if p == nil {
		return nil, errors.New("lab: the replica does not run")
	}
	if how := p.exited(); how != "" {
		return nil, fmt.Errorf("lab: %s %s", r.name, how)
	}
	return listener(p).RoundTrip(req)
}

// call runs an operation of the replica's control listener.
func (r *Replica) call(ctx context.Context, path string, in controlRequest) (controlAnswer, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return controlAnswer{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://control.lab.test"+path, bytes.NewReader(body))
	if err != nil {
		return controlAnswer{}, err
	}
	res, err := r.send(req, func(p *program) http.RoundTripper { return p.control })
	if err != nil {
		return controlAnswer{}, err
	}
	defer res.Body.Close()
	var out controlAnswer
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return controlAnswer{}, err
	}
	if out.Error != "" {
		return out, errors.New(out.Error)
	}
	return out, nil
}
