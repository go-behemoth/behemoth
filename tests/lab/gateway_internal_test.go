package lab

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each gateway passes on the client's address and the host, spreads the requests
// of the first lane over every replica, and has a lane for each replica. In the
// lane of Failover, the first replica gets every request. When it ends without an
// answer, a gateway sends the request to the other replica, or doesn't. The
// replicas are servers that answer with what they got.
//
// When the lines of a gateway change, it has a new way to write the header.
// Check that Behemoth reads it, and correct the comment of gateways. When again
// changes, correct that comment and the one of Failover.
func TestGatewaysPassTheClientOn(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a container for each gateway")
	}
	lines := map[string][]string{
		"nginx":   {"203.0.113.1, 10.0.0.7"},
		"traefik": {"10.0.0.7"},
		"haproxy": {"203.0.113.1", "10.0.0.7"},
	}
	again := map[string]bool{"nginx": true, "traefik": false, "haproxy": true}
	type got struct {
		Replica, Host string
		Lines         []string
	}
	for _, g := range gateways() {
		t.Run(g.name, func(t *testing.T) {
			t.Parallel()
			components := combination{in: inProcess, gateway: g.name}
			at, err := newPlace(t, components, "")
			require.NoError(t, err)
			// l := &Lab{TB: t, t: t, running: newRunning()}
			l := newLab(t)
			l.host = at.host()
			var addresses []string
			var dying atomic.Bool
			var reached [2]atomic.Int64
			for n, name := range []string{"1", "2"} {
				addresses = append(addresses, l.serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/.well-known/jwks.json" { // Traefik's health check
						return
					}
					if dying.Load() {
						_, _ = io.Copy(io.Discard, r.Body)
						reached[n].Add(1)
						if name == "1" {
							panic(http.ErrAbortHandler) // closes the connection
						}
					}
					w.WriteHeader(http.StatusUnauthorized) // as Behemoth answers a request without a session
					_ = json.NewEncoder(w).Encode(got{name, r.Host, r.Header.Values("X-Forwarded-For")})
				})))
			}
			running, err := startGateway(t, g, at, addresses)
			require.NoError(t, err)
			send := func(client string, lane int) (int, []byte) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, authURL+basePath, strings.NewReader("{}"))
				require.NoError(t, err)
				req.Header.Set("X-Forwarded-For", "203.0.113.1")
				res, err := running.send(req, client, lane)
				require.NoError(t, err)
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				return res.StatusCode, body
			}
			ask := func(client string, lane int) got {
				t.Helper()
				_, body := send(client, lane)
				var answer got
				require.NoError(t, json.Unmarshal(body, &answer), "%s", body)
				return answer
			}
			seen := map[string]bool{}
			for range 200 { // each of nginx's workers has its own turn
				seen[ask("10.0.0.7", 0).Replica] = true
			}
			assert.Len(t, seen, 2)
			for lane := 1; lane <= 2; lane++ {
				for range 3 {
					assert.Equal(t, got{strconv.Itoa(lane), "auth.lab.test", lines[g.name]}, ask("10.0.0.7", lane))
				}
			}
			for range 10 {
				assert.Equal(t, "1", ask("10.0.0.7", running.failover).Replica)
			}
			other := ask("10.0.0.8", 1).Lines
			assert.Contains(t, other[len(other)-1], "10.0.0.8", "another client has a connection of its own")
			assert.Contains(t, strings.Join(running.log(), "\n"), "POST "+basePath, "the log has the path of each request")

			dying.Store(true)
			status, _ := send("10.0.0.7", running.failover)
			if again[g.name] {
				assert.Equal(t, http.StatusUnauthorized, status, "the answer of the second replica")
				assert.EqualValues(t, 1, reached[1].Load())
			} else {
				assert.Equal(t, http.StatusBadGateway, status)
				assert.Zero(t, reached[1].Load())
			}
			assert.EqualValues(t, 1, reached[0].Load())
		})
	}
}
