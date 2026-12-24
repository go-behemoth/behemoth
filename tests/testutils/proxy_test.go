package testutils_test

import (
	"bufio"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/tests/testutils"
)

// echo starts a server that sends every line back, and returns its address.
func echo(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().String()
}

func TestProxy(t *testing.T) {
	proxy := testutils.NewProxy(t, echo(t))
	address := proxy.Address()
	dial := func() net.Conn {
		t.Helper()
		conn, err := net.Dial("tcp", address)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	// ask sends a line, and returns what comes back within limit.
	ask := func(conn net.Conn, limit time.Duration) (string, error) {
		_, err := io.WriteString(conn, "hello\n")
		if err != nil {
			return "", err
		}
		_ = conn.SetReadDeadline(time.Now().Add(limit))
		return bufio.NewReader(conn).ReadString('\n')
	}
	works := func(conn net.Conn) {
		t.Helper()
		got, err := ask(conn, 10*time.Second)
		require.NoError(t, err)
		require.Equal(t, "hello\n", got)
	}
	conn := dial()
	works(conn)

	proxy.Delay(50 * time.Millisecond)
	start := time.Now()
	works(conn)
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)

	proxy.Hang()
	late := dial()
	for _, conn := range []net.Conn{conn, late} {
		_, err := ask(conn, 50*time.Millisecond)
		assert.ErrorContains(t, err, "timeout")
	}
	proxy.Restore()
	for _, conn := range []net.Conn{conn, late} { // the line that hung arrives
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		got, err := bufio.NewReader(conn).ReadString('\n')
		require.NoError(t, err)
		assert.Equal(t, "hello\n", got)
	}

	proxy.Cut(9) // a whole line, and half of the next
	works(conn)
	got, err := ask(late, 10*time.Second)
	assert.ErrorIs(t, err, io.EOF)
	assert.Equal(t, "hel", got)
	works(conn) // only the other connection ended

	proxy.Refuse()
	_, err = ask(conn, 10*time.Second)
	assert.Error(t, err)
	_, err = net.Dial("tcp", address)
	assert.ErrorContains(t, err, "refused")
	proxy.Restore()
	works(dial())
}
