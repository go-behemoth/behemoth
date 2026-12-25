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

// Replica is one running copy of Behemoth. startReplica runs it in a process or
// a container of its own, and startInside in the test's process.
type Replica struct {
	name      string
	container string            // the name of its container, or empty
	address   string            // where Behemoth's routes are, or empty for one in the test's process
	lane      int               // the gateway's lane that leads here only, or 0 without a gateway
	public    http.RoundTripper // leads to Behemoth's routes, or is nil when nothing runs
	control   http.RoundTripper // leads to the operations without a route
	lines     *logLines
	killed    atomic.Bool // whether the lab killed it, and expects no answer from it

	// stop asks the replica to stop, and waits for it. It returns an error
	// when the replica did not stop as it should.
	stop func() error
	// kill ends the replica without asking it. It does nothing after stop.
	kill func()
	// exited returns how the replica ended, or an empty text while it runs.
	exited func() string
}

// logLines are the lines that a replica has logged. As an io.Writer, it takes
// one line in each call, as package slog writes them.
type logLines struct {
	mu  sync.Mutex
	all []string
}

func (l *logLines) Write(line []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, strings.TrimSuffix(string(line), "\n"))
	return len(line), nil
}

// log returns the lines that the replica has logged.
func (r *Replica) log() []string {
	r.lines.mu.Lock()
	defer r.lines.mu.Unlock()
	return append([]string(nil), r.lines.all...)
}

// tail returns the last lines of the log, for the message of a failure.
func (r *Replica) tail() string {
	lines := r.log()
	return strings.Join(lines[max(0, len(lines)-40):], "\n")
}

// killedCode is the exit code of a container whose process was killed.
const killedCode = 128 + 9

// process is a replica in a process of its own: the test binary, which runs
// runReplica. For a replica in a container, it is the docker command that runs
// the container. That command passes on the input, the output, SIGTERM, and the
// exit code.
type process struct {
	*Replica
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
func startReplica(t testing.TB, name string, cfg systemConfig, at place, note func(format string, args ...any)) (*Replica, error) {
	t.Helper()
	config, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	r := &process{Replica: &Replica{name: name, lines: &logLines{}}, memory: at.limits.memory, done: make(chan struct{})}
	r.stop, r.kill, r.exited = r.terminate, r.end, r.ended
	if at.image != "" {
		r.container = at.network + "-" + strings.ReplaceAll(name, " ", "-")
	}
	if r.cmd, err = at.command(r.container); err != nil {
		return nil, err
	}
	r.cmd.Env = append(os.Environ(), replicaVariable+"="+string(config))
	if testing.CoverMode() != "" {
		// A binary built with -cover complains on standard error without it.
		r.cmd.Env = append(r.cmd.Env, "GOCOVERDIR="+t.TempDir())
	}
	r.cmd.Stderr = &r.stderr
	if r.stdin, err = r.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	stdout, err := r.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := r.cmd.Start(); err != nil {
		return nil, err
	}
	serving := make(chan struct{})
	note("%s starts", name)
	go func() {
		defer close(r.done)
		r.read(stdout, serving)
		note("%s %s", name, r.how)
	}()

	select {
	case <-serving:
		note("%s answers", name)
		if r.container != "" {
			t.Logf("%s answers at %s, container %s", name, r.address, r.container)
		} else {
			t.Logf("%s answers at %s, process %d", name, r.address, r.cmd.Process.Pid)
		}
		return r.Replica, nil
	case <-r.done:
		return nil, fmt.Errorf("%s %s while it started: %s\n%s", name, r.how, r.stderr.String(), r.tail())
	case <-time.After(startLimit):
		r.end()
		return nil, fmt.Errorf("%s did not start within %s:\n%s", name, startLimit, r.tail())
	}
}

// read collects the log until the process exits, and then removes its container.
// It closes serving when the replica answers requests.
func (r *process) read(stdout io.Reader, serving chan struct{}) {
	lines := bufio.NewReader(stdout)
	for {
		line, err := lines.ReadString('\n')
		if line = strings.TrimSuffix(line, "\n"); line != "" {
			_, _ = r.lines.Write([]byte(line))
			var fields struct{ Msg, Address, Control string }
			if serving != nil && json.Unmarshal([]byte(line), &fields) == nil && fields.Msg == logServing {
				r.address, r.public, r.control = fields.Address, reroute{fields.Address}, reroute{fields.Control}
				close(serving)
				serving = nil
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
	if full, err := docker("inspect", "--format", "{{.State.OOMKilled}}", r.container); err == nil && full == "true" {
		r.how += fmt.Sprintf(", because it used more memory than its limit of %d MiB", r.memory)
	} else if r.byLab.Load() && r.cmd.ProcessState.ExitCode() == killedCode {
		r.how = "was killed by the lab"
	}
	_, _ = docker("rm", "--force", r.container) // Ryuk removes it otherwise
}

// ended is the replica's exited.
func (r *process) ended() string {
	select {
	case <-r.done:
		return r.how
	default:
		return ""
	}
}

// terminate is the replica's stop. It returns an error when the replica had to
// be killed, exited with a failure, or wrote to standard error, where a panic
// and a report of the race detector go.
func (r *process) terminate() error {
	_ = r.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-r.done:
	case <-time.After(stopLimit + 5*time.Second):
		r.end()
		return fmt.Errorf("%s did not stop within %s", r.name, stopLimit)
	}
	_ = r.stdin.Close()
	if r.cmd.ProcessState.ExitCode() != 0 || r.stderr.Len() > 0 {
		return fmt.Errorf("%s %s, and wrote:\n%s", r.name, r.how, r.stderr.String())
	}
	return nil
}

// end is the replica's kill.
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

// send sends a request to one of the replica's two listeners. A replica that has
// ended refuses it at once. Without that, a request to the address of a container
// that is gone waits until it times out.
func (r *Replica) send(to http.RoundTripper, req *http.Request) (*http.Response, error) {
	if to == nil {
		return nil, errors.New("lab: the replica does not run")
	}
	if how := r.exited(); how != "" {
		return nil, fmt.Errorf("lab: %s %s", r.name, how)
	}
	return to.RoundTrip(req)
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
	res, err := r.send(r.control, req)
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
