package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/telemetry"
)

// defaultTLSInterval is how often the files of server.tls are read again when
// its interval is 0. It is the default of the secrets section's directory,
// which a platform mounts the same way.
const defaultTLSInterval = 30 * time.Second

// The settings of the warnings about a certificate's validity.
const (
	// maxExpiryNotice caps how long before its expiry a certificate gets a
	// warning (expiryNotice).
	maxExpiryNotice = 14 * 24 * time.Hour
	// warnAgainAfter is how often a warning that still holds is logged.
	warnAgainAfter = 24 * time.Hour
)

// The messages of the log lines about the certificate.
const (
	logCertificateLoaded      = "certificate loaded"
	logCertificateFailed      = "certificate reload failed"
	logCertificateExpired     = "the certificate has expired"
	logCertificateNotValidYet = "the certificate isn't valid yet"
	logCertificateExpiresSoon = "the certificate expires soon"
)

// certificates holds the certificate that the server presents, and serves the
// pair of its files again when their content changes. loadCertificates makes
// one.
type certificates struct {
	settings TLS
	logger   telemetry.Logger
	served   atomic.Pointer[tls.Certificate]

	// The content of the files of the served pair, which a reload compares
	// with. After loadCertificates, only the watch uses them and the fields
	// below.
	certPEM, keyPEM []byte

	// chain is the served certificate and the intermediate certificates that
	// follow it in its file.
	chain []*x509.Certificate
	// warned is the message of the last warning about chain, and warnedAt
	// when it was logged. warned is empty when chain got none.
	warned   string
	warnedAt time.Time
}

// loadCertificates reads the files of settings, and returns the holder that
// serves their pair. It fails when a file can't be read, when the key file
// lets other users read it, and when the two don't make a certificate and its
// key. logger receives the certificate's expiry, at Info, and a warning when
// the certificate isn't valid now or expires soon (warnOfExpiry).
func loadCertificates(ctx context.Context, settings TLS, logger telemetry.Logger) (*certificates, error) {
	c := &certificates{settings: settings, logger: logger}
	certPEM, keyPEM, err := c.read(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.use(ctx, certPEM, keyPEM); err != nil {
		return nil, err
	}
	c.warnOfExpiry(ctx, time.Now())
	return c, nil
}

// config returns the TLS settings of the server: the served certificate, and
// TLS 1.2 at least.
func (c *certificates) config() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: c.get,
	}
}

// get returns the served certificate, whatever the client asks for.
func (c *certificates) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return c.served.Load(), nil
}

// background runs watch in a goroutine until ctx ends or stop is called. stop
// ends the watch and waits for it.
func (c *certificates) background(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.watch(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// watch reads the files at the interval of the settings (TLS.interval) until
// ctx ends, and serves their pair when their content changed. A pair that
// can't be read or used is logged at Warn, and tried again at the next
// interval, while the served pair stays. Each time, it also checks whether
// the served certificate is still valid (warnOfExpiry): the files of a
// certificate that nothing renews don't change. watch blocks, as
// crypto.PollingWatcher.Watch does.
func (c *certificates) watch(ctx context.Context) {
	ticker := time.NewTicker(c.settings.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.reload(ctx); err != nil {
				c.logger.Warn(ctx, logCertificateFailed, behemoth.M{telemetry.FieldError: err.Error()})
			}
			c.warnOfExpiry(ctx, time.Now())
		}
	}
}

// reload reads the files, and serves their pair when it isn't the served one.
func (c *certificates) reload(ctx context.Context) error {
	certPEM, keyPEM, err := c.read(ctx)
	if err != nil {
		return err
	}
	if bytes.Equal(certPEM, c.certPEM) && bytes.Equal(keyPEM, c.keyPEM) {
		return nil
	}
	return c.use(ctx, certPEM, keyPEM)
}

// read returns the content of the two files. The key file follows the rule of
// the secret files (secretsource.File): one that other users can read is
// refused, and so is an empty one.
func (c *certificates) read(ctx context.Context) (certPEM, keyPEM []byte, err error) {
	certPEM, err = os.ReadFile(c.settings.CertFile)
	if err != nil {
		return nil, nil, at("server.tls.cert_file", err)
	}
	key, _, err := secretsource.File{Path: c.settings.KeyFile}.Load(ctx)
	if err != nil {
		return nil, nil, at("server.tls.key_file", err)
	}
	return certPEM, []byte(key[1]), nil
}

// use serves the pair in certPEM and keyPEM, and logs its expiry.
func (c *certificates) use(ctx context.Context, certPEM, keyPEM []byte) error {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return &config.Error{Path: "server.tls", Err: fmt.Errorf("the files don't hold a certificate and its private key: %w", err)}
	}
	c.served.Store(&pair)
	c.certPEM, c.keyPEM = certPEM, keyPEM
	// X509KeyPair parses the leaf since Go 1.23, and no other certificate. A
	// client may not need one that can't be parsed, so the pair is served.
	c.chain, c.warned = []*x509.Certificate{pair.Leaf}, ""
	for _, der := range pair.Certificate[1:] {
		if cert, err := x509.ParseCertificate(der); err == nil {
			c.chain = append(c.chain, cert)
		}
	}
	c.logger.Info(ctx, logCertificateLoaded, behemoth.M{"expires": pair.Leaf.NotAfter.UTC().Format(time.RFC3339)})
	return nil
}

// warnOfExpiry logs a warning when a certificate of the served chain has
// expired, isn't valid yet, or expires soon (expiryNotice). The server goes
// on serving the chain, since some clients, such as a kubelet's probe, don't
// verify it. The warning is logged when it starts to hold or changes, and
// then once a day (warnAgainAfter) while it holds.
func (c *certificates) warnOfExpiry(ctx context.Context, now time.Time) {
	message, cert := expiryProblem(c.chain, now)
	if message == c.warned && now.Sub(c.warnedAt) < warnAgainAfter {
		return
	}
	c.warned, c.warnedAt = message, now
	if message == "" {
		return
	}
	c.logger.Warn(ctx, message, behemoth.M{
		"certificate": certificateName(cert),
		"valid_from":  cert.NotBefore.UTC().Format(time.RFC3339),
		"expires":     cert.NotAfter.UTC().Format(time.RFC3339),
	})
}

// expiryProblem returns the message of the warning that chain gets at now,
// and the certificate it is about, or an empty message. A certificate that
// clients refuse now comes before one that expires soon.
func expiryProblem(chain []*x509.Certificate, now time.Time) (message string, about *x509.Certificate) {
	for _, cert := range chain {
		switch {
		case now.After(cert.NotAfter):
			return logCertificateExpired, cert
		case now.Before(cert.NotBefore):
			return logCertificateNotValidYet, cert
		case message == "" && cert.NotAfter.Sub(now) < expiryNotice(cert):
			message, about = logCertificateExpiresSoon, cert
		}
	}
	return message, about
}

// expiryNotice returns how long before the expiry of cert its warning
// starts: a sixth of its lifetime, and maxExpiryNotice at most. cert-manager
// renews a certificate when a third of its lifetime is left, by default, so
// one that is renewed on time gets no warning.
func expiryNotice(cert *x509.Certificate) time.Duration {
	return min(cert.NotAfter.Sub(cert.NotBefore)/6, maxExpiryNotice)
}

// certificateName returns the subject of cert, or its DNS names when it has
// none, as the certificates of some authorities don't.
func certificateName(cert *x509.Certificate) string {
	if subject := cert.Subject.String(); subject != "" {
		return subject
	}
	return strings.Join(cert.DNSNames, ", ")
}
