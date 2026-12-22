package crypto_test

import (
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/crypto"
)

// These are contract tests of golang-jwt. They check the behavior that this
// package relies on, and each names the code that relies on it. They call the
// library directly, so a failure after an update shows what the library does
// differently. When one fails, read the named code before you change the test:
// the update may alter which tokens are refused, or the error code of a
// refusal.
//
// token_refusals_test.go checks the outcome: which tokens VerifyJWT and the
// provider refuse, and with which code.

// signWith and VerifyJWT look the signing method up by the token's
// algorithm, and VerifyJWT doesn't check that there is one. Each method
// accepts the public key type that algorithmsOf gives the algorithm to.
func TestLibraryKnowsEveryAlgorithm(t *testing.T) {
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	rsaKey := newRSAKey(t, 2048)
	type pair struct{ private, public any }
	ofEC := func(c elliptic.Curve) pair {
		key := newECKey(t, c)
		return pair{key, &key.PublicKey}
	}
	ofRSA := pair{rsaKey, &rsaKey.PublicKey}
	keys := map[string]pair{
		"EdDSA": {ed, ed.Public()},
		"ES256": ofEC(elliptic.P256()), "ES384": ofEC(elliptic.P384()), "ES512": ofEC(elliptic.P521()),
		"RS256": ofRSA, "RS384": ofRSA, "RS512": ofRSA, "PS256": ofRSA, "PS384": ofRSA, "PS512": ofRSA,
	}
	require.Len(t, keys, len(crypto.AsymmetricAlgs))
	for _, alg := range crypto.AsymmetricAlgs {
		method := jwt.GetSigningMethod(alg)
		require.NotNil(t, method, alg)
		assert.Equal(t, alg, method.Alg())
		signature, err := method.Sign("header.claims", keys[alg].private)
		require.NoError(t, err, alg)
		assert.NoError(t, method.Verify("header.claims", signature, keys[alg].public), alg)
		assert.Error(t, method.Verify("header.other", signature, keys[alg].public), alg)
	}
	assert.Equal(t, "HS256", jwt.SigningMethodHS256.Alg())
	assert.Nil(t, jwt.GetSigningMethod("XYZ"), "signWith refuses an algorithm that has no method")
}

// VerifyJWT tries every key that may have signed a token. For a key that the
// method can't use, or that doesn't fit the signature, the method has to
// return an error without panicking.
func TestLibraryRefusesAKeyThatDoesNotFit(t *testing.T) {
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	p256, rsaKey := newECKey(t, elliptic.P256()), newRSAKey(t, 2048)
	public := map[string]any{
		"an Ed25519 key": ed.Public(), "a P-256 key": &p256.PublicKey, "a P-384 key": &newECKey(t, elliptic.P384()).PublicKey,
		"an RSA key": &rsaKey.PublicKey, "bytes": []byte("a secret"), "nil": nil,
	}
	for _, alg := range crypto.AsymmetricAlgs {
		for name, key := range public {
			for _, signature := range [][]byte{nil, {}, []byte("signature"), make([]byte, 64), make([]byte, 256)} {
				assert.NotPanics(t, func() {
					assert.Error(t, jwt.GetSigningMethod(alg).Verify("header.claims", signature, key), "%s with %s", alg, name)
				}, "%s with %s", alg, name)
			}
		}
	}
	// The JWS form of an ECDSA signature is r and s, 32 bytes each for
	// P-256, and not the ASN.1 form of crypto/ecdsa.
	signature, err := jwt.SigningMethodES256.Sign("header.claims", p256)
	require.NoError(t, err)
	assert.Len(t, signature, 64)
}

// signWith builds a token from SigningString and appends the signature
// itself, and parse reads the segments itself: the string is the header and
// the claims as base64url without padding.
func TestLibraryWritesTheSigningString(t *testing.T) {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "user-1", "note": "<é>"})
	token.Header["kid"] = "1"
	signingString, err := token.SigningString()
	require.NoError(t, err)
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"1","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{"sub": "user-1", "note": "<é>"})
	require.NoError(t, err)
	assert.Equal(t, header+"."+base64.RawURLEncoding.EncodeToString(claims), signingString)
}

// payload writes the dates of a token as NumericDate and its audience as
// text in a map. Both depend on variables of the library that any package
// of the program can change.
func TestLibraryWritesDatesAndAudiences(t *testing.T) {
	at := time.Unix(1_900_000_000, 999_999_999)
	written, err := json.Marshal(jwt.MapClaims{"exp": jwt.NewNumericDate(at), "aud": "api"})
	require.NoError(t, err)
	assert.Equal(t, `{"aud":"api","exp":1900000000}`, string(written), "whole seconds, rounded down, and text")

	// This is why payload builds a map instead of using RegisteredClaims.
	written, err = json.Marshal(jwt.RegisteredClaims{Audience: jwt.ClaimStrings{"api"}})
	require.NoError(t, err)
	assert.Equal(t, `{"aud":["api"]}`, string(written))
}

// claimForms are the two forms the claims of a token are checked in:
// VerifyJWT decodes them into a map, and an internal token into wireClaims,
// which embeds RegisteredClaims.
var claimForms = map[string]func(string) (jwt.Claims, error){
	"a map": func(payload string) (jwt.Claims, error) {
		c := jwt.MapClaims{}
		return c, json.Unmarshal([]byte(payload), &c)
	},
	"RegisteredClaims": func(payload string) (jwt.Claims, error) {
		c := &jwt.RegisteredClaims{}
		return c, json.Unmarshal([]byte(payload), c)
	},
}

// checkClaims turns the validator's error into an error code by the errors
// it wraps, in the order of sentinels below. The two forms differ in a claim
// of the wrong type: a map gives it to the validator, whose error wraps none
// of the sentinels, and RegisteredClaims doesn't decode.
func TestLibraryNamesTheClaimThatFailed(t *testing.T) {
	sentinels := []error{
		jwt.ErrTokenExpired, jwt.ErrTokenNotValidYet, jwt.ErrTokenInvalidIssuer,
		jwt.ErrTokenInvalidAudience, jwt.ErrTokenRequiredClaimMissing,
	}
	now := time.Unix(1_900_000_000, 0)
	validator := jwt.NewValidator(
		jwt.WithExpirationRequired(), jwt.WithIssuer("issuer"), jwt.WithAudience("api", "admin"),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	const valid = `"iss":"issuer","aud":"api"`
	for _, tc := range []struct {
		name, payload string
		want          []error // every sentinel that the error wraps; nil for an accepted token
		wrongType     bool
	}{
		{"valid", `{` + valid + `,"exp":1900000001}`, nil, false},
		{"one of the audiences", `{"iss":"issuer","aud":["other","admin"],"exp":1900000001}`, nil, false},
		{"exp with a fraction", `{` + valid + `,"exp":1900000001.5}`, nil, false},
		{"exp now", `{` + valid + `,"exp":1900000000}`, []error{jwt.ErrTokenExpired}, false},
		{"exp of 0", `{` + valid + `,"exp":0}`, []error{jwt.ErrTokenExpired}, false},
		{"no exp", `{` + valid + `}`, []error{jwt.ErrTokenRequiredClaimMissing}, false},
		{"nbf now", `{` + valid + `,"exp":1900000001,"nbf":1900000000}`, nil, false},
		{"nbf ahead", `{` + valid + `,"exp":1900000009,"nbf":1900000001}`, []error{jwt.ErrTokenNotValidYet}, false},
		{"another issuer", `{"iss":"other","aud":"api","exp":1900000001}`, []error{jwt.ErrTokenInvalidIssuer}, false},
		{"no issuer", `{"aud":"api","exp":1900000001}`, []error{jwt.ErrTokenRequiredClaimMissing}, false},
		{"another audience", `{"iss":"issuer","aud":"other","exp":1900000001}`, []error{jwt.ErrTokenInvalidAudience}, false},
		{"no audience", `{"iss":"issuer","exp":1900000001}`, []error{jwt.ErrTokenRequiredClaimMissing}, false},
		{"an empty audience", `{"iss":"issuer","aud":"","exp":1900000001}`, []error{jwt.ErrTokenRequiredClaimMissing}, false},
		{"an empty list of audiences", `{"iss":"issuer","aud":[],"exp":1900000001}`, []error{jwt.ErrTokenRequiredClaimMissing}, false},
		{"a null audience", `{"iss":"issuer","aud":null,"exp":1900000001}`, []error{jwt.ErrTokenRequiredClaimMissing}, false},
		{"several at once", `{"iss":"other","aud":"other","exp":0,"nbf":1900000001}`,
			[]error{jwt.ErrTokenExpired, jwt.ErrTokenNotValidYet, jwt.ErrTokenInvalidIssuer, jwt.ErrTokenInvalidAudience}, false},
		{"exp that is text", `{` + valid + `,"exp":"soon"}`, nil, true},
		{"nbf that is text", `{` + valid + `,"exp":1900000001,"nbf":"now"}`, nil, true},
		{"an audience that is a number", `{"iss":"issuer","aud":42,"exp":1900000001}`, nil, true},
		{"a list with a number", `{"iss":"issuer","aud":["api",42],"exp":1900000001}`, nil, true},
		{"an issuer that is a number", `{"iss":42,"aud":"api","exp":1900000001}`, nil, true},
	} {
		for form, decode := range claimForms {
			claims, err := decode(tc.payload)
			if tc.wrongType && form == "RegisteredClaims" {
				assert.Error(t, err, "%s: decoding into %s", tc.name, form)
				continue
			}
			require.NoError(t, err, "%s: decoding into %s", tc.name, form)
			err = validator.Validate(claims)
			var got []error
			for _, sentinel := range sentinels {
				if errors.Is(err, sentinel) {
					got = append(got, sentinel)
				}
			}
			assert.Equal(t, tc.want, got, "%s, in %s: %v", tc.name, form, err)
			assert.Equal(t, tc.want == nil && !tc.wrongType, err == nil, "%s, in %s: %v", tc.name, form, err)
		}
	}

	// A number in quotes is a date to RegisteredClaims only. VerifyJWT
	// refuses such a token. An internal token with one would pass, and only
	// Behemoth signs those.
	quoted := `{` + valid + `,"exp":"1900000001"}`
	claims, err := claimForms["a map"](quoted)
	require.NoError(t, err)
	assert.ErrorIs(t, validator.Validate(claims), jwt.ErrInvalidType)
	claims, err = claimForms["RegisteredClaims"](quoted)
	require.NoError(t, err)
	assert.NoError(t, validator.Validate(claims))
}

// verifiedOf and claimsOf leave a date at its zero value when the library
// returns none, so that an application can tell a claim the token lacks. A
// claim of 0 is a date, 1970.
func TestLibraryTellsNoDateFromTheEpoch(t *testing.T) {
	for form, decode := range claimForms {
		absent, err := decode(`{}`)
		require.NoError(t, err)
		zero, err := decode(`{"exp":0,"iat":0,"nbf":0}`)
		require.NoError(t, err)
		for name, get := range map[string]func(jwt.Claims) (*jwt.NumericDate, error){
			"exp": jwt.Claims.GetExpirationTime, "iat": jwt.Claims.GetIssuedAt, "nbf": jwt.Claims.GetNotBefore,
		} {
			date, err := get(absent)
			assert.NoError(t, err, "no %s, in %s", name, form)
			assert.Nil(t, date, "no %s, in %s", name, form)
			date, err = get(zero)
			assert.NoError(t, err, "%s of 0, in %s", name, form)
			if assert.NotNil(t, date, "%s of 0, in %s", name, form) {
				assert.Zero(t, date.Unix(), "%s of 0, in %s", name, form)
			}
		}
	}
}
