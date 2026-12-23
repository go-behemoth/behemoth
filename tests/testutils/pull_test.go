package testutils

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

// registry serves one image. While refusing is set, it answers a download of
// the image's layer with an error.
type registry struct {
	image    string // the image's name, with the registry's address
	refusing atomic.Bool
}

func newRegistry(t *testing.T) *registry {
	t.Helper()
	digest := func(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

	// The test's name in the layer keeps Docker from having it already.
	var archive, layer bytes.Buffer
	files := tar.NewWriter(&archive)
	content := fmt.Sprint(t.Name(), time.Now().UnixNano())
	require.NoError(t, files.WriteHeader(&tar.Header{Name: "test", Mode: 0o644, Size: int64(len(content))}))
	_, err := files.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, files.Close())
	compressed := gzip.NewWriter(&layer)
	_, err = compressed.Write(archive.Bytes())
	require.NoError(t, err)
	require.NoError(t, compressed.Close())

	config := fmt.Appendf(nil, `{"architecture":"amd64","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":[%q]}}`, digest(archive.Bytes()))
	const manifestType = "application/vnd.docker.distribution.manifest.v2+json"
	manifest := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,`+
		`"config":{"mediaType":"application/vnd.docker.container.image.v1+json","size":%d,"digest":%q},`+
		`"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","size":%d,"digest":%q}]}`,
		manifestType, len(config), digest(config), layer.Len(), digest(layer.Bytes()))

	r := &registry{}
	r.refusing.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		path := request.URL.Path
		switch {
		case path == "/v2/":
		case strings.Contains(path, "/manifests/"):
			w.Header().Set("Content-Type", manifestType)
			w.Header().Set("Docker-Content-Digest", digest(manifest))
			w.Header().Set("Content-Length", fmt.Sprint(len(manifest)))
			if request.Method != http.MethodHead {
				_, _ = w.Write(manifest)
			}
		case strings.HasSuffix(path, digest(config)):
			_, _ = w.Write(config)
		case r.refusing.Load():
			// Docker gives up at once on a 403. It retries other errors
			// itself, such as a 500, with pauses of seconds.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":[{"code":"DENIED","message":"the test refuses it"}]}`))
		default:
			_, _ = w.Write(layer.Bytes())
		}
	}))
	t.Cleanup(server.Close)
	// Docker reaches a registry on localhost without TLS.
	r.image = strings.Replace(server.URL, "http://127.0.0.1", "localhost", 1) + "/present:1"
	return r
}

func dockerClient(t *testing.T) *testcontainers.DockerClient {
	t.Helper()
	docker, err := testcontainers.NewDockerClientWithOpts(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = docker.Close() })
	return docker
}

// A download that the registry refuses is tried again, and Docker then has
// the image.
func TestPullMissingTriesARefusedDownloadAgain(t *testing.T) {
	docker, registry := dockerClient(t), newRegistry(t)
	t.Cleanup(func() {
		_, _ = docker.ImageRemove(context.Background(), registry.image, client.ImageRemoveOptions{})
	})
	failures := 0
	logf := func(string, ...any) {
		failures++
		registry.refusing.Store(false)
	}

	require.NoError(t, pullMissing(t.Context(), docker, registry.image, []time.Duration{0}, logf))
	assert.Equal(t, 1, failures)
	_, err := docker.ImageInspect(t.Context(), registry.image)
	require.NoError(t, err)
}

// When every attempt fails, the error is the registry's.
func TestPullMissingReturnsTheRegistrysError(t *testing.T) {
	docker, registry := dockerClient(t), newRegistry(t)

	err := pullMissing(t.Context(), docker, registry.image, []time.Duration{0}, t.Logf)
	require.ErrorContains(t, err, "attempt 2")
	require.ErrorContains(t, err, "the test refuses it")
}
