package plugins_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
	"github.com/go-behemoth/behemoth/plugins/username"
	"github.com/go-behemoth/behemoth/telemetry"
)

// auditedColumns returns the stored user.updated events of a user, each as
// the columns it names, oldest first. Every event has to name the admin of
// asAdmin as its actor, and hold nothing but the names.
func auditedColumns(t *testing.T, ac *core.AuthContext, userID string) [][]any {
	t.Helper()
	page, err := ac.Store.QueryAuditEvents(t.Context(), telemetry.AuditFilter{
		Types: []string{telemetry.AuditUserUpdated}, SubjectType: models.UserTable, SubjectID: userID,
	})
	require.NoError(t, err)
	var columns [][]any
	for i := len(page.Events) - 1; i >= 0; i-- {
		event := page.Events[i]
		assert.Equal(t, telemetry.ActorSystem, event.ActorType)
		assert.Equal(t, "test-admin", event.ActorID)
		assert.Len(t, event.Metadata, 1, "the names, without the values: %v", event.Metadata)
		names, ok := event.Metadata[hooks.HookValueColumns].([]any)
		require.True(t, ok, "the event names its columns: %v", event.Metadata)
		columns = append(columns, names)
	}
	return columns
}

// The audit log says that an admin changed a username or a phone number, for
// a value that is set and for one that is removed. A refused call changes
// nothing and records nothing.
func TestAdminChangesOfAUserAreAuditedByColumn(t *testing.T) {
	ctx := context.Background()

	t.Run("username", func(t *testing.T) {
		app := bootUsernames(t, username.Options{}, nil)
		user := &models.User{Email: "ada@example.com"}
		require.NoError(t, app.ac.Store.CreateUser(ctx, user))
		for _, name := range []string{"Ada", ""} {
			_, err := app.names.SetUsername(asAdmin(ctx), user.ID, name)
			require.NoError(t, err)
		}
		_, err := app.names.SetUsername(asAdmin(ctx), user.ID, "no spaces")
		require.Error(t, err)

		both := []any{username.DisplayColumn.Name, username.Column.Name}
		assert.Equal(t, [][]any{both, both}, auditedColumns(t, app.ac, user.ID))
	})

	t.Run("phone number", func(t *testing.T) {
		app := bootPhones(t, phonenumber.Options{}, nil)
		user := &models.User{Email: "ada@example.com"}
		require.NoError(t, app.ac.Store.CreateUser(ctx, user))
		for _, number := range []string{adaNumber, ""} {
			_, err := app.phones.SetPhoneNumber(asAdmin(ctx), user.ID, number)
			require.NoError(t, err)
		}
		_, err := app.phones.SetPhoneNumber(asAdmin(ctx), user.ID, "0911234567")
		require.Error(t, err)

		column := []any{phonenumber.Column.Name}
		assert.Equal(t, [][]any{column, column}, auditedColumns(t, app.ac, user.ID))
	})
}

// The columns are the ones that are written, after the handlers on
// data.user.beforeUpdate changed them, and a handler on data.user.updated
// reads the same list.
func TestAuditedColumnsAreTheOnesWritten(t *testing.T) {
	ctx := context.Background()
	var seen any
	app := bootUsernames(t, username.Options{}, func(reg core.HookRegistry) error {
		if err := reg.OnBefore(hooks.HookUserBeforeUpdate, func(_ *core.HookContext, changes behemoth.M) (behemoth.M, error) {
			delete(changes, models.UserLastname)
			changes[models.UserImageURL] = "https://example.com/ada.png"
			return changes, nil
		}, nil); err != nil {
			return err
		}
		return reg.OnAfter(hooks.HookUserUpdated, func(hctx *core.HookContext, _ any) error {
			seen = hctx.Values[hooks.HookValueColumns]
			return nil
		}, nil)
	})
	user := &models.User{Email: "ada@example.com"}
	require.NoError(t, app.ac.Store.CreateUser(ctx, user))

	_, err := app.ac.Store.UpdateUser(asAdmin(ctx), user.ID, behemoth.M{models.UserLastname: "Lovelace", models.UserFirstname: "Ada"})
	require.NoError(t, err)
	assert.Equal(t, [][]any{{models.UserFirstname, models.UserImageURL}}, auditedColumns(t, app.ac, user.ID))
	assert.Equal(t, []string{models.UserFirstname, models.UserImageURL}, seen)
}

// lostSessions is a Database that fails every update of a session while on
// is set, so that ending a user's sessions fails.
type lostSessions struct {
	behemoth.Database
	on *atomic.Bool
}

func (d lostSessions) UpdateOne(ctx context.Context, m behemoth.Model, expr clause.Expression, updates behemoth.M) error {
	if m.SchemaName() == models.SessionTable && d.on.Load() {
		return errs.NewDatabaseError("lostSessions", errors.New("connection reset by peer"))
	}
	return d.Database.UpdateOne(ctx, m, expr, updates)
}

// SetPassword is audited under the caller, for a user without a session as
// for one with sessions, and also when the password changed and ending the
// sessions then failed. A refused call, and SetPasswordUnchecked, whose
// caller has points of its own, record nothing.
func TestSetPasswordIsAudited(t *testing.T) {
	ctx := context.Background()
	var sessionsFail atomic.Bool
	var handled []string
	app, user := bootResetPlugin(t, emailpassword.Options{}, core.TokenConfig{}, resetDBParams,
		func(db behemoth.Database) behemoth.Database { return lostSessions{Database: db, on: &sessionsFail} }, nil,
		func(reg core.HookRegistry) error {
			return reg.OnAfter(emailpassword.HookPasswordAfterSet, func(_ *core.HookContext, result any) error {
				handled = append(handled, result.(*models.User).ID)
				return nil
			}, nil)
		})
	events := func() []telemetry.AuditEvent {
		return app.rec.Audit.OfType(string(emailpassword.HookPasswordAfterSet))
	}

	for name, call := range map[string]func() error{
		"weak password": func() error { _, err := app.plugin.SetPassword(asAdmin(ctx), user.ID, "x"); return err },
		"unknown user":  func() error { _, err := app.plugin.SetPassword(asAdmin(ctx), "nobody", resetNewPassword); return err },
		"no permission": func() error { _, err := app.plugin.SetPassword(ctx, user.ID, resetNewPassword); return err },
	} {
		require.Error(t, call(), name)
		assert.Empty(t, events(), name)
	}
	_, err := app.plugin.SetPasswordUnchecked(ctx, user.ID, resetNewPassword)
	require.NoError(t, err)
	assert.Empty(t, events(), "the unchecked step")

	_, err = app.plugin.SetPassword(asAdmin(ctx), user.ID, resetNewPassword)
	require.NoError(t, err)
	require.Len(t, events(), 1)
	event := events()[0]
	assert.Equal(t, telemetry.OutcomeSuccess, event.Outcome)
	assert.Equal(t, telemetry.ActorSystem, event.ActorType)
	assert.Equal(t, "test-admin", event.ActorID)
	assert.Equal(t, models.UserTable, event.SubjectType)
	assert.Equal(t, user.ID, event.SubjectID)
	assert.Empty(t, event.Metadata)

	_, err = app.signIn(resetNewPassword)
	require.NoError(t, err)
	sessionsFail.Store(true)
	_, err = app.plugin.SetPassword(asAdmin(ctx), user.ID, resetOldPassword)
	require.ErrorContains(t, err, "the password was set")
	assert.Len(t, events(), 2, "the password changed, so the event is there")
	assert.Equal(t, []string{user.ID, user.ID}, handled)

	sessionsFail.Store(false)
	_, err = app.signIn(resetOldPassword)
	require.NoError(t, err, "the second password is the stored one")
}
