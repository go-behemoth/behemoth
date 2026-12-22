// Package routertest checks a router adapter against the router it mounts
// Behemoth's routes on. Every adapter in plugins/adapters runs it, so that
// an update of a router that changes what the adapter relies on fails a
// test.
//
// The suite has two parts. What Behemoth promises on every router is
// checked the same way for all of them. What the routers answer differently
// is declared by each adapter's test, in [Answers]: the declared answers
// aren't what the adapter should do, but what it does with the router's
// current version.
//
// It uses the standard library alone, since the adapters' modules have no
// test dependencies.
package routertest

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/httpapi"
)

// App is an application's router with the adapter under test on it.
type App struct {
	// Driver is the adapter, made for the application's router.
	Driver httpapi.FrameworkDriver

	// Handle registers a route on the router itself, as an application
	// does. The route answers 418. An empty method stands for the router's
	// own way to register a route for every method. path has its parameters
	// as {name}, which Handle writes in the router's syntax.
	Handle func(method, path string)

	// Serve sends a request to the router and returns the response.
	Serve func(*http.Request) *http.Response
}

// Answer is what a request gets when "GET /api/users/{id}" is mounted: the
// status and, for a 200, the id that the handler read.
type Answer struct {
	Status int
	ID     string
}

// Answers are the answers that differ between routers.
type Answers struct {
	// EncodedSlash answers GET /api/users/a%2Fb.
	EncodedSlash Answer
	// EncodedAt answers GET /api/users/ada%40example.com, the way
	// JavaScript's encodeURIComponent writes an email address.
	EncodedAt Answer
	// TrailingSlash answers GET /api/users/42/.
	TrailingSlash Answer
	// ExtraSegment answers GET /api/users/42/keys, a path that no route has.
	ExtraSegment Answer
	// OtherCase answers GET /API/Users/42.
	OtherCase Answer
	// Head is the status of HEAD /api/users/42.
	Head int
	// OtherMethod is the status of POST /api/users/42.
	OtherMethod int
	// FirstRouteWins says that GET /api/users/me goes to /api/users/{id}
	// when that route was mounted before /api/users/me. Otherwise the more
	// specific route answers, whatever the order.
	FirstRouteWins bool
}

// Run checks the adapter of the App that newApp returns, a new one at each
// call. want has the router's own answers.
func Run(t *testing.T, newApp func() App, want Answers) {
	t.Run("parameters", func(t *testing.T) { parameters(t, newApp) })
	t.Run("request", func(t *testing.T) { request(t, newApp()) })
	t.Run("response", func(t *testing.T) { response(t, newApp()) })
	t.Run("handler failure", func(t *testing.T) { handlerFailure(t, newApp()) })
	t.Run("conflicts", func(t *testing.T) { conflicts(t, newApp) })
	t.Run("no conflict", func(t *testing.T) { noConflict(t, newApp) })
	t.Run("invalid route", func(t *testing.T) { invalidRoute(t, newApp) })
	t.Run("the router's own answers", func(t *testing.T) { ownAnswers(t, newApp, want) })
}

// showParam is a route whose handler answers 200 with the value it reads
// for the parameter name.
func showParam(method, path, name string) httpapi.Route {
	return httpapi.Route{Method: method, Path: path, Handler: func(rctx *httpapi.RequestContext) error {
		rctx.Response.Text(http.StatusOK, rctx.Param(name))
		return nil
	}}
}

// answers is a route whose handler answers 200 with text.
func answers(method, path, text string) httpapi.Route {
	return httpapi.Route{Method: method, Path: path, Handler: func(rctx *httpapi.RequestContext) error {
		rctx.Response.Text(http.StatusOK, text)
		return nil
	}}
}

func mount(t *testing.T, app App, routes ...httpapi.Route) {
	t.Helper()
	if err := app.Driver.Mount(routes...); err != nil {
		t.Fatalf("Mount: %v", err)
	}
}

// send returns the response to a request without a body, and its body.
func send(t *testing.T, app App, method, path string) (*http.Response, string) {
	t.Helper()
	return sendRequest(t, app, httptest.NewRequest(method, path, nil))
}

func sendRequest(t *testing.T, app App, req *http.Request) (*http.Response, string) {
	t.Helper()
	resp := app.Serve(req)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// parameters: a handler reads a path parameter decoded, under the name its
// own route gives it, on whatever router.
func parameters(t *testing.T, newApp func() App) {
	app := newApp()
	mount(t, app,
		showParam(http.MethodGet, "/api/users/{id}", "id"),
		showParam(http.MethodPost, "/api/users/{user_id}", "user_id"), // the same path for another method
		httpapi.Route{Method: http.MethodGet, Path: "/api/users/{id}/keys/{key}", Handler: func(rctx *httpapi.RequestContext) error {
			rctx.Response.Text(http.StatusOK, fmt.Sprintf("%d %s %s %q", len(rctx.Params), rctx.Param("id"), rctx.Param("key"), rctx.Param("other")))
			return nil
		}},
	)
	for _, tc := range []struct{ method, path, want string }{
		{http.MethodGet, "/api/users/42", "42"},
		{http.MethodGet, "/api/users/a%20b", "a b"},
		{http.MethodGet, "/api/users/a+b", "a+b"},
		{http.MethodGet, "/api/users/%C3%A9", "é"},
		{http.MethodGet, "/api/users/100%25", "100%"},
		{http.MethodGet, "/api/users/42?id=7", "42"},
		{http.MethodPost, "/api/users/42", "42"},
		{http.MethodGet, "/api/users/42/keys/k1", `2 42 k1 ""`},
	} {
		if resp, body := send(t, app, tc.method, tc.path); resp.StatusCode != http.StatusOK || body != tc.want {
			t.Errorf("%s %s: got %d %q, want 200 %q", tc.method, tc.path, resp.StatusCode, body, tc.want)
		}
	}
}

// request: a handler gets the client's request. The router's pipeline reads
// all of this from it: the cookies and headers for the session token, the
// host and the origin for the origin check, and the address for rate limits.
func request(t *testing.T, app App) {
	var got *httpapi.RequestContext
	var body string
	mount(t, app, httpapi.Route{Method: http.MethodPost, Path: "/api/sign-in", Handler: func(rctx *httpapi.RequestContext) error {
		got = rctx
		b, err := io.ReadAll(rctx.Request.Body)
		body = string(b)
		return err
	}})

	req := httptest.NewRequest(http.MethodPost, "/api/sign-in?next=%2Fhome", strings.NewReader(`{"k":"v"}`))
	req.Host = "auth.example.com"
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Add("X-Forwarded-For", "203.0.113.7")
	req.Header.Add("X-Forwarded-For", "10.0.0.1")
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "tok"})
	if resp, _ := sendRequest(t, app, req); resp.StatusCode != http.StatusOK || got == nil {
		t.Fatalf("got %d, and the handler ran: %v, want 200 from the handler", resp.StatusCode, got != nil)
	}
	r := got.Request
	for name, pair := range map[string][2]string{
		"Method":           {r.Method, http.MethodPost},
		"URL.Path":         {r.URL.Path, "/api/sign-in"},
		"the query's next": {r.URL.Query().Get("next"), "/home"},
		"Host":             {r.Host, "auth.example.com"},
		"Origin":           {r.Header.Get("Origin"), "https://app.example.com"},
		"X-Forwarded-For":  {strings.Join(r.Header.Values("X-Forwarded-For"), "|"), "203.0.113.7|10.0.0.1"},
		"the body":         {body, `{"k":"v"}`},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", name, pair[0], pair[1])
		}
	}
	if c, err := r.Cookie("session_token"); err != nil || c.Value != "tok" {
		t.Errorf("the cookie session_token = %v, %v, want tok", c, err)
	}
	if _, _, err := net.SplitHostPort(r.RemoteAddr); err != nil {
		t.Errorf("RemoteAddr = %q, want an address and a port: %v", r.RemoteAddr, err)
	}
	if got.Ctx == nil || got.Response == nil || got.Values == nil || got.Params == nil {
		t.Errorf("the RequestContext has a nil field: %+v", got)
	}
}

// response: the client gets the status, the headers, every cookie, and the
// body that the handler wrote.
func response(t *testing.T, app App) {
	mount(t, app,
		httpapi.Route{Method: http.MethodPost, Path: "/api/sign-in", Handler: func(rctx *httpapi.RequestContext) error {
			rctx.Response.Cookie(&http.Cookie{Name: "session_token", Value: "tok", HttpOnly: true})
			rctx.Response.Cookie(&http.Cookie{Name: "csrf", Value: "c"})
			rctx.Response.SetHeader("X-Request-ID", "req-1")
			return rctx.Response.JSON(http.StatusCreated, map[string]bool{"ok": true})
		}},
		httpapi.Route{Method: http.MethodGet, Path: "/api/verify", Handler: func(rctx *httpapi.RequestContext) error {
			rctx.Response.Redirect(http.StatusFound, "https://app.example.com/welcome")
			return nil
		}},
		httpapi.Route{Method: http.MethodPost, Path: "/api/sign-out", Handler: func(rctx *httpapi.RequestContext) error {
			rctx.Response.Status(http.StatusNoContent)
			return nil
		}},
	)

	resp, body := send(t, app, http.MethodPost, "/api/sign-in")
	if resp.StatusCode != http.StatusCreated || body != `{"ok":true}` {
		t.Errorf("got %d %q, want 201 {\"ok\":true}", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if id := resp.Header.Get("X-Request-ID"); id != "req-1" {
		t.Errorf("X-Request-ID = %q, want req-1", id)
	}
	cookies := map[string]*http.Cookie{}
	for _, c := range resp.Cookies() {
		cookies[c.Name] = c
	}
	if len(cookies) != 2 || cookies["session_token"] == nil || !cookies["session_token"].HttpOnly || cookies["csrf"] == nil {
		t.Errorf("cookies = %v, want session_token (HttpOnly) and csrf", resp.Header.Values("Set-Cookie"))
	}

	resp, body = send(t, app, http.MethodGet, "/api/verify")
	if location := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || location != "https://app.example.com/welcome" || body != "" {
		t.Errorf("got %d to %q with the body %q, want an empty 302 to the welcome page", resp.StatusCode, location, body)
	}
	if resp, body = send(t, app, http.MethodPost, "/api/sign-out"); resp.StatusCode != http.StatusNoContent || body != "" {
		t.Errorf("got %d %q, want an empty 204", resp.StatusCode, body)
	}
}

// handlerFailure: routes arrive with their errors already mapped to
// responses, so an error means that the response could not be built. The
// client gets a 500 with nothing of what the handler wrote, and nothing of
// the error.
func handlerFailure(t *testing.T, app App) {
	mount(t, app, httpapi.Route{Method: http.MethodGet, Path: "/api/fail", Handler: func(rctx *httpapi.RequestContext) error {
		rctx.Response.Cookie(&http.Cookie{Name: "session_token", Value: "tok"})
		rctx.Response.Text(http.StatusOK, "half a response")
		return errors.New("a secret detail")
	}})
	resp, body := send(t, app, http.MethodGet, "/api/fail")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("got %d, want 500", resp.StatusCode)
	}
	if strings.Contains(body, "half") || strings.Contains(body, "secret") || len(resp.Cookies()) != 0 {
		t.Errorf("the 500 has the body %q and the cookies %v, want neither the response nor the error", body, resp.Cookies())
	}
}

// conflicts: a route that would answer the requests of one that is there
// already is refused, and the one that is there keeps answering. Routers
// react to such a route in different ways: with a panic, with an error, by
// replacing the first route, or by never reaching the second one.
func conflicts(t *testing.T, newApp func() App) {
	for _, tc := range []struct{ name, method, existing, mounted, request string }{
		{"the same path", http.MethodPost, "/api/taken", "/api/taken", "/api/taken"},
		{"a route for every method", "", "/api/taken", "/api/taken", "/api/taken"},
		{"the same path with a parameter", http.MethodPost, "/api/users/{id}", "/api/users/{id}", "/api/users/42"},
		{"another parameter name", http.MethodPost, "/api/users/{name}", "/api/users/{id}", "/api/users/42"},
		{"other parameter names", http.MethodPost, "/api/{org}/users/{name}/keys", "/api/{id}/users/{user_id}/keys", "/api/1/users/2/keys"},
		{"a route for every method, with another parameter name", "", "/api/users/{name}", "/api/users/{id}", "/api/users/42"},
	} {
		t.Run("with the application: "+tc.name, func(t *testing.T) {
			app := newApp()
			app.Handle(tc.method, tc.existing)
			err := app.Driver.Mount(answers(http.MethodPost, tc.mounted, "mounted"))
			if err == nil {
				t.Errorf("POST %s was mounted next to the application's %q %s without an error", tc.mounted, tc.method, tc.existing)
			}
			if resp, body := send(t, app, http.MethodPost, tc.request); resp.StatusCode != http.StatusTeapot {
				t.Errorf("POST %s: got %d %q, want 418 from the application's route", tc.request, resp.StatusCode, body)
			}
		})
		if tc.method == "" {
			continue // a Behemoth route has one method
		}
		first, second := answers(tc.method, tc.existing, "first"), answers(tc.method, tc.mounted, "second")
		t.Run("within one Mount: "+tc.name, func(t *testing.T) {
			if err := newApp().Driver.Mount(first, second); err == nil {
				t.Errorf("%s and %s were both mounted without an error", first.Path, second.Path)
			}
		})
		t.Run("between two plugins: "+tc.name, func(t *testing.T) {
			app := newApp()
			mount(t, app, first)
			if err := app.Driver.Mount(second); err == nil {
				t.Errorf("%s was mounted after %s without an error", second.Path, first.Path)
			}
			if resp, body := send(t, app, tc.method, tc.request); body != "first" {
				t.Errorf("%s %s: got %d %q, want the first route", tc.method, tc.request, resp.StatusCode, body)
			}
		})
	}
}

// noConflict: a route next to one of the application's is not refused when
// each has requests of its own, and both answer theirs.
func noConflict(t *testing.T, newApp func() App) {
	for _, tc := range []struct{ name, method, existing, existingRequest, mounted, request string }{
		{"another method", http.MethodGet, "/api/users", "/api/users", "/api/users", "/api/users"},
		{"another method, with another parameter name", http.MethodGet, "/api/users/{name}", "/api/users/1", "/api/users/{id}", "/api/users/1"},
		{"another static segment", http.MethodPost, "/api/users/{id}/keys", "/api/users/1/keys", "/api/users/{id}/codes", "/api/users/1/codes"},
		{"a longer path", http.MethodPost, "/api/users/{id}", "/api/users/1", "/api/users/{id}/keys", "/api/users/1/keys"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newApp()
			app.Handle(tc.method, tc.existing)
			mount(t, app, answers(http.MethodPost, tc.mounted, "mounted"))
			if resp, body := send(t, app, http.MethodPost, tc.request); body != "mounted" {
				t.Errorf("POST %s: got %d %q, want the mounted route", tc.request, resp.StatusCode, body)
			}
			if resp, body := send(t, app, tc.method, tc.existingRequest); resp.StatusCode != http.StatusTeapot {
				t.Errorf("%s %s: got %d %q, want 418 from the application's route", tc.method, tc.existingRequest, resp.StatusCode, body)
			}
		})
	}
}

// invalidRoute: a route without a method is an error, not a panic and not a
// route for every method.
func invalidRoute(t *testing.T, newApp func() App) {
	app := newApp()
	if err := app.Driver.Mount(answers("", "/api/users", "mounted")); err == nil {
		t.Error("a route without a method was mounted without an error")
	}
	if resp, body := send(t, app, http.MethodGet, "/api/users"); body == "mounted" {
		t.Errorf("GET /api/users: got %d %q from the refused route", resp.StatusCode, body)
	}
}

// ownAnswers: the router still answers as its adapter's test declares. When
// this fails after an update, the router has changed: decide whether
// Behemoth's routes may change with it, then update the declared answer and
// the table of docs/api/routers.md.
func ownAnswers(t *testing.T, newApp func() App, want Answers) {
	app := newApp()
	mount(t, app, showParam(http.MethodGet, "/api/users/{id}", "id"))
	for _, tc := range []struct {
		name, method, path string
		want               Answer
	}{
		{"EncodedSlash", http.MethodGet, "/api/users/a%2Fb", want.EncodedSlash},
		{"EncodedAt", http.MethodGet, "/api/users/ada%40example.com", want.EncodedAt},
		{"TrailingSlash", http.MethodGet, "/api/users/42/", want.TrailingSlash},
		{"ExtraSegment", http.MethodGet, "/api/users/42/keys", want.ExtraSegment},
		{"OtherCase", http.MethodGet, "/API/Users/42", want.OtherCase},
		{"OtherMethod", http.MethodPost, "/api/users/42", Answer{Status: want.OtherMethod}},
	} {
		resp, body := send(t, app, tc.method, tc.path)
		got := Answer{Status: resp.StatusCode}
		if got.Status == http.StatusOK {
			got.ID = body
		}
		if got != tc.want {
			t.Errorf("%s: %s %s got %+v, want %+v", tc.name, tc.method, tc.path, got, tc.want)
		}
	}
	// A HEAD response has no body to read the id from. What a recorder
	// holds for one is the handler's, which a server drops.
	if resp, _ := send(t, app, http.MethodHead, "/api/users/42"); resp.StatusCode != want.Head {
		t.Errorf("Head: HEAD /api/users/42 got %d, want %d", resp.StatusCode, want.Head)
	}

	app = newApp()
	mount(t, app,
		answers(http.MethodGet, "/api/users/{id}", "by id"),
		answers(http.MethodGet, "/api/users/me", "me"),
	)
	wantBody := "me"
	if want.FirstRouteWins {
		wantBody = "by id"
	}
	if _, body := send(t, app, http.MethodGet, "/api/users/me"); body != wantBody {
		t.Errorf("FirstRouteWins = %v, but GET /api/users/me got %q", want.FirstRouteWins, body)
	}
}
