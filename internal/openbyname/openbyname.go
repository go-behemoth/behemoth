// Package openbyname holds the code that storage/database and
// storage/keyvalue share. Each opens a storage that a configuration file
// names, through a list of openers. The package finds the opener in the list,
// reads the connection string from its secret source, and removes that string
// and its password from the opener's error.
package openbyname

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
)

// Find returns the index of the opener named adapter in a list of n openers.
// at returns the name of opener i, and whether it has an Open function. op
// names the caller in the errors.
//
// Find checks the whole list first: an opener without a name or an Open, and
// two openers with one name, are mistakes in the program, whichever adapter
// the file names. It returns a configuration error for them, and for an
// adapter that no opener has, with the names of the openers.
func Find(op, adapter string, n int, at func(i int) (name string, hasOpen bool)) (int, error) {
	found := -1
	names := make([]string, 0, n)
	for i := range n {
		name, hasOpen := at(i)
		if name == "" || !hasOpen {
			return 0, errs.NewConfigurationError(op,
				fmt.Sprintf("opener %d of the list has no Name or no Open", i), nil)
		}
		if slices.Contains(names, name) {
			return 0, errs.NewConfigurationError(op,
				fmt.Sprintf("two openers in the list are named %q", name), nil)
		}
		names = append(names, name)
		if name == adapter {
			found = i
		}
	}
	if found < 0 {
		slices.Sort(names)
		return 0, errs.NewConfigurationError(op,
			fmt.Sprintf("no opener for the adapter %q; the openers are: %s", adapter, strings.Join(names, ", ")), nil)
	}
	return found, nil
}

// Current returns the current secret of source, which is a connection string.
// An empty secret is an error.
func Current(ctx context.Context, source crypto.SecretSource) (string, error) {
	secrets, current, err := source.Load(ctx)
	if err != nil {
		return "", err
	}
	if conn := secrets[current]; conn != "" {
		return conn, nil
	}
	return "", errors.New("the source has no current secret, or an empty one")
}

// redactedText replaces a connection string or a password in the text of an error.
const redactedText = "[redacted]"

// redactedError is an error whose text had a connection string or a password
// in it. It doesn't wrap the original error, whose text still holds them.
type redactedError struct{ text string }

func (e *redactedError) Error() string { return e.text }

// Redact returns err when its text holds neither conn, a connection string,
// nor a password found in conn, so that errors.Is and errors.As still see
// through it. Otherwise it returns a new error, which has each of them
// replaced and doesn't wrap err.
func Redact(err error, conn string) error {
	text := err.Error()
	secrets := append([]string{conn}, passwordsIn(conn)...)
	// The longest first, so that a password inside conn doesn't break up conn
	// before it is replaced whole.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	replaced := text
	for _, s := range secrets {
		if s != "" {
			replaced = strings.ReplaceAll(replaced, s, redactedText)
		}
	}
	if replaced == text {
		return err
	}
	return &redactedError{text: replaced}
}

// passwordsIn returns the password that dsn holds, in each form an error
// might quote it, for the three forms that the SQL drivers and Redis clients take:
//
//   - a URL, such as postgres://user:PASSWORD@host/db or
//     redis://:PASSWORD@host:6379/0: the password as written, and
//     percent-decoded
//   - key-value pairs, such as "host=h password=PASSWORD", SQL Server's
//     "password=PASSWORD;", or a URL's query "?password=PASSWORD": the
//     value of the keys password and pwd, in any letter case, with and
//     without its quotes
//   - MySQL's user:PASSWORD@tcp(host)/db: the text between the first colon
//     and the last @ before the last slash, which is how the MySQL driver
//     reads it
//
// It returns nothing for a DSN that holds no password. It may return text
// that isn't a password, which only means that more of an error is
// replaced.
func passwordsIn(dsn string) []string {
	var found []string
	if scheme := strings.Index(dsn, "://"); scheme >= 0 {
		for _, raw := range urlPasswords(dsn[scheme+3:]) {
			found = append(found, raw)
			if decoded, err := url.PathUnescape(raw); err == nil && decoded != raw {
				found = append(found, decoded)
			}
		}
	} else if slash := strings.LastIndex(dsn, "/"); slash >= 0 {
		head := dsn[:slash]
		if at := strings.LastIndex(head, "@"); at >= 0 {
			if colon := strings.Index(head[:at], ":"); colon >= 0 {
				found = append(found, head[colon+1:at])
			}
		}
	}
	return append(found, keyValuePasswords(dsn)...)
}

// urlPasswords returns the password of a URL as written, from rest, the
// URL after its "://". A password with an unescaped slash or @ makes the
// end of the user information unclear, so it returns the reading of both
// rules that find one: the user information ends at the last @ before the
// first slash, question mark, or hash, or at the last @ of rest.
func urlPasswords(rest string) []string {
	var found []string
	authority := rest
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		authority = rest[:end]
	}
	for _, s := range []string{authority, rest} {
		at := strings.LastIndex(s, "@")
		if at < 0 {
			continue
		}
		if colon := strings.Index(s[:at], ":"); colon >= 0 {
			if p := s[colon+1 : at]; !slices.Contains(found, p) {
				found = append(found, p)
			}
		}
	}
	return found
}

// keyValuePasswords returns the values of the keys password and pwd in
// dsn, in any letter case. A value ends at a space or a semicolon, or, when
// it starts with a quote, at the matching quote. A quoted value is returned
// with and without its quotes.
func keyValuePasswords(dsn string) []string {
	var found []string
	lower := strings.ToLower(dsn)
	for _, key := range []string{"password", "pwd"} {
		for from := 0; ; {
			i := strings.Index(lower[from:], key)
			if i < 0 {
				break
			}
			i += from
			from = i + len(key)
			// The key starts the DSN or follows a separator, so that a key
			// such as "sslpassword" isn't read as "password".
			if i > 0 && !strings.ContainsRune(" \t;?&", rune(dsn[i-1])) {
				continue
			}
			j := from
			for j < len(dsn) && dsn[j] == ' ' {
				j++
			}
			if j >= len(dsn) || dsn[j] != '=' {
				continue
			}
			j++
			for j < len(dsn) && dsn[j] == ' ' {
				j++
			}
			if value := valueAt(dsn, j); value != "" {
				found = append(found, value)
				if quote := dsn[j]; quote == '\'' || quote == '"' {
					found = append(found, value[1:len(value)-1])
				}
			}
		}
	}
	return found
}

// valueAt returns the value that starts at index i of dsn: up to the
// matching quote when it starts with one, quotes included, and up to a
// space, a semicolon, or an ampersand otherwise.
func valueAt(dsn string, i int) string {
	if i >= len(dsn) {
		return ""
	}
	if quote := dsn[i]; quote == '\'' || quote == '"' {
		for j := i + 1; j < len(dsn); j++ {
			if dsn[j] == '\\' {
				j++
				continue
			}
			if dsn[j] == quote {
				return dsn[i : j+1]
			}
		}
		return dsn[i:]
	}
	end := i
	for end < len(dsn) && !strings.ContainsRune(" \t;&", rune(dsn[end])) {
		end++
	}
	return dsn[i:end]
}
