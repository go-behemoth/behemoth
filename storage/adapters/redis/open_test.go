package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// fakeRedis listens on a local port and answers each command with reply,
// which gets the command's name in upper case. An empty reply leaves the
// client waiting. closed gets a value for each connection the client closed.
func fakeRedis(t *testing.T, reply func(command string) string) (addr string, closed <-chan struct{}) {
	t.Helper()
	return fakeServer(t, func(words []string) (string, bool) { return reply(strings.ToUpper(words[0])), true })
}

// fakeServer is fakeRedis with a reply that gets all of a command's words,
// and that drops the connection after its answer when keep is false.
func fakeServer(t *testing.T, reply func(words []string) (answer string, keep bool)) (addr string, closed <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ended := make(chan struct{}, 100)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close(); ended <- struct{}{} }()
				r := bufio.NewReader(conn)
				for {
					words, err := readCommand(r)
					if err != nil {
						return
					}
					answer, keep := reply(words)
					if _, err := io.WriteString(conn, answer); err != nil || !keep {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), ended
}

// readCommand reads one command, an array of bulk strings, and returns its
// words.
func readCommand(r *bufio.Reader) ([]string, error) {
	n, err := readLength(r, "*")
	if err != nil {
		return nil, err
	}
	words := make([]string, n)
	for i := range words {
		size, err := readLength(r, "$")
		if err != nil {
			return nil, err
		}
		word := make([]byte, size+len("\r\n"))
		if _, err := io.ReadFull(r, word); err != nil {
			return nil, err
		}
		words[i] = string(word[:size])
	}
	return words, nil
}

// readLength reads a line that holds prefix and a number, such as "*3".
func readLength(r *bufio.Reader, prefix string) (int, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, prefix)))
}

// answer replies as a server that knows PING and no HELLO.
func answer(command string) string {
	switch command {
	case "PING":
		return "+PONG\r\n"
	case "HELLO":
		return "-ERR unknown command\r\n"
	}
	return "+OK\r\n"
}

func waitClosed(t *testing.T, closed <-chan struct{}) {
	t.Helper()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the client left its connection open")
	}
}

func TestOpenerIsNamedRedis(t *testing.T) {
	if got := Opener().Name; got != "redis" {
		t.Fatalf("Name = %q, want redis", got)
	}
}

func TestOpenerReturnsTheAdapterAndClosesItsClient(t *testing.T) {
	addr, closed := fakeRedis(t, answer)
	// The query's context_timeout_enabled is ignored, and its other options
	// reach the client.
	opened, err := Opener().Open(t.Context(), keyvalue.OpenInput{
		URL: "redis://" + addr + "/3?pool_size=7&context_timeout_enabled=false",
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	adapter, ok := opened.Storage.(*RedisAdapter)
	if !ok {
		t.Fatalf("Storage is a %T, want *RedisAdapter", opened.Storage)
	}
	opts := adapter.redisClient.Options()
	if opts.Addr != addr || opts.DB != 3 || opts.PoolSize != 7 {
		t.Errorf("the client has address %s, database %d and pool size %d, want the URL's", opts.Addr, opts.DB, opts.PoolSize)
	}
	if !opts.ContextTimeoutEnabled {
		t.Error("the client ignores the deadline of a call's context")
	}

	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, closed)
	if err := adapter.redisClient.Ping(t.Context()).Err(); !errors.Is(err, redis.ErrClosed) {
		t.Errorf("a ping after Close returned %v, want %v", err, redis.ErrClosed)
	}
}

func TestOpenerClosesTheClientWhenThePingFails(t *testing.T) {
	addr, closed := fakeRedis(t, func(command string) string {
		if command == "PING" {
			return "-NOPERM this user has no permissions to run the 'ping' command\r\n"
		}
		return answer(command)
	})
	opened, err := Opener().Open(t.Context(), keyvalue.OpenInput{URL: "redis://" + addr})
	if err == nil {
		t.Fatal("Open succeeded on a server that refuses the ping")
	}
	if opened != nil {
		t.Errorf("Open returned %v with its error", opened)
	}
	if !strings.HasPrefix(err.Error(), "ping Redis: NOPERM") {
		t.Errorf("err = %v, want the ping's error", err)
	}
	waitClosed(t, closed)
}

// A server that accepts connections and never answers holds a caller for no
// longer than its context, at the start and in a later call. go-redis waits
// for its read timeout, 5 seconds, unless ContextTimeoutEnabled is set.
func TestOpenerBoundsAServerThatHangsByTheContext(t *testing.T) {
	const bound = 300 * time.Millisecond
	within := func(t *testing.T, call func(ctx context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), bound)
		defer cancel()
		start := time.Now()
		if err := call(ctx); err == nil {
			t.Error("the call succeeded on a server that never answers")
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("the call took %s with a context of %s", took, bound)
		}
	}

	t.Run("at the start", func(t *testing.T) {
		addr, closed := fakeRedis(t, func(string) string { return "" })
		within(t, func(ctx context.Context) error {
			_, err := Opener().Open(ctx, keyvalue.OpenInput{URL: "redis://" + addr})
			return err
		})
		waitClosed(t, closed)
	})

	t.Run("in a later call", func(t *testing.T) {
		addr, _ := fakeRedis(t, func(command string) string {
			if command == "GET" {
				return ""
			}
			return answer(command)
		})
		opened, err := Opener().Open(t.Context(), keyvalue.OpenInput{URL: "redis://" + addr})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = opened.Close() }()
		within(t, func(ctx context.Context) error {
			_, err := opened.Storage.Get(ctx, "key")
			return err
		})
	})
}

func TestParseURLUsesTLSForRediss(t *testing.T) {
	opts, err := parseURL("rediss://app:hun%2Fter2@cache.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if opts.TLSConfig == nil || opts.TLSConfig.ServerName != "cache.example.com" || opts.TLSConfig.InsecureSkipVerify {
		t.Errorf("TLSConfig = %+v, want one that checks the certificate of cache.example.com", opts.TLSConfig)
	}
	if opts.Addr != "cache.example.com:6379" || opts.Username != "app" || opts.Password != "hun/ter2" {
		t.Errorf("address %s, user %s, password %s", opts.Addr, opts.Username, opts.Password)
	}

	if opts, err = parseURL("redis://cache.example.com"); err != nil || opts.TLSConfig != nil {
		t.Errorf("redis:// has TLSConfig %v and error %v, want neither", opts.TLSConfig, err)
	}
}

// Every refused URL gives a configuration error before anything connects,
// and none quotes a piece of the password, which is "12", "pw", or both.
func TestOpenerRefusesAURLItCannotRead(t *testing.T) {
	const (
		noScheme = "the URL has no scheme"
		unescape = "the URL has an @ after a /, ?, or #"
		unparsed = "the URL can't be parsed"
	)
	cases := map[string]struct{ url, want string }{
		"empty":                        {"", noScheme},
		"an address":                   {"cache:6379", noScheme},
		"no slashes":                   {"redis::pw@cache", noScheme},
		"one slash":                    {"redis:/:pw@cache", noScheme},
		"a slash in the password":      {"redis://:pw/12@cache:6379/0", unescape},
		"a slash after digits":         {"redis://:12/pw@cache:6379", unescape},
		"a question mark":              {"redis://:12?pw@cache", unescape},
		"a hash":                       {"redis://:12#pw@cache", unescape},
		"a percent sign":               {"redis://:%pw12@cache", unparsed},
		"a space":                      {"redis://:pw 12@cache", unparsed},
		"a password and no host":       {"redis://:pw", unparsed},
		"a port that isn't a number":   {"redis://:pw@cache:port", unparsed},
		"another scheme":               {"http://cache", "the URL: redis: invalid URL scheme: http"},
		"a database that isn't number": {"redis://cache/main", `the URL: redis: invalid database number: "main"`},
		"an option it doesn't know":    {"redis://cache?pool=5", "the URL: redis: unexpected option: pool"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			opened, err := Opener().Open(t.Context(), keyvalue.OpenInput{URL: tc.url})
			if err == nil {
				_ = opened.Close()
				t.Fatal("Open accepted the URL")
			}
			if !errs.IsCategory(err, errs.CategoryConfiguration) {
				t.Errorf("err = %v, want a configuration error", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q in it", err, tc.want)
			}
			for _, piece := range []string{"pw", "12"} {
				if strings.Contains(tc.url, piece) && strings.Contains(fmt.Sprintf("%v %+v", err, err), piece) {
					t.Errorf("err = %v, which has %q, a piece of the password", err, piece)
				}
			}
		})
	}
}
