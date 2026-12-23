package errs

// CodeServiceKeyInvalid is the code of the error (401) for a call that
// presented a service key that belongs to no service.
const CodeServiceKeyInvalid = "service_key_invalid"

// CodeServiceKeyMissing is the code of the error (401) for a call without a
// credential to an operation that is for services.
const CodeServiceKeyMissing = "service_key_missing"

// NewServiceKeyMissing returns the error for a call that presented no
// credential to an operation that is for services.
func NewServiceKeyMissing(op string) error {
	return NewUnauthorized(op, CodeServiceKeyMissing, "missing service key")
}

// NewServiceKeyInvalid returns the error for a call whose service key belongs
// to no service. It doesn't hold the key.
func NewServiceKeyInvalid(op string) error {
	return NewUnauthorized(op, CodeServiceKeyInvalid, "invalid service key")
}
