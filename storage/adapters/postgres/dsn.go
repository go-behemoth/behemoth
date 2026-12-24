package postgres

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// malformedDSN is the text of the opener's error for a DSN that isn't well
// formed, in place of the driver's.
const malformedDSN = "the connection failed, and the driver's error is left out, since it can quote a piece of the password: " +
	"the DSN isn't well formed. Write it as postgres://user:password@host:5432/name, with the special characters of the password percent-encoded, " +
	"such as %40 for @, %2F for /, %3F for ?, %23 for #, and %25 for %. " +
	"Or write it as host=... user=... password='...' dbname=..., with \\' for a quote in the password and \\\\ for a backslash"

var (
	// userInfoPattern matches the characters RFC 3986 allows in the user
	// information of a URL, which holds no @.
	userInfoPattern = regexp.MustCompile(`^[A-Za-z0-9\-._~!$&'()*+,;=:%]*$`)
	// hostPattern matches a host's name or address, or the folder of a Unix
	// socket, whose slashes are percent-encoded.
	hostPattern = regexp.MustCompile(`^[A-Za-z0-9._%-]*$`)
	// bracketedPattern matches an IPv6 address in a URL, with or without a
	// zone.
	bracketedPattern = regexp.MustCompile(`^\[[A-Za-z0-9:._%-]*\]$`)
	// settingPattern matches the name of a connection setting or of a
	// PostgreSQL parameter.
	settingPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)
)

// wellFormed reports whether dsn is written the way PostgreSQL documents
// its connection strings, in either form: a URL, or key=value pairs.
//
// For any other DSN, a driver's error can quote a piece of the password.
// An unescaped / ends the host's part of a URL, so in
// postgres://app:PIECE/REST@db/name the driver looks for a port PIECE. An
// unescaped @ can turn a piece into the name of the host. A space ends an
// unquoted value, and what follows it is read as a key. database.Open
// removes a whole password from an error, and can't recognize a piece of
// one.
//
// A driver may accept a DSN that isn't well formed: pgx reads a # in the
// password of a URL. The opener therefore calls wellFormed only after the
// connection has failed.
func wellFormed(dsn string) bool {
	for _, scheme := range []string{"postgres://", "postgresql://"} {
		if rest, ok := strings.CutPrefix(dsn, scheme); ok {
			return wellFormedURL(rest)
		}
	}
	return wellFormedPairs(dsn)
}

// wellFormedURL is wellFormed for a URL, from the text after its scheme.
func wellFormedURL(rest string) bool {
	if _, err := url.PathUnescape(rest); err != nil {
		return false
	}
	if strings.Contains(rest, "#") {
		return false
	}
	rest, query, _ := strings.Cut(rest, "?")
	authority, name, _ := strings.Cut(rest, "/")
	if strings.ContainsAny(name, "/@") {
		return false
	}
	hosts := authority
	if user, after, ok := strings.Cut(authority, "@"); ok {
		if !userInfoPattern.MatchString(user) {
			return false
		}
		hosts = after
	}
	for host := range strings.SplitSeq(hosts, ",") {
		if !wellFormedHost(host) {
			return false
		}
	}
	if query == "" {
		return true
	}
	for pair := range strings.SplitSeq(query, "&") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || !settingPattern.MatchString(key) || strings.ContainsAny(value, "@=") {
			return false
		}
	}
	return true
}

// wellFormedHost reports whether host is one host of a URL, with or without
// a port. It refuses a second @, and any other character that a host's name
// or address doesn't have.
func wellFormedHost(host string) bool {
	name := host
	if i := strings.LastIndex(host, ":"); i >= 0 && !strings.HasSuffix(host, "]") {
		if _, err := strconv.ParseUint(host[i+1:], 10, 16); err != nil {
			return false
		}
		name = host[:i]
	}
	return hostPattern.MatchString(name) || bracketedPattern.MatchString(name)
}

// spaces are the characters that end an unquoted value.
const spaces = " \t\n\r\v\f"

// wellFormedPairs is wellFormed for key=value pairs. As in libpq, spaces may
// surround the =, single quotes surround a value with a space, and a
// backslash escapes the character after it.
func wellFormedPairs(dsn string) bool {
	rest := strings.TrimLeft(dsn, spaces)
	for rest != "" {
		key, after, ok := strings.Cut(rest, "=")
		if !ok || !settingPattern.MatchString(strings.TrimRight(key, spaces)) {
			return false
		}
		rest = strings.TrimLeft(after, spaces)

		ends := spaces
		if strings.HasPrefix(rest, "'") {
			ends = "'"
			rest = rest[1:]
		}
		end := 0
		for end < len(rest) && !strings.ContainsRune(ends, rune(rest[end])) {
			if rest[end] == '\\' {
				end++
			}
			end++
		}
		switch {
		case end < len(rest) && ends == "'":
			end++ // the closing quote
		case end > len(rest), ends == "'":
			return false // nothing after a backslash, or no closing quote
		case strings.ContainsFunc(rest[:end], isWideSpace):
			return false
		}
		rest = strings.TrimLeft(rest[end:], spaces)
	}
	return true
}

// isWideSpace reports whether r is a space outside ASCII, such as a no-break
// space. lib/pq ends an unquoted value at one, and libpq and pgx don't.
func isWideSpace(r rune) bool { return r > unicode.MaxASCII && unicode.IsSpace(r) }
