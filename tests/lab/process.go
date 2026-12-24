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
	"syscall"
	"testing"
	"time"
)

// startLimit is how long a replica may take to answer requests.
const startLimit = 60 * time.Second

// Replica is one running copy of Behemoth. startReplica runs it in a process of
// its own, and startInside in the test's process.
type Replica struct {
	name    string
	public  http.RoundTripper // leads to Behemoth's routes, or is nil when nothing runs
	control http.RoundTripper // leads to the operations without a route
	lines   *logLines

	// stop asks the replica to stop, and waits for it. It returns an error
	// when the replica did not stop as it should.
	stop func() error
	// kill ends the replica without asking it. It does nothing after stop.
	kill func()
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

// process is a replica in a process of its own: the test binary, which runs
// runReplica.
type process struct {
	*Replica
	cmd    *exec.Cmd
	stdin  io.Closer
	done   chan struct{} // closed once the process has exited and its output is read
	stderr bytes.Buffer  // read it after done
}

// startReplica starts a replica in a process of its own, and returns once it
// answers requests.
func startReplica(t testing.TB, name string, cfg systemConfig) (*Replica, error) {
	t.Helper()
	config, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	r := &process{Replica: &Replica{name: name, lines: &logLines{}}, done: make(chan struct{})}
	r.stop, r.kill = r.terminate, r.end
	r.cmd = exec.Command(os.Args[0])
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
	go r.read(stdout, serving)

	select {
	case <-serving:
		t.Logf("%s answers, process %d", name, r.cmd.Process.Pid)
		return r.Replica, nil
	case <-r.done:
		return nil, fmt.Errorf("%s stopped while it started: %s\n%s", name, r.stderr.String(), r.tail())
	case <-time.After(startLimit):
		r.end()
		return nil, fmt.Errorf("%s did not start within %s:\n%s", name, startLimit, r.tail())
	}
}

// read collects the log until the process exits. It closes serving when the
// replica answers requests.
func (r *process) read(stdout io.Reader, serving chan struct{}) {
	defer close(r.done)
	lines := bufio.NewReader(stdout)
	for {
		line, err := lines.ReadString('\n')
		if line = strings.TrimSuffix(line, "\n"); line != "" {
			_, _ = r.lines.Write([]byte(line))
			var fields struct{ Msg, Address, Control string }
			if serving != nil && json.Unmarshal([]byte(line), &fields) == nil && fields.Msg == logServing {
				r.public, r.control = reroute{fields.Address}, reroute{fields.Control}
				close(serving)
				serving = nil
			}
		}
		if err != nil {
			break
		}
	}
	_ = r.cmd.Wait() // after the last read, as package exec asks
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
	if code := r.cmd.ProcessState.ExitCode(); code != 0 || r.stderr.Len() > 0 {
		return fmt.Errorf("%s exited with code %d and wrote:\n%s", r.name, code, r.stderr.String())
	}
	return nil
}

// end is the replica's kill.
func (r *process) end() {
	_ = r.cmd.Process.Kill()
	<-r.done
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
	res, err := r.control.RoundTrip(req)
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
