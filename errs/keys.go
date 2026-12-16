package errs

// CodeUnknownKeyVersion is the code of the security error for a key version
// a key manager does not hold. A verifier that took the version from a
// token refuses the token instead (CodeJWTUnknownKey): the version came
// from the client, and the system has not failed. A session, token, or
// one-time code hashed under such a version is refused as one that doesn't
// match, with this error as the cause. Its row can outlive the version, as
// a revoked session does once its version is retired.
const CodeUnknownKeyVersion = "unknown_key_version"
