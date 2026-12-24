package mysql

import (
	"regexp"
	"strings"
)

// malformedDSN is the text of the opener's error for a DSN that isn't well
// formed, in place of the driver's.
const malformedDSN = "the connection failed, and the driver's error is left out, since it can quote a piece of the password: " +
	"the DSN isn't well formed. Write it as user:password@tcp(host:3306)/name, with the password as it is, without percent-encoding"

// networkPattern matches the name of a network, such as tcp, or one that the
// program registered with the driver.
var networkPattern = regexp.MustCompile(`^[A-Za-z0-9_+.-]*$`)

// wellFormed reports whether dsn has the form
// user:password@network(address)/name?params, with the parts found as the
// driver finds them: the name starts after the last /, and the network after
// the last @ before it. The password may hold any character.
//
// For a DSN of another form, the driver's error can quote a piece of the
// password. Without the host, as in app:PASSWORD/name, or without the /, as
// in app:PIECE/REST@tcp(db), the driver takes app:PASSWORD or app:PIECE for
// the network, and its error names the network. database.Open removes a
// whole password from an error where it finds one in the DSN, and can't
// recognize a piece of one.
func wellFormed(dsn string) bool {
	slash := strings.LastIndex(dsn, "/")
	if slash < 0 || strings.Contains(dsn[slash:], "@") {
		return false
	}
	server := dsn[strings.LastIndex(dsn[:slash], "@")+1 : slash]
	network, address, ok := strings.Cut(server, "(")
	if !ok {
		// The driver knows a default address for these alone.
		return network == "" || network == "tcp" || network == "unix"
	}
	return networkPattern.MatchString(network) && strings.HasSuffix(address, ")")
}
