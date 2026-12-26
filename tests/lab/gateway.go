package lab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/testcontainers/testcontainers-go"

	"github.com/go-behemoth/behemoth/tests/testutils"
)

// gatewayNone is the value of -gateway without one. The lab then writes the
// header that names the client itself, as HAProxy does.
const gatewayNone = "none"

// gateway is a program that takes the clients' requests and spreads them over
// the replicas. It runs in a container.
type gateway struct {
	name     string
	image    string
	variable string // names another image
	path     string // of the configuration in the container
	config   string // a template over gatewaySettings
	// arguments returns those of the program. Nil means those of the image.
	arguments func(gatewaySettings) []string
}

// gatewaySettings is what a configuration needs to know.
type gatewaySettings struct {
	Lab   string // the address that the clients' connections come from
	Lanes []lane
}

// lane is a port of the gateway, and the replicas behind it. The first lane has
// all of them. Each replica also has one of its own, for On. The last lane is for
// Failover.
type lane struct {
	Name     string
	Port     int
	Replicas []string // their addresses
	Failover bool     // whether the first replica takes every request while it runs
}

// gateways returns every gateway. A new one is an entry here.
//
// Each reads the client's address from the PROXY protocol, and has the settings
// that its documentation shows for a proxy. They write X-Forwarded-For in three
// ways: nginx adds the address to the client's own line, Traefik replaces that
// line, and HAProxy adds a second one.
//
// nginx and HAProxy are set to send a POST again when a replica ended without an
// answer. By default, neither does. Traefik doesn't either, even with its retry
// middleware.
func gateways() []gateway {
	return []gateway{
		{
			name: "nginx", image: "nginx:1.31-alpine", variable: "BEHEMOTH_TEST_NGINX_IMAGE",
			path: "/etc/nginx/conf.d/default.conf",
			config: `{{range .Lanes}}
upstream {{.Name}} {
	zone {{.Name}} 64k;{{$lane := .}}
	{{range $n, $address := .Replicas}}server {{$address}} fail_timeout=1s{{if and $lane.Failover $n}} backup{{end}};
	{{end}}keepalive 16;
}
server {
	listen {{.Port}} proxy_protocol;
	set_real_ip_from {{$.Lab}};
	real_ip_header proxy_protocol;
	location / {
		proxy_pass http://{{.Name}};
		proxy_http_version 1.1;
		proxy_connect_timeout 1s;
		proxy_next_upstream error timeout non_idempotent;
		proxy_set_header Connection "";
		proxy_set_header Host $host;
		proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
		proxy_set_header X-Forwarded-Proto https;
	}
}
{{end}}`,
		},
		{
			name: "traefik", image: "traefik:v3.8", variable: "BEHEMOTH_TEST_TRAEFIK_IMAGE",
			path: "/etc/traefik/dynamic.yaml",
			config: `http:
  routers:{{range .Lanes}}
    {{.Name}}: {rule: 'PathPrefix(` + "`/`" + `)', entryPoints: [{{.Name}}], service: {{.Name}}}{{end}}
  services:{{range .Lanes}}{{if .Failover}}
    {{.Name}}: {failover: {service: only1, fallback: all}}{{else}}
    {{.Name}}:
      loadBalancer:
        healthCheck: {path: /.well-known/jwks.json, interval: 500ms, timeout: 2s}
        servers:{{range .Replicas}}
        - url: http://{{.}}{{end}}{{end}}{{end}}
`,
			arguments: func(s gatewaySettings) []string {
				// By default, Traefik waits 2 seconds before it uses the file, and 30
				// for a connection to an address that no longer answers.
				args := []string{"--accessLog=true", "--providers.file.filename=/etc/traefik/dynamic.yaml",
					"--providers.providersThrottleDuration=10ms", "--serversTransport.forwardingTimeouts.dialTimeout=1s"}
				for _, lane := range s.Lanes {
					args = append(args, fmt.Sprintf("--entryPoints.%s.address=:%d", lane.Name, lane.Port),
						fmt.Sprintf("--entryPoints.%s.proxyProtocol.trustedIPs=%s", lane.Name, s.Lab))
				}
				return args
			},
		},
		{
			// Without maxconn, HAProxy derives it from the machine's limit of
			// open files.
			name: "haproxy", image: "haproxy:3.2-alpine", variable: "BEHEMOTH_TEST_HAPROXY_IMAGE",
			path: "/usr/local/etc/haproxy/haproxy.cfg",
			config: `global
	log stdout format raw local0
	maxconn 4000
defaults
	mode http
	log global
	option httplog
	option forwardfor
	timeout connect 1s
	timeout client 60s
	timeout server 60s
	retries 3
	option redispatch 1
	retry-on conn-failure empty-response
	default-server check inter 500 fall 2
{{range .Lanes}}
listen {{.Name}}
	bind :{{.Port}} accept-proxy
	http-request set-header X-Forwarded-Proto https
	balance {{if .Failover}}first{{else}}roundrobin{{end}}{{range $n, $address := .Replicas}}
	server replica{{$n}} {{$address}}{{end}}
{{end}}`,
		},
	}
}

func gatewayNamed(name string) (gateway, bool) {
	for _, g := range gateways() {
		if g.name == name {
			return g, true
		}
	}
	return gateway{}, false
}

// firstLane is the port of the lane with every replica. Those of the replicas
// follow it.
const firstLane = 8080

// runningGateway is a gateway in front of the replicas of a run.
type runningGateway struct {
	name      string
	address   string // of its container
	container string // its ID
	failover  int    // the lane for Failover
	transport *http.Transport
	kept      []string // its log, once the container is gone
}

// startGateway starts a gateway in the network of a place, in front of the
// replicas at addresses. It returns once every lane answers.
func startGateway(t testing.TB, g gateway, at place, addresses []string) (*runningGateway, error) {
	t.Helper()
	settings := gatewaySettings{Lab: at.machine, Lanes: []lane{{Name: "all", Port: firstLane, Replicas: addresses}}}
	for n, address := range addresses {
		settings.Lanes = append(settings.Lanes, lane{Name: fmt.Sprintf("only%d", n+1), Port: firstLane + n + 1, Replicas: []string{address}})
	}
	if len(addresses) > 1 {
		settings.Lanes = append(settings.Lanes, lane{Name: "failover", Port: firstLane + len(addresses) + 1, Replicas: addresses, Failover: true})
	}
	var config bytes.Buffer
	if err := template.Must(template.New(g.name).Parse(g.config)).Execute(&config, settings); err != nil {
		return nil, err
	}
	request := testcontainers.ContainerRequest{
		Image:    testutils.PulledImage(t, t.Context(), testutils.Image(g.variable, g.image)),
		Networks: []string{at.network},
		Files:    []testcontainers.ContainerFile{{Reader: &config, ContainerFilePath: g.path, FileMode: 0o644}},
	}
	if g.arguments != nil {
		request.Cmd = g.arguments(settings)
	}
	c, err := testcontainers.GenericContainer(t.Context(), testcontainers.GenericContainerRequest{ContainerRequest: request, Started: true})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", g.name, err)
	}
	running := &runningGateway{name: g.name, container: c.GetContainerID(), failover: len(addresses) + 1}
	t.Cleanup(func() { running.kept = running.log() }) // before the container goes
	if running.address, err = c.ContainerIP(t.Context()); err != nil {
		return nil, err
	}
	running.transport = &http.Transport{DialContext: running.dial, MaxIdleConns: 100, IdleConnTimeout: 30 * time.Second}
	t.Cleanup(running.transport.CloseIdleConnections)
	for n := range settings.Lanes {
		if err := succeeds(time.Now(), startLimit, func() error { return running.answers(t.Context(), n) }); err != nil {
			return nil, fmt.Errorf("%s does not answer: %w\n%s", g.name, err, strings.Join(running.log(), "\n"))
		}
	}
	return running, nil
}

// dial opens a connection to a port of the gateway, and names the client in the
// first line, as version 1 of the PROXY protocol does. send has put the client's
// address where the host is.
func (g *runningGateway) dial(ctx context.Context, network, address string) (net.Conn, error) {
	client, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(g.address, port))
	if err != nil {
		return nil, err
	}
	from := conn.LocalAddr().(*net.TCPAddr).Port
	if _, err := fmt.Fprintf(conn, "PROXY TCP4 %s %s %d %s\r\n", client, g.address, from, port); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// send sends the request of a client at an address to a lane. A connection
// belongs to one client, since it carries the address. The transport reuses a
// connection only for the same host, so the client's address takes that place.
func (g *runningGateway) send(req *http.Request, client string, lane int) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Host = req.URL.Host
	out.URL.Scheme, out.URL.Host = "http", net.JoinHostPort(client, strconv.Itoa(firstLane+lane))
	return g.transport.RoundTrip(out)
}

// answers returns an error unless a replica answers through a lane.
func (g *runningGateway) answers(ctx context.Context, lane int) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL+basePath+"/session", nil)
	if err != nil {
		return err
	}
	res, err := g.send(req, "10.255.255.255", lane)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusUnauthorized || !json.Valid(body) {
		return fmt.Errorf("GET /session got %d: %.200s", res.StatusCode, body)
	}
	return nil
}

// log returns the lines that the gateway has written so far.
func (g *runningGateway) log() []string {
	if g.kept != nil {
		return g.kept
	}
	text, err := docker("logs", g.container)
	if err != nil {
		return []string{err.Error()}
	}
	return strings.Split(text, "\n")
}
