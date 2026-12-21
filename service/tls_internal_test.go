package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/telemetry"
)

// pair is a self-signed certificate for 127.0.0.1 and localhost, with its key,
// in PEM.
type pair struct {
	cert         *x509.Certificate
	certPEM      []byte
	keyPEM       []byte
	expiresInLog string // the expiry as the log line writes it
}

// newPair returns a new pair that expires at notAfter.
func newPair(t *testing.T, notAfter time.Time) pair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return pairWith(t, key, notAfter)
}

// renew returns a new certificate for the key of p, as cert-manager makes one
// under the rotation policy Never.
func renew(t *testing.T, p pair, notAfter time.Time) pair {
	t.Helper()
	block, _ := pem.Decode(p.keyPEM)
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err)
	return pairWith(t, key.(*ecdsa.PrivateKey), notAfter)
}

// pairWith returns a new certificate for key that expires at notAfter.
func pairWith(t *testing.T, key *ecdsa.PrivateKey, notAfter time.Time) pair {
	t.Helper()
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "localhost"},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pair{
		cert:         cert,
		certPEM:      pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:       pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		expiresInLog: cert.NotAfter.UTC().Format(time.RFC3339),
	}
}

// mount is a folder that holds tls.crt and tls.key as the kubelet mounts the
// files of a Secret: each name is a link through ..data, a link to the folder
// of the current version, which a change replaces in one rename.
type mount struct {
	dir      string
	versions int
}

// newMount returns a mount in a new temporary folder that holds certPEM and
// keyPEM.
func newMount(t *testing.T, certPEM, keyPEM []byte) *mount {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the links of a mount need a Unix system")
	}
	m := &mount{dir: t.TempDir()}
	m.put(t, certPEM, keyPEM, 0o600)
	for _, name := range []string{"tls.crt", "tls.key"} {
		require.NoError(t, os.Symlink(filepath.Join("..data", name), filepath.Join(m.dir, name)))
	}
	return m
}

// put replaces the two files at once, as the kubelet does when the Secret
// changes. keyMode is the mode of the key file.
func (m *mount) put(t *testing.T, certPEM, keyPEM []byte, keyMode os.FileMode) {
	t.Helper()
	m.versions++
	version := fmt.Sprintf("..v%d", m.versions)
	require.NoError(t, os.Mkdir(filepath.Join(m.dir, version), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(m.dir, version, "tls.crt"), certPEM, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(m.dir, version, "tls.key"), keyPEM, keyMode))
	require.NoError(t, os.Chmod(filepath.Join(m.dir, version, "tls.key"), keyMode)) // past the umask
	link := filepath.Join(m.dir, "..data_tmp")
	require.NoError(t, os.Symlink(version, link))
	require.NoError(t, os.Rename(link, filepath.Join(m.dir, "..data")))
}

// settings returns the server.tls section for the mount's files.
func (m *mount) settings(interval time.Duration) TLS {
	return TLS{CertFile: filepath.Join(m.dir, "tls.crt"), KeyFile: filepath.Join(m.dir, "tls.key"), Interval: interval}
}

// debugLog returns a logger that writes JSON lines to out, at Debug and above.
func debugLog(out *logBuffer) telemetry.Logger {
	return telemetry.NewSlogLogger(slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

// serial returns the serial number of the certificate that c serves.
func serial(t *testing.T, c *certificates) *big.Int {
	t.Helper()
	served, err := c.get(&tls.ClientHelloInfo{ServerName: "localhost"})
	require.NoError(t, err)
	return served.Leaf.SerialNumber
}

// The pair is served, and the log gives its expiry.
func TestLoadCertificates(t *testing.T) {
	first := newPair(t, time.Now().Add(90*24*time.Hour))
	m := newMount(t, first.certPEM, first.keyPEM)
	out := &logBuffer{}
	c, err := loadCertificates(t.Context(), m.settings(0), debugLog(out))
	require.NoError(t, err)
	assert.Equal(t, first.cert.SerialNumber, serial(t, c))

	lines := out.lines(t)
	require.Len(t, lines, 1, out.String())
	assert.Equal(t, "INFO", lines[0]["level"])
	assert.Equal(t, logCertificateLoaded, lines[0]["msg"])
	assert.Equal(t, first.expiresInLog, lines[0]["expires"])

	config := c.config()
	assert.Equal(t, uint16(tls.VersionTLS12), config.MinVersion)
	served, err := config.GetCertificate(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	assert.Equal(t, first.cert.SerialNumber, served.Leaf.SerialNumber)
}

// A pair that can't be served fails the load, with the key of the file to
// correct.
func TestLoadCertificatesRefuses(t *testing.T) {
	first := newPair(t, time.Now().Add(time.Hour))
	other := newPair(t, time.Now().Add(time.Hour))
	for name, tc := range map[string]struct {
		certPEM, keyPEM []byte
		keyMode         os.FileMode
		settings        func(TLS) TLS
		want            string
	}{
		"no certificate file": {first.certPEM, first.keyPEM, 0o600, func(s TLS) TLS { s.CertFile += ".missing"; return s },
			"server.tls.cert_file: open "},
		"no key file": {first.certPEM, first.keyPEM, 0o600, func(s TLS) TLS { s.KeyFile += ".missing"; return s },
			"server.tls.key_file: "},
		"a key that other users can read": {first.certPEM, first.keyPEM, 0o644, nil,
			"server.tls.key_file: " + "%s has mode 0644, which lets other users read it: set 0400, or 0440 with a group the process is in"},
		"an empty key": {first.certPEM, nil, 0o600, nil,
			"server.tls.key_file: %s is empty"},
		"the key of another certificate": {first.certPEM, other.keyPEM, 0o600, nil,
			"server.tls: the files don't hold a certificate and its private key: tls: private key does not match public key"},
		"no PEM": {[]byte("not a certificate"), first.keyPEM, 0o600, nil,
			"server.tls: the files don't hold a certificate and its private key: tls: failed to find any PEM data in certificate input"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMount(t, first.certPEM, first.keyPEM)
			m.put(t, tc.certPEM, tc.keyPEM, tc.keyMode)
			settings := m.settings(0)
			if tc.settings != nil {
				settings = tc.settings(settings)
			}
			out := &logBuffer{}
			c, err := loadCertificates(t.Context(), settings, debugLog(out))
			assert.Nil(t, c)
			want := tc.want
			if strings.Contains(want, "%s") {
				want = fmt.Sprintf(want, settings.KeyFile)
			}
			require.Error(t, err)
			assert.True(t, strings.HasPrefix(err.Error(), want), err.Error())
			assert.Empty(t, out.String())
		})
	}
}

// A reload serves a pair that changed, and keeps the served one when the new
// one can't be served.
func TestCertificatesReload(t *testing.T) {
	first := newPair(t, time.Now().Add(time.Hour))
	m := newMount(t, first.certPEM, first.keyPEM)
	out := &logBuffer{}
	c, err := loadCertificates(t.Context(), m.settings(0), debugLog(out))
	require.NoError(t, err)

	// The same content, written again, changes nothing.
	m.put(t, first.certPEM, first.keyPEM, 0o600)
	served, _ := c.get(nil)
	require.NoError(t, c.reload(t.Context()))
	again, _ := c.get(nil)
	assert.Same(t, served, again)
	assert.Len(t, out.lines(t), 1)

	second := newPair(t, time.Now().Add(2*time.Hour))
	m.put(t, second.certPEM, second.keyPEM, 0o600)
	require.NoError(t, c.reload(t.Context()))
	assert.Equal(t, second.cert.SerialNumber, serial(t, c))
	loaded := out.withMessage(t, logCertificateLoaded)
	require.Len(t, loaded, 2)
	assert.Equal(t, second.expiresInLog, loaded[1]["expires"])

	// A new certificate with the old key, as when a tool writes one file and
	// then the other.
	third := newPair(t, time.Now().Add(3*time.Hour))
	m.put(t, third.certPEM, second.keyPEM, 0o600)
	assert.ErrorContains(t, c.reload(t.Context()), "private key does not match public key")
	assert.Equal(t, second.cert.SerialNumber, serial(t, c))

	m.put(t, third.certPEM, third.keyPEM, 0o644)
	assert.ErrorContains(t, c.reload(t.Context()), "which lets other users read it")
	assert.Equal(t, second.cert.SerialNumber, serial(t, c))

	m.put(t, third.certPEM, third.keyPEM, 0o400)
	require.NoError(t, c.reload(t.Context()))
	assert.Equal(t, third.cert.SerialNumber, serial(t, c))
	assert.Len(t, out.withMessage(t, logCertificateLoaded), 3)

	// A renewal that keeps the key changes the certificate alone.
	renewed := renew(t, third, time.Now().Add(4*time.Hour))
	require.Equal(t, third.keyPEM, renewed.keyPEM)
	m.put(t, renewed.certPEM, renewed.keyPEM, 0o400)
	require.NoError(t, c.reload(t.Context()))
	assert.Equal(t, renewed.cert.SerialNumber, serial(t, c))

	// A key that changes alone is checked too.
	m.put(t, renewed.certPEM, first.keyPEM, 0o400)
	assert.ErrorContains(t, c.reload(t.Context()), "private key does not match public key")
	assert.Equal(t, renewed.cert.SerialNumber, serial(t, c))
}

// The watch serves a new pair at its next read, and logs a pair that it
// can't serve at Warn.
func TestCertificatesWatch(t *testing.T) {
	first := newPair(t, time.Now().Add(time.Hour))
	m := newMount(t, first.certPEM, first.keyPEM)
	out := &logBuffer{}
	c, err := loadCertificates(t.Context(), m.settings(5*time.Millisecond), debugLog(out))
	require.NoError(t, err)
	t.Cleanup(c.background(t.Context())) // after the end of t.Context()

	second := newPair(t, time.Now().Add(2*time.Hour))
	m.put(t, second.certPEM, second.keyPEM, 0o600)
	require.Eventually(t, func() bool { return serial(t, c).Cmp(second.cert.SerialNumber) == 0 },
		5*time.Second, 5*time.Millisecond, out.String())

	m.put(t, first.certPEM, second.keyPEM, 0o600)
	require.Eventually(t, func() bool { return len(out.withMessage(t, logCertificateFailed)) > 0 },
		5*time.Second, 5*time.Millisecond, out.String())
	failed := out.withMessage(t, logCertificateFailed)[0]
	assert.Equal(t, "WARN", failed["level"])
	assert.Contains(t, failed[telemetry.FieldError], "server.tls: the files don't hold a certificate and its private key")
	assert.Equal(t, second.cert.SerialNumber, serial(t, c))
}

// stop ends the watch, though its context goes on, and returns once it has
// ended. A context that ends ends it too.
func TestCertificatesBackgroundStops(t *testing.T) {
	first := newPair(t, time.Now().Add(time.Hour))
	m := newMount(t, first.certPEM, first.keyPEM)
	c, err := loadCertificates(t.Context(), m.settings(0), debugLog(&logBuffer{}))
	require.NoError(t, err)

	stopped := make(chan struct{})
	go func() {
		c.background(context.Background())()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop didn't end the watch")
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		c.watch(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the context didn't end the watch")
	}
}

// Without an interval, the files are read every 30 seconds.
func TestTLSInterval(t *testing.T) {
	assert.Equal(t, 30*time.Second, TLS{}.interval())
	assert.Equal(t, time.Minute, TLS{Interval: time.Minute}.interval())
}
