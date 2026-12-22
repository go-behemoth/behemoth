package plugins_test

import (
	"context"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tokenRequest is the request of a flow that takes the token of a link.
type tokenRequest struct {
	name    string
	fromMap func(data map[string]any) (token string, err error)
	run     func(app *faultApp, token string) error
}

var tokenRequests = []tokenRequest{
	{
		name: "magiclink.Verify",
		fromMap: func(data map[string]any) (string, error) {
			var req magiclink.VerifyRequest
			err := req.FromMap(data)
			return req.Token, err
		},
		run: func(app *faultApp, token string) error {
			_, err := app.links.Verify(context.Background(), magiclink.VerifyRequest{Token: token})
			return err
		},
	},
	{
		name: "emailverification.Verify",
		fromMap: func(data map[string]any) (string, error) {
			var req emailverification.VerifyRequest
			err := req.FromMap(data)
			return req.Token, err
		},
		run: func(app *faultApp, token string) error {
			_, err := app.verification.Verify(context.Background(), emailverification.VerifyRequest{Token: token})
			return err
		},
	},
	{
		name: "emailverification.ConfirmChange",
		fromMap: func(data map[string]any) (string, error) {
			var req emailverification.ConfirmChangeRequest
			err := req.FromMap(data)
			return req.Token, err
		},
		run: func(app *faultApp, token string) error {
			_, err := app.verification.ConfirmChange(context.Background(), emailverification.ConfirmChangeRequest{Token: token})
			return err
		},
	},
	{
		name: "emailverification.RevertChange",
		fromMap: func(data map[string]any) (string, error) {
			var req emailverification.RevertChangeRequest
			err := req.FromMap(data)
			return req.Token, err
		},
		run: func(app *faultApp, token string) error {
			_, err := app.verification.RevertChange(context.Background(), emailverification.RevertChangeRequest{Token: token})
			return err
		},
	},
}

// A flow called from code refuses a request without a token itself, as a
// validation error and before any handler runs. A token that is there but
// unknown is an invalid link, which handlers hear about.
func TestFlowsRefuseAMissingToken(t *testing.T) {
	app := bootFaultApp(t)
	for _, req := range tokenRequests {
		t.Run(req.name, func(t *testing.T) {
			app.handlerFaults.failCall(0) // counts the handlers' runs, and fails none
			err := req.run(app, "")
			assert.Zero(t, app.handlerFaults.stop(), "no handler runs")
			assert.True(t, hasCode(err, errs.CategoryValidation, "token_invalid_input"), "%v", err)

			app.handlerFaults.failCall(0)
			err = req.run(app, "not-a-token")
			assert.NotZero(t, app.handlerFaults.stop(), "the failure is reported to handlers")
			assert.True(t, errs.IsCategory(err, errs.CategoryUnauthorized), "%v", err)
		})
	}
}

// A request type reads the token of a decoded body, leaves a missing one for
// the flow to refuse, and refuses one that is not a string.
func TestTokenRequestsFromMap(t *testing.T) {
	for _, req := range tokenRequests {
		t.Run(req.name, func(t *testing.T) {
			token, err := req.fromMap(behemoth.M{"token": "abc", "other": 1})
			require.NoError(t, err)
			assert.Equal(t, "abc", token)

			for _, data := range []behemoth.M{nil, {}, {"token": nil}, {"token": ""}} {
				token, err := req.fromMap(data)
				require.NoError(t, err, "%v", data)
				assert.Empty(t, token, "%v", data)
			}
			for _, value := range []any{42, true, []any{"a"}, behemoth.M{"a": 1}} {
				_, err := req.fromMap(behemoth.M{"token": value})
				assert.True(t, hasCode(err, errs.CategoryValidation, "token_invalid_input"), "%v: %v", value, err)
			}
		})
	}
}

// The phone number plugin's request types read their fields from a decoded
// body, leave a missing one empty, and refuse one of the wrong type under
// the code of its key.
func TestPhoneNumberRequestsFromMap(t *testing.T) {
	metadata := behemoth.M{"locale": "fr"}
	body := behemoth.M{
		"phone_number": adaNumber, "code": "123456", "password": password,
		"metadata": map[string]any{"locale": "fr"}, "userID": "someone else",
	}
	for name, tc := range map[string]struct {
		req, want, empty interface{ FromMap(map[string]any) error }
		keys             []string
	}{
		"SendRequest": {
			req:  &phonenumber.SendRequest{},
			want: &phonenumber.SendRequest{PhoneNumber: adaNumber, Metadata: metadata}, empty: &phonenumber.SendRequest{},
			keys: []string{"phone_number", "metadata"},
		},
		"VerifyRequest": {
			req:  &phonenumber.VerifyRequest{},
			want: &phonenumber.VerifyRequest{PhoneNumber: adaNumber, Code: "123456"}, empty: &phonenumber.VerifyRequest{},
			keys: []string{"phone_number", "code"},
		},
		"ResetRequest": {
			req:  &phonenumber.ResetRequest{},
			want: &phonenumber.ResetRequest{PhoneNumber: adaNumber, Metadata: metadata}, empty: &phonenumber.ResetRequest{},
			keys: []string{"phone_number", "metadata"},
		},
		"ResetPasswordRequest": {
			req:  &phonenumber.ResetPasswordRequest{},
			want: &phonenumber.ResetPasswordRequest{PhoneNumber: adaNumber, Code: "123456", Password: password}, empty: &phonenumber.ResetPasswordRequest{},
			keys: []string{"phone_number", "code", "password"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, tc.req.FromMap(body))
			assert.Equal(t, tc.want, tc.req)

			for _, key := range tc.keys {
				for _, value := range []any{42, []any{"a"}} {
					err := tc.req.FromMap(behemoth.M{key: value})
					assert.True(t, hasCode(err, errs.CategoryValidation, key+"_invalid_input"), "%s %v: %v", key, value, err)
				}
			}
			assert.Equal(t, tc.want, tc.req, "a refused body changes nothing")

			require.NoError(t, tc.req.FromMap(nil))
			assert.Equal(t, tc.empty, tc.req)
		})
	}
	// Metadata the application built has the named map type.
	var req phonenumber.SendRequest
	require.NoError(t, req.FromMap(behemoth.M{"metadata": metadata}))
	assert.Equal(t, metadata, req.Metadata)
}
