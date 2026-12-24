package service

import (
	"bytes"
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
	"testing/synctest"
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

// pairWith returns a new certificate for key that is valid since an hour ago
// and expires at notAfter.
func pairWith(t *testing.T, key *ecdsa.PrivateKey, notAfter time.Time) pair {
	t.Helper()
	return pairValid(t, key, "localhost", time.Now().Add(-time.Hour), notAfter)
}

// newPairValid returns a new pair with the common name name, which may be
// empty, that is valid from notBefore to notAfter.
func newPairValid(t *testing.T, name string, notBefore, notAfter time.Time) pair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return pairValid(t, key, name, notBefore, notAfter)
}

// pairValid returns a new certificate for key with the common name name,
// which may be empty, that is valid from notBefore to notAfter.
func pairValid(t *testing.T, key *ecdsa.PrivateKey, name string, notBefore, notAfter time.Time) pair {
	t.Helper()
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:             notBefore,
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

// A certificate that clients refuse gets a warning when it is loaded, and so
// does one that expires soon: within a sixth of its lifetime, and 14 days at
// most. A certificate that follows the served one in the file counts too.
func TestLoadCertificatesWarnsOfExpiry(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Now()
	valid := newPairValid(t, "valid", now.Add(-30*day), now.Add(60*day))
	soon := newPairValid(t, "soon", now.Add(-80*day), now.Add(10*day))
	expired := newPairValid(t, "expired", now.Add(-90*day), now.Add(-time.Minute))
	for name, tc := range map[string]struct {
		served  pair
		follows []pair
		want    string
		about   pair
		subject string
	}{
		"valid":                          {served: valid},
		"expired":                        {served: expired, want: logCertificateExpired, about: expired, subject: "CN=expired"},
		"an intermediate has expired":    {served: valid, follows: []pair{valid, expired}, want: logCertificateExpired, about: expired, subject: "CN=expired"},
		"the first of two that expired":  {served: expired, follows: []pair{newPairValid(t, "older", now.Add(-90*day), now.Add(-day))}, want: logCertificateExpired, about: expired, subject: "CN=expired"},
		"expired counts before soon":     {served: soon, follows: []pair{expired}, want: logCertificateExpired, about: expired, subject: "CN=expired"},
		"the first of two that end soon": {served: soon, follows: []pair{newPairValid(t, "later", now.Add(-80*day), now.Add(11*day))}, want: logCertificateExpiresSoon, about: soon, subject: "CN=soon"},
	} {
		t.Run(name, func(t *testing.T) {
			certPEM := bytes.Clone(tc.served.certPEM)
			for _, p := range tc.follows {
				certPEM = append(certPEM, p.certPEM...)
			}
			m := newMount(t, certPEM, tc.served.keyPEM)
			assertExpiryWarning(t, m, tc.want, tc.about, tc.subject)
		})
	}

	for name, tc := range map[string]struct {
		since, left time.Duration // of the lifetime
		want        string
	}{
		"90 days, 15 days before":       {75 * day, 15 * day, ""},
		"90 days, under 14 days before": {76*day + time.Hour, 14*day - time.Hour, logCertificateExpiresSoon},
		"6 days, over 1 day before":     {5*day - time.Hour, day + time.Hour, ""},
		"6 days, under 1 day before":    {5*day + time.Hour, day - time.Hour, logCertificateExpiresSoon},
		"a year, 15 days before":        {350 * day, 15 * day, ""},
		"not valid yet":                 {-time.Hour, 90 * day, logCertificateNotValidYet},
	} {
		t.Run(name, func(t *testing.T) {
			// Without a common name, the warning names the DNS names.
			p := newPairValid(t, "", now.Add(-tc.since), now.Add(tc.left))
			assertExpiryWarning(t, newMount(t, p.certPEM, p.keyPEM), tc.want, p, "localhost")
		})
	}
}

// assertExpiryWarning loads the pair of m, and checks that the log has the
// warning want about the certificate of about, named subject, or none when
// want is empty.
func assertExpiryWarning(t *testing.T, m *mount, want string, about pair, subject string) {
	t.Helper()
	out := &logBuffer{}
	_, err := loadCertificates(t.Context(), m.settings(0), debugLog(out))
	require.NoError(t, err, "the certificate is served all the same")
	lines := out.lines(t)
	assert.Equal(t, logCertificateLoaded, lines[0]["msg"])
	if want == "" {
		assert.Len(t, lines, 1, out.String())
		return
	}
	require.Len(t, lines, 2, out.String())
	assert.Equal(t, "WARN", lines[1]["level"])
	assert.Equal(t, want, lines[1]["msg"])
	assert.Equal(t, subject, lines[1]["certificate"])
	assert.Equal(t, about.cert.NotBefore.UTC().Format(time.RFC3339), lines[1]["valid_from"])
	assert.Equal(t, about.expiresInLog, lines[1]["expires"])
}

// Without a renewal, the log has a warning each day from 14 days before the
// expiry, another once the certificate has expired, and one each day after
// that. A new certificate ends them. The test runs on synctest's clock.
func TestCertificatesWatchWarnsOfExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const day = 24 * time.Hour
		start := time.Now()
		first := newPairValid(t, "first", start, start.Add(90*day))
		m := newMount(t, first.certPEM, first.keyPEM)
		out := &logBuffer{}
		c, err := loadCertificates(t.Context(), m.settings(time.Hour), debugLog(out))
		require.NoError(t, err)
		stop := c.background(t.Context())
		defer stop()
		// at waits until after has passed since start, and for the read of the
		// files at that time.
		at := func(after time.Duration) {
			time.Sleep(time.Until(start.Add(after + time.Minute)))
			synctest.Wait()
		}

		at(76 * day)
		assert.Empty(t, out.withMessage(t, logCertificateExpiresSoon), "14 days are left")
		at(76*day + time.Hour)
		assert.Len(t, out.withMessage(t, logCertificateExpiresSoon), 1)
		at(77 * day)
		assert.Len(t, out.withMessage(t, logCertificateExpiresSoon), 1, "a day hasn't passed")
		at(77*day + time.Hour)
		assert.Len(t, out.withMessage(t, logCertificateExpiresSoon), 2)

		at(90 * day)
		assert.Len(t, out.withMessage(t, logCertificateExpiresSoon), 14)
		assert.Empty(t, out.withMessage(t, logCertificateExpired))
		at(90*day + time.Hour)
		assert.Len(t, out.withMessage(t, logCertificateExpired), 1, "at the next read, and not a day after the last warning")
		at(92*day + time.Hour)
		assert.Len(t, out.withMessage(t, logCertificateExpired), 3)

		second := newPairValid(t, "second", time.Now(), time.Now().Add(90*day))
		m.put(t, second.certPEM, second.keyPEM, 0o600)
		at(120 * day)
		assert.Equal(t, second.cert.SerialNumber, serial(t, c))
		assert.Len(t, out.withMessage(t, logCertificateExpired), 3, "the new certificate ends the warnings")
		assert.Len(t, out.withMessage(t, logCertificateExpiresSoon), 14)

		// Another certificate with the same problem gets its own warning.
		third := newPairValid(t, "third", start, time.Now().Add(-time.Hour))
		m.put(t, third.certPEM, third.keyPEM, 0o600)
		at(120*day + time.Hour)
		fourth := newPairValid(t, "fourth", start, time.Now().Add(-time.Hour))
		m.put(t, fourth.certPEM, fourth.keyPEM, 0o600)
		at(120*day + 2*time.Hour)
		expired := out.withMessage(t, logCertificateExpired)
		require.Len(t, expired, 5)
		assert.Equal(t, "CN=third", expired[3]["certificate"])
		assert.Equal(t, "CN=fourth", expired[4]["certificate"])
	})
}
