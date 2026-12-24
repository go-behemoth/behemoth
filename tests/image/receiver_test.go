package image_test

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/go-behemoth/behemoth/webhook"
)

// TestExampleReceiver runs the receiver of examples/service in the image that
// its compose.yaml names, and sends it requests signed as Behemoth signs them.
func TestExampleReceiver(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	example, err := filepath.Abs(filepath.Join("..", "..", "examples", "service"))
	require.NoError(t, err)
	compose, err := os.ReadFile(filepath.Join(example, "compose.yaml"))
	require.NoError(t, err)
	image := regexp.MustCompile(`image: (node:\S+)`).FindSubmatch(compose)
	require.NotNil(t, image, "compose.yaml names no Node.js image")

	secret, old := webhook.SecretPrefix+strings.Repeat("QUJD", 11), webhook.SecretPrefix+strings.Repeat("REVG", 11)
	hooks := filepath.Join(t.TempDir(), "hooks")
	require.NoError(t, os.WriteFile(hooks, []byte(secret+"\n"), 0o600))
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true, ContainerRequest: testcontainers.ContainerRequest{
		Image:        testutils.PulledImage(t, ctx, string(image[1])),
		Cmd:          []string{"node", "/receiver.mjs"},
		Env:          map[string]string{"SECRET_FILE": "/run/secrets/hooks", "ADDRESS": "0.0.0.0"},
		ExposedPorts: []string{"3000/tcp"},
		WaitingFor:   wait.ForListeningPort("3000/tcp").WithStartupTimeout(time.Minute),
		HostConfigModifier: func(host *container.HostConfig) {
			host.Binds = []string{filepath.Join(example, "receiver", "receiver.mjs") + ":/receiver.mjs:ro", hooks + ":/run/secrets/hooks:ro"}
		},
	}})
	testcontainers.CleanupContainer(t, c)
	require.NoError(t, err)
	receiver := process{t: t, Container: c}
	endpoint, err := receiver.PortEndpoint(ctx, "3000/tcp", "http")
	require.NoError(t, err)

	// post signs with each of secrets, the first one current.
	post := func(id, body string, secrets ...string) (int, string) {
		t.Helper()
		versions := map[int]string{}
		for i, s := range secrets {
			versions[len(secrets)-i] = s
		}
		poster, err := webhook.NewPoster(endpoint, crypto.StaticSecretSource{Secrets: versions, Current: len(secrets)}, nil)
		require.NoError(t, err)
		status, answer, err := poster.Send(ctx, id, []byte(body), 1024)
		require.NoError(t, err)
		return status, string(answer)
	}
	signUp := func(email string) string {
		return `{"type": "auth.signUp.before", "data": {"payload": {"email": "` + email + `"}, "redacted": ["password"]}}`
	}

	status, answer := post("msg_1", signUp("ada@example.com"), secret)
	assert.Equal(t, 200, status)
	assert.JSONEq(t, `{"action": "continue"}`, answer)
	status, answer = post("msg_2", signUp(" Eve@Example.NET"), secret)
	assert.Equal(t, 200, status)
	assert.JSONEq(t, `{"action": "reject", "code": "blocked_domain", "message": "Use an address outside example.net."}`, answer)

	const created = `{"type": "data.user.created", "data": {"user": {"id": "u-1", "email": "ada@example.com"}}}`
	for range 2 { // the second is a repeat
		status, _ = post("msg_3", created, secret)
		assert.Equal(t, 204, status)
	}
	status, _ = post("msg_4", `{"type": "auth.signIn.after", "data": {}}`, secret)
	assert.Equal(t, 404, status)

	// The receiver refuses a request signed with another secret, or not signed
	// at all. During a rotation, one of the two signatures is enough.
	status, _ = post("msg_5", created, old)
	assert.Equal(t, 401, status)
	status, _ = post("msg_6", signUp("ada@example.com"), old, secret)
	assert.Equal(t, 200, status)
	assert.Equal(t, 401, send(t, "POST", endpoint, created))

	// A connection that breaks in the middle of a body doesn't stop it.
	conn, err := net.Dial("tcp", strings.TrimPrefix(endpoint, "http://"))
	require.NoError(t, err)
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: receiver\r\nContent-Length: 100\r\n\r\nhalf")
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond) // so that the body has begun
	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return strings.Contains(receiver.log(ctx), "aborted") }, 10*time.Second, 50*time.Millisecond, receiver.log(ctx))
	status, _ = post("msg_7", signUp("ada@example.com"), secret)
	assert.Equal(t, 200, status)

	log := receiver.log(ctx)
	assert.Equal(t, 1, strings.Count(log, "new user: ada@example.com (u-1)"), log)
	assert.NotContains(t, log, "QUJD")
}
