package service

import (
	"io"
	"net/http"

	"github.com/go-behemoth/behemoth/telemetry"
)

// refuse answers r with status and body, an error in the shape of every
// error, before the mux sees r. The answer carries a request ID in
// requestIDHeader, as the router's answers do: the request's own when it is
// usable, else a new one. refuse returns the ID, for the log line.
func refuse(w http.ResponseWriter, r *http.Request, requestIDHeader string, status int, body string) string {
	id := r.Header.Get(requestIDHeader)
	if !telemetry.ValidRequestID(id) {
		id = telemetry.NewRequestID()
	}
	header := w.Header()
	header.Set(requestIDHeader, id)
	header.Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
	return id
}
