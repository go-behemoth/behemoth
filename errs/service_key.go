package errs

// CodeServiceKeyInvalid is the code of the error (401) for a call that
// presented a service key that belongs to no service.
const CodeServiceKeyInvalid = "service_key_invalid"

// NewServiceKeyInvalid returns the error for a call whose service key belongs
// to no service. It doesn't hold the key.
func NewServiceKeyInvalid(op string) error {
	return NewUnauthorized(op, CodeServiceKeyInvalid, "invalid service key")
}
