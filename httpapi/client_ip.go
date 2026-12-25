package httpapi

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/go-behemoth/behemoth/errs"
)

// ClientIPConfig says which peers may name the client in a header: the
// trusted proxies and the header they set. NewClientConfig builds it, from
// RouterConfig.TrustedProxies and ClientIPHeader, and ClientIP reads it.
type ClientIPConfig struct {
	trustedNets []*net.IPNet
	header      string
}

// NewClientConfig parses trustedProxies (CIDR blocks, the reverse proxies/
// load balancers allowed to set forwarding headers) once at boot. header
// defaults to "X-Forwarded-For".
func NewClientConfig(trustedProxies []string, header string) (*ClientIPConfig, error) {
	if header == "" {
		header = "X-Forwarded-For"
	}

	nets := make([]*net.IPNet, 0, len(trustedProxies))
	for _, cidr := range trustedProxies {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, errs.NewConfigurationError("ClientIP.Config", fmt.Sprintf("invalid trusted proxy CIDR %q", cidr), err)
		}
		nets = append(nets, n)
	}
	return &ClientIPConfig{trustedNets: nets, header: header}, nil
}

// IsTrusted reports whether ipStr is the address of a trusted proxy.
func (c *ClientIPConfig) IsTrusted(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}

	for _, n := range c.trustedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP resolves the real client address defensively:
//   - If the DIRECT connection (r.RemoteAddr) isn't itself from a trusted
//     proxy, the forwarding header is IGNORED ENTIRELY — anyone can set
//     X-Forwarded-For on a raw request, so trusting it from an untrusted
//     peer is a direct rate-limit-bypass vector (attacker sets a fresh IP
//     per request, sails past a per-IP limit for free).
//   - If the direct peer IS trusted, walk the header's comma-separated chain
//     from the RIGHT (closest hop to us) and return the first entry that
//     is NOT itself a trusted proxy — i.e. the nearest untrusted hop, which
//     is the real client as far as our infrastructure can vouch for.
//
// A header with several lines is one chain, in the order of the lines. Some
// proxies, such as HAProxy, add a line of their own after the client's. Empty
// entries are skipped, as RFC 9110 (section 5.6.1.2) requires.
func ClientIP(r *http.Request, cfg *ClientIPConfig) string {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remote = r.RemoteAddr // no port present — use as-is
	}
	if len(cfg.trustedNets) == 0 || !cfg.IsTrusted(remote) {
		return remote
	}
	parts := strings.Split(strings.Join(r.Header.Values(cfg.header), ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		candidate := strings.TrimSpace(parts[i])
		if candidate != "" && !cfg.IsTrusted(candidate) {
			return candidate
		}
	}
	return remote // no entry, or every hop in the chain was a trusted proxy: the direct peer
}
