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

// Replica is one running copy of Behemoth: the test binary in a process of its
// own, which runs runReplica.
type Replica struct {
	name    string
	address string // where Behemoth's routes are
	control string // where the operations without a route are

	cmd    *exec.Cmd
	stdin  io.Closer
	done   chan struct{} // closed once the process has exited and its output is read
	stderr bytes.Buffer  // read it after done

	mu    sync.Mutex
	lines []string // the log
}

// startReplica starts a replica, and returns once it answers requests.
func startReplica(t testing.TB, name string, cfg systemConfig) (*Replica, error) {
	t.Helper()
	config, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	r := &Replica{name: name, done: make(chan struct{})}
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
		t.Logf("%s answers at %s, process %d", name, r.address, r.cmd.Process.Pid)
		return r, nil
	case <-r.done:
		return nil, fmt.Errorf("%s stopped while it started: %s\n%s", name, r.stderr.String(), r.tail())
	case <-time.After(startLimit):
		r.kill()
		return nil, fmt.Errorf("%s did not start within %s:\n%s", name, startLimit, r.tail())
	}
}

// read collects the log until the process exits. It closes serving when the
// replica answers requests.
func (r *Replica) read(stdout io.Reader, serving chan struct{}) {
	defer close(r.done)
	lines := bufio.NewReader(stdout)
	for {
		line, err := lines.ReadString('\n')
		if line = strings.TrimSuffix(line, "\n"); line != "" {
			r.mu.Lock()
			r.lines = append(r.lines, line)
			r.mu.Unlock()
			var fields struct{ Msg, Address, Control string }
			if serving != nil && json.Unmarshal([]byte(line), &fields) == nil && fields.Msg == logServing {
				r.address, r.control = fields.Address, fields.Control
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

// log returns the lines that the replica has logged.
func (r *Replica) log() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

// tail returns the last lines of the log, for the message of a failure.
func (r *Replica) tail() string {
	lines := r.log()
	return strings.Join(lines[max(0, len(lines)-40):], "\n")
}

// stop asks the replica to stop, and waits for it. It returns an error when the
// replica had to be killed, exited with a failure, or wrote to standard error,
// where a panic and a report of the race detector go.
func (r *Replica) stop() error {
	_ = r.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-r.done:
	case <-time.After(stopLimit + 5*time.Second):
		r.kill()
		return fmt.Errorf("%s did not stop within %s", r.name, stopLimit)
	}
	_ = r.stdin.Close()
	if code := r.cmd.ProcessState.ExitCode(); code != 0 || r.stderr.Len() > 0 {
		return fmt.Errorf("%s exited with code %d and wrote:\n%s", r.name, code, r.stderr.String())
	}
	return nil
}

// kill ends the process without asking it. It does nothing after stop.
func (r *Replica) kill() {
	_ = r.cmd.Process.Kill()
	<-r.done
}

// call runs an operation of the replica's control listener.
func (r *Replica) call(ctx context.Context, path string, in controlRequest) (controlAnswer, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return controlAnswer{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+r.control+path, bytes.NewReader(body))
	if err != nil {
		return controlAnswer{}, err
	}
	res, err := http.DefaultClient.Do(req)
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
