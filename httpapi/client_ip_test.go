package httpapi

import (
	"net/http"
	"testing"
)

// ClientIP returns the last entry that is no trusted proxy, over all lines of
// the header, without its port. The client can write everything before that
// entry, so an entry that is no address ends the search at the direct peer.
func TestClientIP(t *testing.T) {
	const proxy, client, forged = "10.0.0.5:4000", "203.0.113.7", "198.51.100.1"
	for name, tc := range map[string]struct {
		peer  string
		lines []string
		want  string
	}{
		"no header":                       {proxy, nil, "10.0.0.5"},
		"one entry":                       {proxy, []string{client}, client},
		"a forged entry on the same line": {proxy, []string{forged + ", " + client}, client},
		// HAProxy's option forwardfor adds a line of its own.
		"a forged line before the proxy's": {proxy, []string{forged, client}, client},
		"two forged lines":                 {proxy, []string{forged, "198.51.100.2, 198.51.100.3", client}, client},
		"a second proxy adds a line":       {proxy, []string{forged, client, "10.0.0.6"}, client},
		"only trusted proxies":             {proxy, []string{"10.0.0.6", "10.0.0.7"}, "10.0.0.5"},
		"an empty line at the end":         {proxy, []string{client, ""}, client},
		"empty entries at the end":         {proxy, []string{client + ", ,"}, client},
		"nothing but empty entries":        {proxy, []string{"", " , "}, "10.0.0.5"},
		"a port":                           {proxy, []string{client + ":50001"}, client},
		"a trusted proxy with a port":      {proxy, []string{forged + ", " + client + ":50001, 10.0.0.6:443"}, client},
		"IPv6":                             {proxy, []string{"2001:DB8::1"}, "2001:db8::1"},
		"IPv6 in brackets":                 {proxy, []string{"[2001:db8::1]"}, "2001:db8::1"},
		"IPv6 with a port":                 {proxy, []string{"[2001:db8::1]:50001"}, "2001:db8::1"},
		"IPv4 written as IPv6":             {proxy, []string{"::ffff:203.0.113.7"}, client},
		"no address":                       {proxy, []string{"unknown"}, "10.0.0.5"},
		"a forged entry, then no address":  {proxy, []string{forged + ", _hidden, 10.0.0.6"}, "10.0.0.5"},
		"a port that is no number":         {proxy, []string{client + ":http"}, "10.0.0.5"},
		"a peer that is no trusted proxy":  {"192.0.2.9:4000", []string{forged, client}, "192.0.2.9"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, header := range []string{"", "x-real-ip"} {
				cfg, err := NewClientConfig([]string{"10.0.0.0/8"}, header)
				if err != nil {
					t.Fatal(err)
				}
				r := &http.Request{RemoteAddr: tc.peer, Header: http.Header{}}
				for _, line := range tc.lines {
					r.Header.Add(cfg.header, line)
				}
				if got := ClientIP(r, cfg); got != tc.want {
					t.Errorf("%s %q from %s: ClientIP = %q, want %q", cfg.header, tc.lines, tc.peer, got, tc.want)
				}
			}
		})
	}
}
