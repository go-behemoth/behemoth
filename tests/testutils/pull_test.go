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

	require.NoError(t, pullMissing(t.Context(), docker, registry.image, []string{registry.image}, []time.Duration{0}, logf))
	assert.Equal(t, 1, failures)
	_, err := docker.ImageInspect(t.Context(), registry.image)
	require.NoError(t, err)
}

// When every attempt fails, the error is the registry's.
func TestPullMissingReturnsTheRegistrysError(t *testing.T) {
	docker, registry := dockerClient(t), newRegistry(t)

	err := pullMissing(t.Context(), docker, registry.image, []string{registry.image}, []time.Duration{0}, t.Logf)
	require.ErrorContains(t, err, "attempt 2")
	require.ErrorContains(t, err, "the test refuses it")
}

// An image that its own registry refuses comes from the second source in the
// same attempt, and Docker has it under its own name.
func TestPullMissingFallsBackToTheSecondSource(t *testing.T) {
	docker, refusing, mirror := dockerClient(t), newRegistry(t), newRegistry(t)
	mirror.refusing.Store(false)
	t.Cleanup(func() {
		for _, name := range []string{refusing.image, mirror.image} {
			_, _ = docker.ImageRemove(context.Background(), name, client.ImageRemoveOptions{})
		}
	})
	var logged []string
	logf := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	require.NoError(t, pullMissing(t.Context(), docker, refusing.image, []string{refusing.image, mirror.image}, nil, logf))
	require.Len(t, logged, 1)
	assert.Contains(t, logged[0], "the test refuses it")
	_, err := docker.ImageInspect(t.Context(), refusing.image)
	require.NoError(t, err)
}

// When every source fails, the error names each one.
func TestPullMissingNamesEverySourceThatFailed(t *testing.T) {
	docker, first, second := dockerClient(t), newRegistry(t), newRegistry(t)

	err := pullMissing(t.Context(), docker, first.image, []string{first.image, second.image}, nil, t.Logf)
	require.ErrorContains(t, err, "from "+first.image)
	require.ErrorContains(t, err, "from "+second.image)
}

// Only an image of Docker Hub that has a tag has a copy to fall back to.
func TestSources(t *testing.T) {
	for image, mirrored := range map[string]string{
		"postgres:15":                                   "mirror.gcr.io/library/postgres:15",
		"postgres":                                      "mirror.gcr.io/library/postgres:latest",
		"testcontainers/ryuk:0.14.0":                    "mirror.gcr.io/testcontainers/ryuk:0.14.0",
		"docker.io/library/mysql:9":                     "mirror.gcr.io/library/mysql:9",
		"mcr.microsoft.com/mssql/server:2019-latest":    "",
		"localhost:5000/present:1":                      "",
		"postgres:15@sha256:" + strings.Repeat("a", 64): "",
	} {
		want := []string{image}
		if mirrored != "" {
			want = append(want, mirrored)
		}
		assert.Equal(t, want, sources(image), image)
	}
}
