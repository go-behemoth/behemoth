package redis

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// These are contract tests of go-redis. They check the behavior of the client
// that this package relies on, and each names the code that relies on it. They
// call the library directly, so a failure after an update shows what the
// library does differently. When one fails, read the named code before you
// change the test.
//
// The server is a fake one, since the subject is the client. tests/storage
// checks the scripts and the expiries on a real Redis.

// recorded is the commands a fake server got, without those that a client
// sends to set up a connection.
type recorded struct {
	mu       sync.Mutex
	commands [][]string
}

func (r *recorded) add(words []string) (n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, words)
	return len(r.commands)
}

// all returns the commands in order.
func (r *recorded) all() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.commands)
}

// newClient returns a client of a fake server that answers with reply, and
// the commands the server gets. reply gets a command's words and its number,
// from 1. The server speaks RESP3 when resp3 is true, and RESP2 otherwise.
func newClient(t *testing.T, resp3 bool, reply func(words []string, n int) (answer string, keep bool)) (*redis.Client, *recorded) {
	t.Helper()
	got := &recorded{}
	addr, _ := fakeServer(t, func(words []string) (string, bool) {
		switch strings.ToUpper(words[0]) {
		case "HELLO":
			if resp3 {
				return "%1\r\n$5\r\nproto\r\n:3\r\n", true
			}
			return "-ERR unknown command\r\n", true
		case "CLIENT":
			return "+OK\r\n", true
		}
		return reply(words, got.add(words))
	})
	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = client.Close() })
	return client, got
}

// handleRedisError compares an error with redis.Nil by ==, so a wrapped one
// would turn every key that isn't there into a database error.
func TestLibraryReturnsNilUnwrapped(t *testing.T) {
	for name, server := range map[string]struct {
		resp3 bool
		null  string
	}{
		"RESP2": {false, "$-1\r\n"},
		"RESP3": {true, "_\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newClient(t, server.resp3, func([]string, int) (string, bool) { return server.null, true })
			if _, err := client.Get(t.Context(), "key").Result(); err != redis.Nil {
				t.Errorf("Get of a key that isn't there returned %#v, want redis.Nil itself", err)
			}
		})
	}
}

// GetVersioned reads a field that is there as a string, and one that isn't as
// nil, without an error.
func TestLibraryReadsAMissingFieldAsNil(t *testing.T) {
	for name, server := range map[string]struct {
		resp3 bool
		null  string
	}{
		"RESP2": {false, "$-1\r\n"},
		"RESP3": {true, "_\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newClient(t, server.resp3, func([]string, int) (string, bool) {
				return "*2\r\n$1\r\n7\r\n" + server.null, true
			})
			fields, err := client.HMGet(t.Context(), "key", "version", "value").Result()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fields, []any{"7", nil}) {
				t.Errorf("HMGet = %#v, want the string 7 and nil", fields)
			}
		})
	}
}

// Increment and SetIfNewer run their scripts with Script.Run. It names the
// script by its hash, and sends the script itself to a server that doesn't
// know it, such as one that has restarted.
func TestLibrarySendsAScriptTheServerDoesNotKnow(t *testing.T) {
	const source = "return {1, 2}"
	client, got := newClient(t, false, func(words []string, _ int) (string, bool) {
		if strings.EqualFold(words[0], "EVALSHA") {
			return "-NOSCRIPT No matching script. Please use EVAL.\r\n", true
		}
		return "*2\r\n:1\r\n:2\r\n", true
	})
	values, err := redis.NewScript(source).Run(t.Context(), client, []string{"key"}, "argument").Int64Slice()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(values, []int64{1, 2}) {
		t.Errorf("the script returned %v, want the server's 1 and 2", values)
	}
	commands := got.all()
	if len(commands) != 2 || !strings.EqualFold(commands[0][0], "EVALSHA") {
		t.Fatalf("the client sent %q, want the hash and then the script", commands)
	}
	if want := []string{"eval", source, "1", "key", "argument"}; !slices.Equal(commands[1], want) {
		t.Errorf("the client sent %q after the hash, want %q", commands[1], want)
	}
}

// The client sends a command again when the connection ends before the reply,
// up to three times unless the options say otherwise. Increment relies on it:
// a dropped connection doesn't fail the count, which would refuse the request
// under core.FailClosed. The cost is that an attempt which the server counted
// before the connection ended counts again.
func TestLibraryRepeatsACommandWithoutAReply(t *testing.T) {
	const ok = "+OK\r\n"
	t.Run("one lost reply", func(t *testing.T) {
		client, got := newClient(t, false, func(_ []string, n int) (string, bool) {
			if n == 1 {
				return "", false
			}
			return ok, true
		})
		if err := client.EvalSha(t.Context(), "hash", nil).Err(); err != nil {
			t.Errorf("the command failed: %v", err)
		}
		if n := len(got.all()); n != 2 {
			t.Errorf("the client sent the command %d times, want 2", n)
		}
	})
	t.Run("every reply lost", func(t *testing.T) {
		client, got := newClient(t, false, func([]string, int) (string, bool) { return "", false })
		if err := client.EvalSha(t.Context(), "hash", nil).Err(); err == nil {
			t.Error("the command succeeded without a reply")
		}
		if n := len(got.all()); n != 4 {
			t.Errorf("the client sent the command %d times, want 4", n)
		}
	})
	t.Run("a context that has ended", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		client, got := newClient(t, false, func([]string, int) (string, bool) {
			cancel()
			return "", false
		})
		if err := client.EvalSha(ctx, "hash", nil).Err(); err == nil {
			t.Error("the command succeeded without a reply")
		}
		if n := len(got.all()); n != 1 {
			t.Errorf("the client sent the command %d times, want 1", n)
		}
	})
}

// Set passes a lifetime in whole seconds. behemoth.KeyValueStorage says that a
// key with a negative lifetime stays, and the adapter keeps one with a
// lifetime of 0 too.
func TestLibrarySetsTheExpiry(t *testing.T) {
	for name, c := range map[string]struct {
		lifetime time.Duration
		want     []string
	}{
		"a minute":   {time.Minute, []string{"key", "value", "ex", "60"}},
		"none":       {0, []string{"key", "value"}},
		"a negative": {-time.Second, []string{"key", "value"}},
	} {
		t.Run(name, func(t *testing.T) {
			client, got := newClient(t, false, func([]string, int) (string, bool) { return "+OK\r\n", true })
			if err := client.Set(t.Context(), "key", "value", c.lifetime).Err(); err != nil {
				t.Fatal(err)
			}
			if words := got.all()[0][1:]; !slices.Equal(words, c.want) {
				t.Errorf("SET has the arguments %q, want %q", words, c.want)
			}
		})
	}
}

// parseURL replaces the text of a *url.Error, which can quote a piece of the
// password. It passes on the text of any other error, so no other error may
// quote one.
func TestLibraryErrorsOfAURL(t *testing.T) {
	const password = "hunter2"
	for name, c := range map[string]struct {
		url      string
		urlError bool
	}{
		"a bad escape in the password": {"redis://:%zz" + password + "@cache", true},
		"a space in the password":      {"redis://: " + password + "@cache", true},
		"a port that isn't a number":   {"redis://:" + password + "@cache:port", true},
		"another scheme":               {"http://:" + password + "@cache", false},
		"a database that isn't one":    {"redis://:" + password + "@cache/main", false},
		"too long a path":              {"redis://:" + password + "@cache/0/1", false},
		"an unknown option":            {"redis://:" + password + "@cache?pool=5", false},
		"an option of another type":    {"redis://:" + password + "@cache?pool_size=many", false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := redis.ParseURL(c.url)
			if err == nil {
				t.Fatal("ParseURL accepted the URL")
			}
			if urlErr := (*url.Error)(nil); errors.As(err, &urlErr) != c.urlError {
				t.Errorf("ParseURL returned a %T, want a *url.Error: %t", err, c.urlError)
			}
			if !c.urlError && strings.Contains(err.Error(), password) {
				t.Errorf("the error quotes the password: %v", err)
			}
		})
	}
}
