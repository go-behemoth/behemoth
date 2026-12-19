package webhook_test

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The vector of TestWebhookSign in the Go library of the Standard Webhooks
// project.
const (
	vectorSecret    = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	vectorID        = "msg_p5jXN8AQM9LWM0D4loKWxJek"
	vectorBody      = `{"test": 2432232314}`
	vectorSignature = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
)

var vectorTime = time.Unix(1614265330, 0)

// secretOf returns a valid secret whose key is 32 times b.
func secretOf(b byte) string { return secretOfLen(b, 32) }

func secretOfLen(b byte, n int) string {
	return webhook.SecretPrefix + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, n))
}

func keyOf(t *testing.T, secret string) []byte {
	t.Helper()
	key, err := webhook.ParseSecret(secret)
	require.NoError(t, err)
	return key
}

func headers(id, timestamp, signature string) http.Header {
	h := http.Header{}
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", timestamp)
	h.Set("webhook-signature", signature)
	return h
}

func TestSignMatchesTheReferenceLibrary(t *testing.T) {
	got := webhook.Sign(vectorID, vectorTime, []byte(vectorBody), keyOf(t, vectorSecret))
	assert.Equal(t, vectorSignature, got)
	assert.NoError(t, webhook.Verify(headers(vectorID, "1614265330", vectorSignature), []byte(vectorBody), vectorTime, vectorSecret))
}

// Sign makes one signature under each key, in order, separated by a space.
func TestSignUnderSeveralKeys(t *testing.T) {
	other := webhook.Sign(vectorID, vectorTime, []byte(vectorBody), keyOf(t, secretOf(1)))
	both := webhook.Sign(vectorID, vectorTime, []byte(vectorBody), keyOf(t, secretOf(1)), keyOf(t, vectorSecret))
	assert.Equal(t, other+" "+vectorSignature, both)
}

func TestParseSecretReturnsTheKey(t *testing.T) {
	for _, n := range []int{24, 32, 64} {
		assert.Equal(t, bytes.Repeat([]byte{7}, n), keyOf(t, secretOfLen(7, n)))
	}
}

// A secret in another form is a configuration error that doesn't quote it.
func TestParseSecretRefusesAnotherForm(t *testing.T) {
	valid := secretOf(0xfb) // its base64 holds + and /, and padding
	encoded := strings.TrimPrefix(valid, "whsec_")
	require.Contains(t, encoded, "/")
	require.Contains(t, encoded, "=")
	cases := map[string]struct{ secret, want string }{
		"empty":                    {"", "does not start with whsec_"},
		"no prefix":                {encoded, "does not start with whsec_"},
		"nothing after the prefix": {"whsec_", "holds 0 bytes"},
		"one byte too few":         {secretOfLen(7, 23), "holds 23 bytes: it needs 24 to 64"},
		"one byte too many":        {secretOfLen(7, 65), "holds 65 bytes: it needs 24 to 64"},
		"no padding":               {strings.TrimRight(valid, "="), "not standard base64"},
		"base64url":                {"whsec_" + strings.NewReplacer("+", "-", "/", "_").Replace(encoded), "not standard base64"},
		"a second spelling":        {"whsec_" + strings.Repeat("A", 42) + "B=", "not standard base64"},
		"a line break at the end":  {valid + "\n", "line break"},
		"a line break inside":      {"whsec_" + encoded[:8] + "\r\n" + encoded[8:], "line break"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			key, err := webhook.ParseSecret(c.secret)
			require.Error(t, err)
			assert.Nil(t, key)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
			assert.Contains(t, err.Error(), c.want)
			if len(c.secret) > len("whsec_") {
				assert.NotContains(t, err.Error(), strings.TrimPrefix(c.secret, "whsec_")[:6])
			}
		})
	}
}

// An id is msg_ and 128 bits in base64url, and no two are the same.
func TestNewID(t *testing.T) {
	form := regexp.MustCompile(`^msg_[A-Za-z0-9_-]{22}$`)
	seen := map[string]bool{}
	for range 1000 {
		id := webhook.NewID()
		require.Regexp(t, form, id)
		require.False(t, seen[id])
		seen[id] = true
	}
}

// One matching signature under one secret is enough, so the sender and the
// receiver can change to a new secret at different times.
func TestVerifyDuringARotation(t *testing.T) {
	body := []byte(vectorBody)
	signed := func(secrets ...string) http.Header {
		var keys [][]byte
		for _, s := range secrets {
			keys = append(keys, keyOf(t, s))
		}
		return headers(vectorID, "1614265330", webhook.Sign(vectorID, vectorTime, body, keys...))
	}
	oldSecret, newSecret := secretOf(1), secretOf(2)

	assert.NoError(t, webhook.Verify(signed(oldSecret, newSecret), body, vectorTime, oldSecret))
	assert.NoError(t, webhook.Verify(signed(oldSecret, newSecret), body, vectorTime, newSecret))
	assert.NoError(t, webhook.Verify(signed(oldSecret), body, vectorTime, newSecret, oldSecret))
	assert.ErrorIs(t, webhook.Verify(signed(oldSecret), body, vectorTime, newSecret), webhook.ErrSignature)
}

// Signatures of other versions and malformed ones are skipped.
func TestVerifySkipsOtherSignatures(t *testing.T) {
	for _, signature := range []string{
		"v2a,abc " + vectorSignature,
		"v1, " + vectorSignature,
		",,, v1,not,base64  " + vectorSignature,
	} {
		assert.NoError(t, webhook.Verify(headers(vectorID, "1614265330", signature), []byte(vectorBody), vectorTime, vectorSecret), signature)
	}
}

func TestVerifyRefusesAChangedRequest(t *testing.T) {
	cases := map[string]struct {
		header http.Header
		body   string
	}{
		"another body":      {headers(vectorID, "1614265330", vectorSignature), `{"test": 2432232315}`},
		"another id":        {headers("msg_other", "1614265330", vectorSignature), vectorBody},
		"another time":      {headers(vectorID, "1614265331", vectorSignature), vectorBody},
		"another version":   {headers(vectorID, "1614265330", "v2"+vectorSignature[2:]), vectorBody},
		"a signature cut":   {headers(vectorID, "1614265330", vectorSignature[:20]), vectorBody},
		"a signature added": {headers(vectorID, "1614265330", vectorSignature+",x"), vectorBody},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, webhook.Verify(c.header, []byte(c.body), vectorTime, vectorSecret), webhook.ErrSignature)
		})
	}
}

func TestVerifyRefusesMissingOrMalformedHeaders(t *testing.T) {
	cases := map[string]http.Header{
		"none":                    {},
		"no id":                   headers("", "1614265330", vectorSignature),
		"no timestamp":            headers(vectorID, "", vectorSignature),
		"no signature":            headers(vectorID, "1614265330", ""),
		"a timestamp with a dot":  headers(vectorID, "1614265330.5", vectorSignature),
		"a timestamp as a date":   headers(vectorID, "2021-02-25T15:02:10Z", vectorSignature),
		"a timestamp too large":   headers(vectorID, "99999999999999999999", vectorSignature),
		"an id that holds a dot.": headers("msg_a.b", "1614265330", vectorSignature),
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, webhook.Verify(h, []byte(vectorBody), vectorTime, vectorSecret), webhook.ErrHeaders)
		})
	}
}

// A signed body that holds ".<timestamp>.<another body>" can't be split there
// into a request of its own, although the signed text is the same.
func TestVerifyRefusesAnotherSplitOfTheSignedText(t *testing.T) {
	key := keyOf(t, vectorSecret)
	body := `{"note":"x.1614265330.{}"}`
	signature := webhook.Sign("msg_a", vectorTime, []byte(body), key)
	split := headers(`msg_a.1614265330.{"note":"x`, "1614265330", signature)
	assert.Equal(t, signature, webhook.Sign(split.Get("webhook-id"), vectorTime, []byte(`{}"}`), key), "the signed text is the same")
	assert.ErrorIs(t, webhook.Verify(split, []byte(`{}"}`), vectorTime, vectorSecret), webhook.ErrHeaders)
}

// The tolerance is 5 minutes in both directions, and includes its ends.
func TestVerifyTolerance(t *testing.T) {
	h := headers(vectorID, "1614265330", vectorSignature)
	verify := func(now time.Time) error {
		return webhook.Verify(h, []byte(vectorBody), now, vectorSecret)
	}
	assert.Equal(t, 5*time.Minute, webhook.Tolerance)
	assert.NoError(t, verify(vectorTime.Add(5*time.Minute)))
	assert.NoError(t, verify(vectorTime.Add(-5*time.Minute)))
	assert.ErrorIs(t, verify(vectorTime.Add(5*time.Minute+time.Nanosecond)), webhook.ErrTimestamp)
	assert.ErrorIs(t, verify(vectorTime.Add(-5*time.Minute-time.Nanosecond)), webhook.ErrTimestamp)

	// The ends of the range don't wrap around to a time near now.
	for _, timestamp := range []string{"9223372036854775807", "-9223372036854775808"} {
		err := webhook.Verify(headers(vectorID, timestamp, vectorSignature), []byte(vectorBody), vectorTime, vectorSecret)
		assert.ErrorIs(t, err, webhook.ErrTimestamp)
	}
}

// A receiver without a usable secret gets a configuration error, which it can
// tell from the error of a refused request.
func TestVerifyNeedsAUsableSecret(t *testing.T) {
	h := headers(vectorID, "1614265330", vectorSignature)
	err := webhook.Verify(h, []byte(vectorBody), vectorTime)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))

	err = webhook.Verify(h, []byte(vectorBody), vectorTime, vectorSecret, "s3cret-in-another-form")
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorContains(t, err, "secret 2")
	assert.NotContains(t, err.Error(), "s3cret")
}
