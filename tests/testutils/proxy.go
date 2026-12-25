package testutils

import (
	"net"
	"sync"
	"testing"
	"time"
)

// Proxy is a TCP proxy in front of a server, such as a database. On request, it
// makes the server look slow, frozen, or unreachable to its clients. Its address
// stays the same through every fault, so that they can reconnect. SQLFaults has
// the faults that a proxy can't cause.
type Proxy struct {
	t       testing.TB
	address string
	target  string

	mu       sync.Mutex
	listener net.Listener // nil while the proxy refuses connections
	conns    map[net.Conn]bool
	delay    time.Duration
	hang     chan struct{} // closed when the traffic goes on, nil when it does not hang
	cut      int           // how many more bytes the server may send before a connection ends, or -1
}

// NewProxy starts a proxy in front of the server at target. The test's end
// stops it.
func NewProxy(t testing.TB, target string) *Proxy {
	t.Helper()
	return NewProxyOn(t, "127.0.0.1", target)
}

// NewProxyOn does what NewProxy does, and listens on host, which is an address
// of this machine. A client in a container can't reach 127.0.0.1.
func NewProxyOn(t testing.TB, host, target string) *Proxy {
	t.Helper()
	p := &Proxy{t: t, address: net.JoinHostPort(host, "0"), target: target, conns: map[net.Conn]bool{}, cut: -1}
	p.Restore()
	t.Cleanup(p.Refuse)
	return p
}

// Address is where the proxy listens.
func (p *Proxy) Address() string { return p.address }

// Restore ends every fault. Traffic that hung goes on.
func (p *Proxy) Restore() {
	p.t.Helper()
	p.set(0, false, -1)
}

// Delay makes each reply of the server wait for d. A long reply can pass in
// several pieces, and each piece waits.
func (p *Proxy) Delay(d time.Duration) {
	p.t.Helper()
	p.set(d, false, -1)
}

// Hang holds everything that the client and the server send. It still accepts
// connections, as a frozen server does.
func (p *Proxy) Hang() {
	p.t.Helper()
	p.set(0, true, -1)
}

// Cut ends one connection in the middle of a reply: the one that carries the
// server's next byte after the first n, counted over all connections.
func (p *Proxy) Cut(n int) {
	p.t.Helper()
	p.set(0, false, n)
}

// Refuse closes every connection, and refuses new ones.
func (p *Proxy) Refuse() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.goOn()
	p.delay, p.cut = 0, -1
	if p.listener != nil {
		_ = p.listener.Close()
		p.listener = nil
	}
	for conn := range p.conns {
		_ = conn.Close()
	}
	clear(p.conns)
}

func (p *Proxy) set(delay time.Duration, hang bool, cut int) {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.goOn()
	p.delay, p.cut = delay, cut
	if hang {
		p.hang = make(chan struct{})
	}
	if p.listener != nil {
		return
	}
	listener, err := net.Listen("tcp", p.address)
	if err != nil {
		p.t.Fatalf("the proxy of %s can't listen: %v", p.target, err)
	}
	p.listener, p.address = listener, listener.Addr().String()
	go p.serve(listener)
}

// goOn releases the traffic that hangs. The caller holds the lock.
func (p *Proxy) goOn() {
	if p.hang != nil {
		close(p.hang)
		p.hang = nil
	}
}

func (p *Proxy) serve(listener net.Listener) {
	for {
		client, err := listener.Accept()
		if err != nil {
			return
		}
		go p.connect(listener, client)
	}
}

// connect copies between client and a new connection to the server. When
// listener, which accepted client, has been closed since, it closes client too.
func (p *Proxy) connect(listener net.Listener, client net.Conn) {
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		_ = client.Close()
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listener != listener {
		_ = client.Close()
		_ = server.Close()
		return
	}
	p.conns[client], p.conns[server] = true, true
	go p.copy(server, client, false)
	go p.copy(client, server, true)
}

func (p *Proxy) copy(to, from net.Conn, replies bool) {
	defer func() {
		_ = to.Close()
		_ = from.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.conns, to)
		delete(p.conns, from)
	}()
	buffer := make([]byte, 64<<10)
	for {
		n, err := from.Read(buffer)
		if n > 0 {
			pass := p.pass(n, replies)
			if _, writeErr := to.Write(buffer[:pass]); writeErr != nil || pass < n {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// pass applies the current fault to n bytes that arrived, and returns how many
// of them may pass. When that is less than n, the connection ends.
func (p *Proxy) pass(n int, replies bool) int {
	p.mu.Lock()
	hang, delay := p.hang, p.delay
	if replies && p.cut >= 0 {
		if n > p.cut {
			n = p.cut
			p.cut = -1
		} else {
			p.cut -= n
		}
	}
	p.mu.Unlock()
	if hang != nil {
		<-hang
	}
	if replies {
		time.Sleep(delay)
	}
	return n
}
