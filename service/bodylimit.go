package service

import (
	"fmt"
	"io"
	"net/http"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
)

// bodyTooLarge is the body of the answer to a request over the limit, in the
// shape of every error.
const bodyTooLarge = `{"error":"request body too large","code":"` + errs.CodeRequestTooLarge + `"}`

// limitBodies returns next behind a limit of max bytes on a request's body.
//
//   - A request whose Content-Length is over max gets 413, with the code
//     errs.CodeRequestTooLarge, and next doesn't see it. Its body isn't read:
//     net/http drops up to 256 KiB of it to keep the connection, and closes a
//     connection that has more.
//   - The body of any other request is cut off after max bytes
//     (http.MaxBytesReader). A body sent without a Content-Length, in chunks,
//     can only be stopped there: the route's decoder fails, and the route
//     answers 400 with request_validation_error.
//
// The 413 carries a request ID in requestIDHeader, as the router's answers
// do: the request's own when it is usable, else a new one. logger receives a
// line at Debug, the level at which the router logs a rejection.
func limitBodies(next http.Handler, max int64, requestIDHeader string, logger telemetry.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > max {
			id := r.Header.Get(requestIDHeader)
			if !telemetry.ValidRequestID(id) {
				id = telemetry.NewRequestID()
			}
			logger.Debug(telemetry.ContextWithRequestID(r.Context(), id), "request rejected", behemoth.M{
				telemetry.FieldMethod: r.Method,
				telemetry.FieldStatus: http.StatusRequestEntityTooLarge,
				telemetry.FieldError:  fmt.Sprintf("the body has %d bytes, over server.max_body_bytes (%d)", r.ContentLength, max),
			})
			header := w.Header()
			header.Set(requestIDHeader, id)
			header.Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, bodyTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, max)
		next.ServeHTTP(w, r)
	})
}
