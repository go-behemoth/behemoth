package webhooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

// eventBody returns the body of an event: the envelope of point with the time
// at which it fired and its data.
func eventBody(point core.HookPoint, at time.Time, data behemoth.M) (string, error) {
	body, err := json.Marshal(envelope{Type: string(point), Timestamp: at.UTC(), Data: data})
	if err != nil {
		// The error of a marshaler can quote the value it couldn't write.
		return "", errors.New("webhooks: the event can't be written as JSON")
	}
	return string(body), nil
}

// resultData returns the data of the event of an after point, whose handlers
// got result. A receiver's code depends on its keys: add to them, and never
// rename or remove one. Each kind of result has its own:
//
//   - a user: "user", and "changed" for an update (userData)
//   - a session: "session" (sessionData)
//   - a token: "token" (tokenData)
//   - a sign-in: "user", "session", and "method"
//   - any other result, or none: "subject" (subjectData)
//
// Every value is picked by name. A field added to a model or a result later
// stays in the process until someone adds it here. values are the operation's
// (core.HookContext.Values).
func (p *Plugin) resultData(point core.HookPoint, values behemoth.M, result any) (behemoth.M, error) {
	if v := reflect.ValueOf(result); v.Kind() == reflect.Pointer && v.IsNil() {
		result = nil
	}
	switch r := result.(type) {
	case *models.User:
		user, err := p.public.Of(r)
		if err != nil {
			return nil, err
		}
		data := behemoth.M{"user": user}
		if point == hooks.HookUserUpdated {
			// Private columns too: their names say what changed, and their
			// values are not in the public view.
			changed, _ := values[hooks.HookValueColumns].([]string)
			data["changed"] = append([]string{}, changed...) // a list also when it is empty
		}
		return data, nil
	case *models.Session:
		return behemoth.M{"session": sessionData(r)}, nil
	case *models.Token:
		return behemoth.M{"token": tokenData(r)}, nil
	case *core.SignInResult:
		if r.User == nil || r.Session == nil {
			break
		}
		user, err := p.public.Of(r.User)
		if err != nil {
			return nil, err
		}
		return behemoth.M{"user": user, "session": sessionData(r.Session), "method": r.Method}, nil
	}
	return behemoth.M{"subject": subjectData(result, values)}, nil
}

// failureData returns the data of the event of a failed point:
//
//   - "code": why the operation failed (core.FailureReason.Code)
//   - "cause_code": the code of the error behind it, such as that of the
//     handler that rejected the operation. "" when there is none
//   - "subject": what the operation was about (subjectData)
//   - "metadata": what was attempted, such as the email address of a sign-in,
//     without the values that name a credential
func (p *Plugin) failureData(values behemoth.M, reason core.FailureReason) (behemoth.M, error) {
	metadata, err := visible(reason.Metadata, p.redacts)
	if err != nil {
		return nil, err
	}
	causeCode := ""
	if cause, ok := errors.AsType[*errs.DomainError](reason.Cause); ok {
		causeCode = cause.Code
	}
	subject := subjectData(nil, values)
	if reason.SubjectID != "" {
		subject = behemoth.M{"type": reason.SubjectType, "id": reason.SubjectID}
	}
	return behemoth.M{"code": reason.Code, "cause_code": causeCode, "subject": subject, "metadata": metadata.payload}, nil
}

// sessionData returns what an event says about a session. A session that waits
// for a second factor has the state "pending". "revoked_reason" is "" for a
// session that isn't revoked.
func sessionData(s *models.Session) behemoth.M {
	return behemoth.M{
		"id": s.ID, "user_id": s.UserID, "state": string(s.State), "expires_at": s.ExpiresAt.UTC(), "revoked_reason": s.RevokedReason,
	}
}

// tokenData returns what an event says about a token. "expires_at" is null for
// a token that doesn't expire.
func tokenData(t *models.Token) behemoth.M {
	data := behemoth.M{"id": t.ID, "kind": string(t.Kind), "subject": "", "expires_at": nil}
	if t.Subject != nil {
		data["subject"] = fmt.Sprint(t.Subject)
	}
	if !t.ExpiresAt.IsZero() {
		data["expires_at"] = t.ExpiresAt.UTC()
	}
	return data
}

// subjectData returns the "type" and the "id" of what result is about: a
// table's name and a row's id, as in an audit event. For a result that doesn't
// say, it is the operation's user, and nil (null in the body) without one.
func subjectData(result any, values behemoth.M) any {
	var kind, id string
	switch r := result.(type) {
	case core.AuditSubject:
		kind, id = r.AuditSubject()
	case behemoth.Model:
		kind, id = r.SchemaName(), fmt.Sprint(r.PrimaryKeyField())
	}
	if id == "" {
		kind = models.UserTable
		if user := values[hooks.HookValueUserID]; user != nil {
			id = fmt.Sprint(user)
		}
	}
	if id == "" {
		return nil
	}
	return behemoth.M{"type": kind, "id": id}
}
