// Package weburl checks the URLs an application configures. The plugins use
// it for the pages they send users to, and outbound and engine for their own
// exception for a service on the same machine.
package weburl

import (
	"fmt"
	"net"
	"net/url"
)

// IsLoopback reports whether host, the host name of a URL without its port,
// is localhost or a loopback address (127.0.0.0/8, ::1). A request to such a
// host stays on the machine that sends it, so plain HTTP exposes nothing.
func IsLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ParsePage parses raw, the address of a page of the application that a
// user's browser opens with a secret in the query, such as the token of a
// password reset. It returns an error for a URL that is not absolute, or
// not http or https.
//
// Plain HTTP sends that secret over the network in clear text, so ParsePage
// also returns an error for an http URL, unless its host is a loopback one
// (IsLoopback) or allowInsecure is set. The error names AllowInsecureURL,
// which is what each plugin calls the option it passes as allowInsecure.
//
// An error starts with the quoted URL. The caller puts the name of the
// option that holds the URL before it.
func ParsePage(raw string, allowInsecure bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%q is not an absolute http or https URL: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%q is not an absolute http or https URL", raw)
	}
	if u.Scheme == "http" && !allowInsecure && !IsLoopback(u.Hostname()) {
		return nil, fmt.Errorf("%q is plain http, where anyone on the network path can read the token or code in the address; "+
			"use https, or set AllowInsecureURL (localhost and the loopback addresses don't need it)", raw)
	}
	return u, nil
}
