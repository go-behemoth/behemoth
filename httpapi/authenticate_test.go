package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/identity"
)

// recordingAuthenticator keeps the credential it was given.
type recordingAuthenticator struct{ got *core.Credential }

func (a *recordingAuthenticator) Authenticate(_ context.Context, cred *core.Credential, peer identity.Peer) (identity.Caller, core.AuthOutcome) {
	a.got = cred
	return identity.Anonymous(peer), core.AuthOutcome{}
}

// A bearer value in the form of a service key is presented as one under every
// delivery, before a session cookie. Any other credential is read where the
// delivery says.
func TestAuthenticateRequestsReadsTheCredential(t *testing.T) {
	key := core.ServiceKeyPrefix + strings.Repeat("a", 64)
	service := core.Credential{Kind: core.CredentialService, Value: key}
	session := func(token string) core.Credential {
		return core.Credential{Kind: core.CredentialSession, Value: token}
	}
	type want map[TokenDelivery]core.Credential // a missing delivery reads no credential
	for name, tc := range map[string]struct {
		bearer, cookie string
		want           want
	}{
		"a service key": {key, "", want{
			DeliveryCookie: service, DeliveryHeader: service, DeliveryBody: service, DeliveryBoth: service,
		}},
		"a service key next to a cookie": {key, "from-cookie", want{
			DeliveryCookie: service, DeliveryHeader: service, DeliveryBody: service, DeliveryBoth: service,
		}},
		"a session token next to a cookie": {"from-header", "from-cookie", want{
			DeliveryCookie: session("from-cookie"), DeliveryHeader: session("from-header"),
			DeliveryBody: session("from-header"), DeliveryBoth: session("from-header"),
		}},
		"a cookie": {"", "from-cookie", want{
			DeliveryCookie: session("from-cookie"), DeliveryBoth: session("from-cookie"),
		}},
		"a service key in the cookie": {"", key, want{
			DeliveryCookie: session(key), DeliveryBoth: session(key),
		}},
	} {
		for _, delivery := range []TokenDelivery{DeliveryCookie, DeliveryHeader, DeliveryBody, DeliveryBoth} {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.bearer != "" {
				r.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			if tc.cookie != "" {
				r.AddCookie(&http.Cookie{Name: DefaultSessionCookieName, Value: tc.cookie})
			}
			authn := &recordingAuthenticator{}
			stage := AuthenticateRequests(authn, NewTokenCarrier(TokenCarrierConfig{Delivery: delivery}), nil)
			rctx := &RequestContext{Ctx: r.Context(), Request: r, Response: NewResponseRecorder()}
			if err := stage(func(*RequestContext) error { return nil })(rctx); err != nil {
				t.Fatal(err)
			}
			want, ok := tc.want[delivery]
			switch {
			case !ok && authn.got != nil:
				t.Errorf("%s, delivery %s: read %+v, want no credential", name, delivery, *authn.got)
			case ok && (authn.got == nil || *authn.got != want):
				t.Errorf("%s, delivery %s: read %+v, want %+v", name, delivery, authn.got, want)
			}
		}
	}
}
