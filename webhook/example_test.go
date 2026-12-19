package webhook_test

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-behemoth/behemoth/webhook"
)

// A receiver reads the body as it arrived, checks it, and decodes it only
// then.
func ExampleVerify() {
	secret := "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw" // from the receiver's own configuration

	http.HandleFunc("POST /mail", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
			return
		}
		if err := webhook.Verify(r.Header, body, time.Now(), secret); err != nil {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		fmt.Println("deliver the message")
	})
}
