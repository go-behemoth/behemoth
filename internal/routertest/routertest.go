// Package routertest checks a router adapter against the router it mounts
// Behemoth's routes on. The tests of every adapter in plugins/adapters run
// it. When an update of a router changes something that the adapter relies
// on, one of them fails.
//
// The suite checks what Behemoth promises on every router the same way for
// all of them. Some requests get another answer from each router, and each
// adapter's test declares those in [Answers]. They record what the router's
// current version does, and an adapter doesn't have to keep them.
//
// Apart from Behemoth's own packages, it uses only the standard library,
// because the adapters' modules have no test dependencies.
package routertest

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	// Address returns the path that a client sends to reach a mounted route
	// at path. It is for a router behind a prefix or a middleware that
	// rewrites the path, and only the checks of parameter values read it.
	// Nil means path itself.
	Address func(path string) string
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
	t.Run("parameter values", func(t *testing.T) { ParameterValues(t, newApp()) })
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

// parameters checks that a handler reads a path parameter decoded, under the
// name that its own route gives it.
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

// encodings are the ways a client may write the same text in a path. Only
// the first leaves URL.RawPath empty for every text.
var encodings = map[string]func(string) string{
	"as Go writes it":          func(s string) string { return strings.TrimPrefix((&url.URL{Path: "/" + s}).EscapedPath(), "/") },
	"url.PathEscape":           url.PathEscape,
	"encodeURIComponent":       func(s string) string { return escape(s, func(c byte) bool { return !unreserved(c) }) },
	"every character escaped":  func(s string) string { return escape(s, func(byte) bool { return true }) },
	"every character, in %xx":  func(s string) string { return strings.ToLower(escape(s, func(byte) bool { return true })) },
	"escaped where it must be": func(s string) string { return escape(s, mustEscape) },
}

// escape returns s with a percent escape in place of each byte for which must
// returns true.
func escape(s string, must func(byte) bool) string {
	var b strings.Builder
	for i := range len(s) {
		if must(s[i]) {
			fmt.Fprintf(&b, "%%%02X", s[i])
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// mustEscape reports whether a client can't send c in a path as it is.
func mustEscape(c byte) bool {
	return c <= ' ' || c >= 0x7f || strings.IndexByte("%?#", c) >= 0
}

// unreserved reports whether JavaScript's encodeURIComponent leaves c as it
// is.
func unreserved(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0
}

// parameterValues returns texts that a wrong decoding changes: every byte
// except the slash, and texts that look like an escape or like the syntax of
// a route. The routers answer an escaped slash differently, so
// Answers.EncodedSlash covers it.
func parameterValues() []string {
	values := []string{
		"ada@example.com", "ada+tag@example.com", "%40", "%2540", "%252540", "%", "%%", "%4", "%zz", "%2F", "100%@",
		"{id}", "{key}", "$1", "${id}", ":id", "*", "a:b", "a=b&c=d", "a;b,c", "...", "é", "日本@", "a b", "a+b", `a\b`, "a?b#c",
	}
	for c := 0; c < 256; c++ {
		if c != '/' {
			values = append(values, "x"+string([]byte{byte(c)})+"y")
		}
	}
	return values
}

// ParameterValues checks that a handler reads the text that the client meant,
// decoded once, whatever the text and however the client wrote it.
//
// Run calls it for a router with its default settings. An adapter's test
// also calls it with the settings and the middleware of its router that
// change where a parameter is read from.
func ParameterValues(t *testing.T, app App) {
	t.Helper()
	mountParameterRoutes(t, app)
	for _, value := range parameterValues() {
		for name, encode := range encodings {
			if !checkParameters(t, app, value, encode(value)) {
				t.Errorf("the text %q, %s", value, name)
			}
		}
	}
}

// FuzzParameterValues runs the checks of [ParameterValues] with texts and
// escapes that the fuzz engine generates, on each router of routers, a map
// from a name for the failure message to the router. It skips an empty text,
// a text with a slash, and "." and "..", which a router may read as a step in
// the path.
func FuzzParameterValues(f *testing.F, routers map[string]App) {
	for _, app := range routers {
		mountParameterRoutes(f, app)
	}
	for _, value := range []string{"ada@example.com", "%40", "%2540", "a%2Cb%2540", "{id}", "%25%34%30"} {
		f.Add(value, uint64(0))
		f.Add(value, ^uint64(0))
		f.Add(value, uint64(0b10101))
	}
	f.Fuzz(func(t *testing.T, value string, escaped uint64) {
		if value == "" || value == "." || value == ".." || strings.Contains(value, "/") {
			t.Skip()
		}
		// Bit i of escaped asks for an escape at byte i, next to those that
		// a path must have.
		i := -1
		sent := escape(value, func(c byte) bool {
			i++
			return mustEscape(c) || escaped>>(i%64)&1 == 1
		})
		for name, app := range routers {
			if !checkParameters(t, app, value, sent) {
				t.Errorf("on the router %q", name)
			}
		}
	})
}

func mountParameterRoutes(t testing.TB, app App) {
	t.Helper()
	err := app.Driver.Mount(
		httpapi.Route{Method: http.MethodGet, Path: "/values/{id}", Handler: func(rctx *httpapi.RequestContext) error {
			rctx.Response.Text(http.StatusOK, fmt.Sprintf("%q", rctx.Param("id")))
			return nil
		}},
		httpapi.Route{Method: http.MethodGet, Path: "/values/{id}/keys/{key}", Handler: func(rctx *httpapi.RequestContext) error {
			rctx.Response.Text(http.StatusOK, fmt.Sprintf("%q %q", rctx.Param("id"), rctx.Param("key")))
			return nil
		}},
	)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
}

// checkParameters sends value, written as sent, as the only parameter of a
// route, and before and after another parameter. It reports whether the
// handlers read value each time. The other parameter is the text "%40",
// which a second decoding would change.
func checkParameters(t *testing.T, app App, value, sent string) bool {
	t.Helper()
	address := app.Address
	if address == nil {
		address = func(path string) string { return path }
	}
	ok := true
	for path, want := range map[string]string{
		"/values/" + sent:                 fmt.Sprintf("%q", value),
		"/values/" + sent + "/keys/%2540": fmt.Sprintf("%q %q", value, "%40"),
		"/values/%2540/keys/" + sent:      fmt.Sprintf("%q %q", "%40", value),
	} {
		resp, body := send(t, app, http.MethodGet, address(path))
		if resp.StatusCode != http.StatusOK || body != want {
			t.Errorf("GET %s: got %d %s, want 200 %s", address(path), resp.StatusCode, body, want)
			ok = false
		}
	}
	return ok
}

// request checks that a handler gets the client's request with everything
// that Behemoth's request pipeline reads from it: the cookies and headers for
// the session token, the host and the origin for the origin check, and the
// address for rate limits.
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

// response checks that the client gets the status, the headers, every cookie,
// and the body that the handler wrote.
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

// handlerFailure checks a handler that returns an error. Routes arrive with
// their errors already mapped to responses, so an error means that the
// response could not be built. The client gets a 500 that holds neither what
// the handler wrote nor the text of the error.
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

// conflicts checks that the adapter refuses a route that would answer the
// requests of an existing one, and that the existing one keeps answering.
// Left alone, a router may panic, return an error, replace the first route, or
// never reach the second one.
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

// noConflict checks that the adapter accepts a route next to one of the
// application's when each has requests of its own, and that both answer them.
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

// invalidRoute checks that the adapter returns an error for a route without a
// method. A router may panic for one, or take it as a route for every method.
func invalidRoute(t *testing.T, newApp func() App) {
	app := newApp()
	if err := app.Driver.Mount(answers("", "/api/users", "mounted")); err == nil {
		t.Error("a route without a method was mounted without an error")
	}
	if resp, body := send(t, app, http.MethodGet, "/api/users"); body == "mounted" {
		t.Errorf("GET /api/users: got %d %q from the refused route", resp.StatusCode, body)
	}
}

// ownAnswers checks that the router still answers as its adapter's test
// declares. If this fails after an update, the router has changed. Decide
// whether Behemoth's routes may change with it, then update the declared
// answer and the table in docs/api/routers.md.
func ownAnswers(t *testing.T, newApp func() App, want Answers) {
	app := newApp()
	mount(t, app, showParam(http.MethodGet, "/api/users/{id}", "id"))
	for _, tc := range []struct {
		name, method, path string
		want               Answer
	}{
		{"EncodedSlash", http.MethodGet, "/api/users/a%2Fb", want.EncodedSlash},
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
