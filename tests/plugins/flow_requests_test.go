package plugins_test

import (
	"context"
	"maps"
	"net/http"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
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
	{
		name: "emailpassword.ResetPassword",
		fromMap: func(data map[string]any) (string, error) {
			var req emailpassword.ResetPasswordRequest
			err := req.FromMap(data)
			return req.Token, err
		},
		run: func(app *faultApp, token string) error {
			_, err := app.passwords.ResetPassword(context.Background(), emailpassword.ResetPasswordRequest{Token: token, Password: password})
			return err
		},
	},
}

// A flow called from code returns a validation error when the token is
// missing, before any handler runs. An unknown token is an invalid link, and
// the failed point fires for it.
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
			assert.NotZero(t, app.handlerFaults.stop(), "the failed point fires")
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
	// A decoded body holds a map[string]any, and an application's code may
	// pass a behemoth.M.
	var req phonenumber.SendRequest
	require.NoError(t, req.FromMap(behemoth.M{"metadata": metadata}))
	assert.Equal(t, metadata, req.Metadata)
}

// A reset without a password is refused before any handler runs. FromMap
// leaves a missing password empty and refuses one that is not a string.
func TestPasswordResetRefusesAMissingPassword(t *testing.T) {
	app := bootFaultApp(t)
	app.handlerFaults.failCall(0)
	_, err := app.passwords.ResetPassword(context.Background(), emailpassword.ResetPasswordRequest{Token: "a-token"})
	assert.Zero(t, app.handlerFaults.stop(), "no handler runs")
	assert.True(t, hasCode(err, errs.CategoryValidation, emailpassword.ErrorCodeInvalidPassword), "%v", err)

	var req emailpassword.ResetPasswordRequest
	require.NoError(t, req.FromMap(behemoth.M{"token": "a-token", "password": password}))
	assert.Equal(t, emailpassword.ResetPasswordRequest{Token: "a-token", Password: password}, req)
	err = req.FromMap(behemoth.M{"token": "a-token", "password": 42})
	assert.True(t, hasCode(err, errs.CategoryValidation, emailpassword.ErrorCodeInvalidPassword), "%v", err)
	require.NoError(t, req.FromMap(behemoth.M{"token": "a-token", "password": nil}))
	assert.Empty(t, req.Password)
}

// A sign-up request becomes one flat payload and comes back from it.
func TestSignUpRequestAsAPayload(t *testing.T) {
	full := emailpassword.SignUpRequest{
		Email: "ada@example.com", Password: password,
		Firstname: "Ada", Lastname: "Lovelace", ImageURL: "https://example.com/ada.png",
		Extra: behemoth.M{"username": "ada", "inviteCode": 7},
	}
	payload, err := full.ToMap()
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"email": "ada@example.com", "password": password,
		"firstname": "Ada", "lastname": "Lovelace", "image_url": "https://example.com/ada.png",
		"username": "ada", "inviteCode": 7,
	}, payload)
	back := emailpassword.SignUpRequest{Extra: behemoth.M{"old": true}}
	require.NoError(t, back.FromMap(payload))
	assert.Equal(t, full, back)

	payload["username"] = "grace"
	assert.Equal(t, "ada", full.Extra["username"], "the payload is a copy")

	// A key of Extra never replaces a field of the same name, even an empty
	// one.
	payload, err = (&emailpassword.SignUpRequest{Email: "ada@example.com", Extra: behemoth.M{
		"email": "eve@example.com", "password": "eve's", "firstname": "Eve", "lastname": "Eve", "image_url": "eve.png",
	}}).ToMap()
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"email": "ada@example.com", "password": ""}, payload)

	var empty emailpassword.SignUpRequest
	require.NoError(t, empty.FromMap(behemoth.M{"email": nil}))
	assert.Equal(t, emailpassword.SignUpRequest{}, empty, "nothing is set, and Extra is nil")
	require.NoError(t, empty.FromMap(behemoth.M{"firstname": 42, "lastname": []any{}, "image_url": nil}))
	assert.Equal(t, emailpassword.SignUpRequest{}, empty, "a profile field that is not a string is ignored")

	err = empty.FromMap(behemoth.M{"email": 42})
	assert.True(t, hasCode(err, errs.CategoryValidation, emailpassword.ErrorCodeInvalidEmail), "%v", err)
	err = empty.FromMap(behemoth.M{"email": "ada@example.com", "password": 42})
	assert.True(t, hasCode(err, errs.CategoryValidation, emailpassword.ErrorCodeInvalidPassword), "%v", err)
}

// The sign-up route refuses an email or a password that is not a string
// before any handler runs, and signs up a client whose profile fields have
// another type.
func TestSignUpRouteReadsTheRequestType(t *testing.T) {
	app := bootFaultApp(t)
	route := app.routes["/api/auth/sign-up/email"]
	require.NotNil(t, route.Handler)
	for body, code := range map[string]string{
		`{"email": 42, "password": "correct horse"}`:                emailpassword.ErrorCodeInvalidEmail,
		`{"email": "typed@example.com", "password": ["a", "list"]}`: emailpassword.ErrorCodeInvalidPassword,
	} {
		app.handlerFaults.failCall(0)
		w := call(t, app.ac, route, body)
		assert.Zero(t, app.handlerFaults.stop(), "no handler runs: %s", body)
		assert.Equal(t, http.StatusBadRequest, w.Code, body)
		assert.Contains(t, w.Body.String(), code, body)
	}
	w := call(t, app.ac, route, `{"email": "typed@example.com", "password": "correct horse battery", "firstname": 42, "lastname": " Lovelace "}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body)
	user, err := app.ac.Store.FindUserByEmail(context.Background(), "typed@example.com")
	require.NoError(t, err)
	assert.Empty(t, user.Firstname)
	assert.Equal(t, "Lovelace", user.Lastname)
}

// signUpDispatcher runs before on the payload of auth.signUp.before.
type signUpDispatcher struct {
	passDispatcher
	before func(payload behemoth.M)
}

func (d signUpDispatcher) RunBefore(_ *core.HookContext, point core.HookPoint, payload behemoth.M) (behemoth.M, error) {
	if point == hooks.HookSignUpBefore {
		d.before(payload)
	}
	return payload, nil
}

// A handler on auth.signUp.before reads every field of the request side by
// side, and what it writes is what the sign-up uses.
func TestSignUpHandlersReadAndRewriteTheRequest(t *testing.T) {
	ctx := context.Background()
	ac := authContext(t)
	signUp := func(t *testing.T, req emailpassword.SignUpRequest, before func(payload behemoth.M)) (*models.User, error) {
		t.Helper()
		ac.Dispatcher = signUpDispatcher{before: before}
		p := emailpassword.New(emailpassword.Options{ValidateEmail: func(string) error { return nil }})
		require.NoError(t, p.Init(ac))
		return p.SignUp(ctx, req)
	}

	var seen behemoth.M
	user, err := signUp(t, emailpassword.SignUpRequest{
		Email: "Ada@example.com", Password: password, Firstname: " Ada ", Extra: behemoth.M{"inviteCode": 7},
	}, func(payload behemoth.M) {
		seen = maps.Clone(payload)
		payload["lastname"] = "Lovelace"
	})
	require.NoError(t, err)
	assert.Equal(t, behemoth.M{"email": "Ada@example.com", "password": password, "firstname": " Ada ", "inviteCode": 7}, seen)
	assert.Equal(t, []string{"ada@example.com", "Ada", "Lovelace"}, []string{user.Email, user.Firstname, user.Lastname})

	user, err = signUp(t, emailpassword.SignUpRequest{Password: password}, func(payload behemoth.M) {
		payload["email"] = "filled-in@example.com"
	})
	require.NoError(t, err, "a handler can fill in the email")
	assert.Equal(t, "filled-in@example.com", user.Email)

	for name, before := range map[string]func(payload behemoth.M){
		"no email":                 func(behemoth.M) {},
		"a blank email":            func(payload behemoth.M) { payload["email"] = "  " },
		"an email of a wrong type": func(payload behemoth.M) { payload["email"] = 42 },
	} {
		_, err := signUp(t, emailpassword.SignUpRequest{Password: password}, before)
		assert.True(t, hasCode(err, errs.CategoryValidation, emailpassword.ErrorCodeInvalidEmail), "%s: %v", name, err)
	}
}
