// Package webhook signs the requests Behemoth posts to another service, and
// checks them on the receiving side. The signature follows version 1.0.0 of
// the Standard Webhooks specification, with its symmetric v1 signatures
// (HMAC-SHA256), so a receiver in another language can check a request with
// one of that project's libraries.
//
//   - Poster posts a JSON body to one URL, signed under every version of a
//     secret that a crypto.SecretSource holds. Its Send method makes one
//     attempt for a message id, for a program that retries or reads the
//     answer.
//   - Verify checks a request, for a receiver written in Go.
//   - ParseSecret, NewID and Sign are the steps of signing, for a program
//     that sends its requests another way.
//
// The receiver holds the same secret, so it must not be the master secret or
// a key derived from it.
//
// Poster calls the receiver through a client of package outbound.
//
// Not built: the specification's asymmetric v2a signatures, with which a
// receiver would hold a public key only.
package webhook

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/errs"
)

// The headers of a signed request.
const (
	// HeaderID holds the message's id, which is the same for every attempt
	// to deliver the message. A receiver that keeps the ids it has seen can
	// drop a repeated one.
	HeaderID = "webhook-id"
	// HeaderTimestamp holds the time of the attempt, in seconds since the
	// Unix epoch.
	HeaderTimestamp = "webhook-timestamp"
	// HeaderSignature holds the signatures, separated by spaces.
	HeaderSignature = "webhook-signature"
)

// SecretPrefix is what every secret starts with. The standard base64 of the
// key follows it.
const SecretPrefix = "whsec_"

// The bounds of a secret's key, in bytes.
const (
	MinKeyBytes = 24
	MaxKeyBytes = 64
)

// Tolerance is how far a request's timestamp may be from the receiver's
// clock, in either direction, for Verify to accept it.
const Tolerance = 5 * time.Minute

// The errors of a request that Verify refuses.
var (
	// ErrHeaders is the error of a request whose id, timestamp or signature
	// header is missing or malformed.
	ErrHeaders = errors.New("webhook: a signature header is missing or malformed")
	// ErrTimestamp is the error of a request whose timestamp is further from
	// the receiver's clock than Tolerance. Either an old request was sent
	// again, or the two clocks disagree.
	ErrTimestamp = errors.New("webhook: the timestamp is outside the tolerance")
	// ErrSignature is the error of a request that no given secret signed, or
	// that was changed after it was signed.
	ErrSignature = errors.New("webhook: no signature matches")
)

const (
	signatureVersion = "v1," // starts each symmetric signature
	idPrefix         = "msg_"
	idBytes          = 16
)

// ParseSecret returns the key that secret holds: SecretPrefix, then the
// standard base64, with padding, of MinKeyBytes to MaxKeyBytes random bytes.
// Anything else is a configuration error, which never quotes the secret.
func ParseSecret(secret string) ([]byte, error) {
	const op = "webhook.ParseSecret"
	encoded, ok := strings.CutPrefix(secret, SecretPrefix)
	if !ok {
		return nil, errs.NewConfigurationError(op, "the secret does not start with "+SecretPrefix, nil)
	}
	// The decoder skips line breaks, and another library may not.
	if strings.ContainsAny(encoded, "\r\n") {
		return nil, errs.NewConfigurationError(op, "the secret holds a line break", nil)
	}
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, errs.NewConfigurationError(op, "the secret is not standard base64 after "+SecretPrefix, nil)
	}
	if len(key) < MinKeyBytes || len(key) > MaxKeyBytes {
		return nil, errs.NewConfigurationError(op,
			fmt.Sprintf("the secret holds %d bytes: it needs %d to %d", len(key), MinKeyBytes, MaxKeyBytes), nil)
	}
	return key, nil
}

// NewID returns a new message id: msg_ and 128 random bits in base64url. It
// holds no dot, since a dot separates the parts of what Sign signs.
func NewID() string {
	b := make([]byte, idBytes)
	_, _ = rand.Read(b) // never fails: it ends the program instead
	return idPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// validID reports whether id can name a message: it isn't empty and holds no
// dot. With a dot in the id, the same signed text could be split into another
// id, timestamp and body.
func validID(id string) bool { return id != "" && !strings.Contains(id, ".") }

// Sign returns the value of HeaderSignature for a message: one signature
// under each key, in the order of keys. The time of the attempt, at, is signed
// in whole seconds, as HeaderTimestamp holds it. The request has to carry body
// byte for byte.
func Sign(id string, at time.Time, body []byte, keys ...[]byte) string {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	signatures := make([]string, len(keys))
	for i, key := range keys {
		signatures[i] = sign(key, id, timestamp, body)
	}
	return strings.Join(signatures, " ")
}

// sign returns one v1 signature.
func sign(key []byte, id, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	return signatureVersion + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Verify checks the request that arrived with header and body. The body is
// the bytes as they arrived, before any decoding. Verify returns nil when one
// of the request's signatures was made with one of secrets, and the timestamp
// is within Tolerance of now. Otherwise the error is ErrHeaders, ErrTimestamp
// or ErrSignature, and the receiver should answer with a 4xx status and ignore
// the body.
//
// Each secret is in the form ParseSecret takes. A receiver gives two while
// the secret is being rotated. A secret in another form, or none at all, is a
// configuration error.
//
// Verify keeps no ids, so it accepts the same request again within
// Tolerance. A receiver that has to refuse that keeps the value of HeaderID
// of each request it accepts, for twice Tolerance.
func Verify(header http.Header, body []byte, now time.Time, secrets ...string) error {
	if len(secrets) == 0 {
		return errs.NewConfigurationError("webhook.Verify", "no secret to check the request with", nil)
	}
	keys := make([][]byte, len(secrets))
	for i, secret := range secrets {
		key, err := ParseSecret(secret)
		if err != nil {
			return fmt.Errorf("webhook.Verify: secret %d: %w", i+1, err)
		}
		keys[i] = key
	}

	id, timestamp, signatures := header.Get(HeaderID), header.Get(HeaderTimestamp), header.Get(HeaderSignature)
	if !validID(id) || signatures == "" {
		return ErrHeaders
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return ErrHeaders
	}
	at := time.Unix(seconds, 0)
	if at.Before(now.Add(-Tolerance)) || at.After(now.Add(Tolerance)) {
		return ErrTimestamp
	}

	given := strings.Split(signatures, " ")
	for _, key := range keys {
		want := []byte(sign(key, id, timestamp, body))
		for _, signature := range given {
			if hmac.Equal([]byte(signature), want) {
				return nil
			}
		}
	}
	return ErrSignature
}
