package lab

import (
	"bytes"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Failover returns the lab with replica 1 ahead of the others. It takes every
// request of a new client while it runs, and another replica takes them after its
// end.
//
// When replica 1 dies before it answers a request, nginx and HAProxy send the
// request to another replica, and Traefik answers 502. Without a gateway, the lab
// does as the first two.
func (l *Lab) Failover() *Lab {
	l.Helper()
	l.replica(2) // there has to be one
	first := *l
	first.only, first.failover = nil, true
	return &first
}

// KillUnanswered runs the functions at the same time, and each one sends a request
// with a client of Failover. Replica 1 handles all of these requests, and is
// killed before it answers any of them. KillUnanswered returns once every function
// has. The replica stays away for the rest of the run.
func (l *Lab) KillUnanswered(requests ...func()) {
	l.Helper()
	first := l.replica(1)
	l.breaks(first.name + " keeps its answers")
	if _, err := first.call(l.Context(), controlWithhold, controlRequest{}); err != nil {
		l.Fatal(err)
	}
	var all sync.WaitGroup
	for _, request := range requests {
		all.Go(request)
	}
	err := succeeds(time.Now(), answerLimit/2, func() error {
		out, err := first.call(l.Context(), controlWithhold, controlRequest{})
		if err == nil && out.Withheld < len(requests) {
			err = fmt.Errorf("%s handled %d of %d requests", first.name, out.Withheld, len(requests))
		}
		return err
	})
	if err == nil {
		// The replica may still be sending the events of these requests. When it
		// dies with a claim on one, the others leave that event alone for a minute.
		time.Sleep(200 * time.Millisecond)
	}
	l.kill(first)
	all.Wait()
	if err != nil {
		l.Fatal(err)
	}
}

// kill ends a replica without asking it, for the rest of the run.
func (l *Lab) kill(replica *Replica) {
	replica.killed.Store(true)
	l.faultMu.Lock()
	l.kills = append(l.kills, time.Now())
	l.faultMu.Unlock()
	replica.kill()
}

// killedDuring reports whether the lab killed a replica between from and to.
func (l *Lab) killedDuring(from, to time.Time) bool {
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	for _, at := range l.kills {
		if !at.Before(from) && !at.After(to) {
			return true
		}
	}
	return false
}

// living returns the replicas that the lab has not killed.
func (r *running) living() []*Replica {
	var found []*Replica
	for _, replica := range r.replicas {
		if !replica.killed.Load() {
			found = append(found, replica)
		}
	}
	return found
}

// withholding is the listener of Behemoth's routes in a replica. It works on the
// bytes of a connection, and so in the same way under every router.
type withholding struct {
	net.Listener
	on       atomic.Bool
	withheld atomic.Int64
}

// Accept returns the next connection. Once on is set, it keeps the answers to
// clients.
func (l *withholding) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &withheldConn{Conn: conn, listener: l}, nil
}

type withheldConn struct {
	net.Conn
	listener *withholding

	mu      sync.Mutex // a server also reads while it handles a request
	request []byte     // what has arrived since the last answer
}

func (c *withheldConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.request = append(c.request, p[:n]...)
	return n, err
}

// Write sends an answer, once the server has handled the request. While answers
// are withheld, one to a client waits here until the replica's end. The health
// check of a gateway names no client, and gets its answer.
func (c *withheldConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	fromClient := bytes.Contains(bytes.ToLower(c.request), []byte("\r\nx-forwarded-for:"))
	c.request = nil
	c.mu.Unlock()
	if fromClient && c.listener.on.Load() {
		c.listener.withheld.Add(1)
		select {}
	}
	return c.Conn.Write(p)
}
