// Package image_test runs the image of behemothd, built from
// service/Dockerfile, as a platform runs it: a container with a mounted
// configuration file and mounted secrets, next to a database on the same
// network. It also runs the receiver of examples/service in its container.
//
// The test builds the image with the docker command, unless
// BEHEMOTH_TEST_SERVICE_IMAGE names one that is built already, as in CI.
package image_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/go-behemoth/behemoth/tests/testutils"
)

// localImage is the tag of the image that the test builds itself.
const localImage = "behemoth-tests/behemothd:local"

var build struct {
	once sync.Once
	err  error
}

// serviceImage returns the image named by BEHEMOTH_TEST_SERVICE_IMAGE, or
// builds service/Dockerfile from the repository's root, once for the whole
// test binary.
func serviceImage(t *testing.T) string {
	t.Helper()
	if image := os.Getenv("BEHEMOTH_TEST_SERVICE_IMAGE"); image != "" {
		return image
	}
	build.once.Do(func() {
		root, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			build.err = err
			return
		}
		out, err := exec.Command("docker", "build", "-f", filepath.Join(root, "service", "Dockerfile"), "-t", localImage, root).CombinedOutput()
		if err != nil {
			build.err = fmt.Errorf("docker build: %w\n%s", err, out)
		}
	})
	require.NoError(t, build.err)
	return localImage
}

// dialect is a database that the image supports.
type dialect struct {
	adapter string
	start   func(testing.TB, context.Context, ...testcontainers.ContainerCustomizer) (string, func())
	// dsn is the connection string of the test database, from a container
	// on the same network, where the database has the name db.
	dsn string
}

var dialects = []dialect{
	{"postgres", testutils.StartPostgresWith, "postgres://postgres:secret@db:5432/testdb?sslmode=disable"},
	{"mysql", testutils.StartMySQLWith, "root:secret@tcp(db:3306)/testdb?tls=false"},
}

// TestImage takes the image through the first deployment on an empty
// database: serve refuses to start before migrate, migrate applies the
// migration, and serve then passes its probes, serves a sign-up and a
// sign-in, and stops cleanly on SIGTERM.
func TestImage(t *testing.T) {
	for _, dialect := range dialects {
		t.Run(dialect.adapter, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			image := serviceImage(t)
			shared, err := network.New(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = shared.Remove(context.Background()) })
			_, stop := dialect.start(t, ctx, network.WithNetwork([]string{"db"}, shared))
			t.Cleanup(stop)
			d := newDeployment(t, image, shared.Name, dialect)

			refused := d.run(ctx, "serve")
			assert.Equal(t, 1, refused.exitCode(ctx))
			assert.Contains(t, refused.log(ctx), "the database needs a migration")
			assert.Contains(t, refused.log(ctx), "behemothd migrate -confirm")

			migrated := d.run(ctx, "migrate", "-confirm")
			require.Equal(t, 0, migrated.exitCode(ctx), migrated.log(ctx))

			served := d.serve(ctx)
			inspect, err := served.Inspect(ctx)
			require.NoError(t, err)
			assert.Equal(t, "65532:65532", inspect.Config.User)
			endpoint, err := served.PortEndpoint(ctx, "8080/tcp", "http")
			require.NoError(t, err)
			get := func(path string) int {
				t.Helper()
				return send(t, http.MethodGet, endpoint+path, "")
			}
			post := func(path, body string) int {
				t.Helper()
				return send(t, http.MethodPost, endpoint+"/api/auth"+path, body)
			}
			assert.Equal(t, http.StatusOK, get("/healthz"))
			assert.Equal(t, http.StatusOK, get("/readyz"))
			const credentials = `{"email": "ada@example.com", "password": "correct horse battery staple"}`
			assert.Equal(t, http.StatusCreated, post("/sign-up/email", credentials))
			assert.Equal(t, http.StatusOK, post("/sign-in/email", credentials))

			// docker stop sends SIGTERM, and SIGKILL after the timeout,
			// which is above the 8 seconds of shutdown_timeout.
			timeout := 20 * time.Second
			require.NoError(t, served.Stop(ctx, &timeout))
			assert.Equal(t, 0, served.exitCode(ctx), served.log(ctx))
			messages := served.messages(t, ctx)
			assert.Contains(t, messages, "serving")
			assert.Equal(t, "stopped", messages[len(messages)-1], served.log(ctx))
		})
	}
}

// deployment is the directory of the files that the containers mount, as a
// platform mounts a ConfigMap and Secrets: the configuration file, the
// master secret, and the database's connection string.
type deployment struct {
	t       *testing.T
	image   string
	network string
	dir     string
}

// newDeployment writes the files with mode 0440, and the directory of the
// master secret with mode 0750. They belong to the test's user and group.
// The image runs as user 65532, and the container gets the group, so the
// service reads them as it does under fsGroup on Kubernetes.
func newDeployment(t *testing.T, image, network string, dialect dialect) deployment {
	t.Helper()
	d := deployment{t: t, image: image, network: network, dir: t.TempDir()}
	config := strings.Join([]string{
		"version: 1",
		"secrets: {dir: /run/secrets/behemoth}",
		"database: {adapter: " + dialect.adapter + ", dsn: {file: /run/secrets/database-dsn}}",
		"router: {base_url: https://auth.example.com}",
		"plugins: {emailpassword: }",
	}, "\n")
	require.NoError(t, os.Mkdir(filepath.Join(d.dir, "secrets"), 0o750))
	for name, content := range map[string]string{
		"config.yaml":     config,
		"database-dsn":    dialect.dsn,
		"secrets/1":       strings.Repeat("ab", 32),
		"secrets/current": "1",
	} {
		path := filepath.Join(d.dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		require.NoError(t, os.Chmod(path, 0o440))
	}
	require.NoError(t, os.Chmod(filepath.Join(d.dir, "secrets"), 0o750))
	return d
}

// run starts a container of the image with the deployment's files and the
// arguments of behemothd, and returns it once it has started. It may have
// exited already.
func (d deployment) run(ctx context.Context, args ...string) process {
	d.t.Helper()
	return d.start(ctx, testcontainers.ContainerRequest{Cmd: args})
}

// serve starts the service, and returns its container once /healthz
// answers.
func (d deployment) serve(ctx context.Context) process {
	d.t.Helper()
	return d.start(ctx, testcontainers.ContainerRequest{
		ExposedPorts: []string{"8080/tcp"},
		WaitingFor:   wait.ForHTTP("/healthz").WithPort("8080/tcp").WithStartupTimeout(time.Minute),
	})
}

// start starts the container of request, with the image, the network, and
// the deployment's files.
func (d deployment) start(ctx context.Context, request testcontainers.ContainerRequest) process {
	d.t.Helper()
	request.Image = d.image
	request.Networks = []string{d.network}
	request.HostConfigModifier = func(host *container.HostConfig) {
		host.Binds = []string{
			filepath.Join(d.dir, "config.yaml") + ":/etc/behemoth/config.yaml:ro",
			filepath.Join(d.dir, "secrets") + ":/run/secrets/behemoth:ro",
			filepath.Join(d.dir, "database-dsn") + ":/run/secrets/database-dsn:ro",
		}
		host.GroupAdd = []string{strconv.Itoa(os.Getgid())}
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{ContainerRequest: request, Started: true})
	testcontainers.CleanupContainer(d.t, c)
	require.NoError(d.t, err)
	return process{t: d.t, Container: c}
}

// process is a container of the image.
type process struct {
	t *testing.T
	testcontainers.Container
}

// exitCode waits up to a minute for the container to exit, and returns its
// exit code.
func (p process) exitCode(ctx context.Context) int {
	p.t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		state, err := p.State(ctx)
		require.NoError(p.t, err)
		if !state.Running && state.Status != "created" {
			return state.ExitCode
		}
		require.True(p.t, time.Now().Before(deadline), "the container is still running:\n%s", p.log(ctx))
		time.Sleep(100 * time.Millisecond)
	}
}

// log returns what the container wrote to its standard output and error.
func (p process) log(ctx context.Context) string {
	p.t.Helper()
	logs, err := p.Logs(ctx)
	require.NoError(p.t, err)
	defer logs.Close()
	out, err := io.ReadAll(logs)
	require.NoError(p.t, err)
	return string(out)
}

// messages returns the msg of each line of the log, which has to be JSON
// lines alone.
func (p process) messages(t *testing.T, ctx context.Context) []string {
	t.Helper()
	var messages []string
	for _, line := range strings.Split(strings.TrimSpace(p.log(ctx)), "\n") {
		var fields struct {
			Msg string `json:"msg"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &fields), "a line that isn't JSON: %s", line)
		messages = append(messages, fields.Msg)
	}
	return messages
}

// send sends a request with a JSON body, and returns the status of the
// answer.
func send(t *testing.T, method, url, body string) int {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, response.Body)
	require.NoError(t, response.Body.Close())
	return response.StatusCode
}
