package redis

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// OpenerName is the name of the opener that [Opener] returns: the value of
// a configuration file's adapter key that selects Redis.
const OpenerName = "redis"

// Opener returns the opener of Redis storages, named [OpenerName], for
// keyvalue.Open. It takes the URLs that go-redis reads:
//
//	redis://user:PASSWORD@host:6379/0    a connection without TLS
//	rediss://user:PASSWORD@host:6379/0   a connection over TLS
//
// The number at the end is the database number, 0 when it is left out. The
// query sets the client's options under their go-redis names, such as
// ?pool_size=20. Percent-encode the special characters of a password, such
// as %2F for a slash. Over TLS, the client checks the server's certificate
// against the system's certificate authorities.
//
// The opener pings Redis once, within the context keyvalue.Open gets, and
// closes the client when the ping fails. It always turns on the client's
// ContextTimeoutEnabled, whatever the query says, so a call stops waiting for
// Redis when its context ends. go-redis has it off by default.
//
// It connects to one server. Redis Cluster and Sentinel are not supported.
//
// It returns a configuration error, before it connects, for a URL it can't
// read.
func Opener() keyvalue.Opener {
	return keyvalue.Opener{Name: OpenerName, Open: open}
}

// open connects to the Redis that in.URL names, for the opener of [Opener].
func open(ctx context.Context, in keyvalue.OpenInput) (*keyvalue.Opened, error) {
	opts, err := parseURL(in.URL)
	if err != nil {
		return nil, err
	}
	opts.ContextTimeoutEnabled = true

	client := redis.NewClient(opts)
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping Redis: %w", err)
	}
	return &keyvalue.Opened{Storage: NewRedisAdapter(client), Close: client.Close}, nil
}

// parseURL reads raw with redis.ParseURL. It refuses two kinds of URL that
// ParseURL misreads:
//
//   - One without "://". ParseURL reads redis::PASSWORD@host as the server
//     on localhost, with no password.
//   - One whose password has an unescaped slash, question mark, or hash,
//     which ends the host's part of a URL. ParseURL reads
//     redis://:12#34@host as port 12 of localhost, with no password.
//
// No error quotes a piece of the password: keyvalue.Open removes a whole
// password from an error, and can't recognize a piece of one.
func parseURL(raw string) (*redis.Options, error) {
	const op = "redis.Opener"
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return nil, errs.NewConfigurationError(op, "the URL has no scheme: write it as redis://host:6379/0, or rediss:// for TLS", nil)
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 && strings.Contains(rest[end:], "@") {
		return nil, errs.NewConfigurationError(op,
			"the URL has an @ after a /, ?, or #: percent-encode these characters in the password, as %40, %2F, %3F, and %23", nil)
	}
	opts, err := redis.ParseURL(raw)
	if urlErr := (*url.Error)(nil); errors.As(err, &urlErr) {
		// The parser's text can quote a piece of the password, such as an
		// escape it can't read.
		return nil, errs.NewConfigurationError(op,
			"the URL can't be parsed: the port must be a number, and special characters in the password must be percent-encoded, such as %25 for %", nil)
	}
	if err != nil {
		return nil, errs.NewConfigurationError(op, "the URL: "+err.Error(), err)
	}
	return opts, nil
}
