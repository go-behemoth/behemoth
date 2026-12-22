package plugins_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// changeOptions turns the email change flow on.
func changeOptions() emailverification.Options {
	return emailverification.Options{
		ChangeLinkURL: "https://app.example.com/auth/change-email",
		RevertLinkURL: "https://app.example.com/auth/undo-email-change",
	}
}

// verifiedUser creates a user whose email is verified, so nothing is sent
// for it, and a session for that user.
func (app *verificationApp) verifiedUser(t *testing.T, email string) (user *models.User, rawSession string) {
	t.Helper()
	ctx := context.Background()
	user = &models.User{Email: email, EmailVerified: true}
	require.NoError(t, app.ac.Store.CreateUser(ctx, user))
	_, rawSession, err := app.ac.SessionManager.Create(ctx, user.ID, core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	return user, rawSession
}

// mails waits until n messages have been sent in all and returns them. A
// change request's notice is sent before the request returns and its
// confirmation in the background, so the notice comes first.
func (app *verificationApp) mails(t *testing.T, n int) []core.MailMessage {
	t.Helper()
	require.Eventually(t, func() bool { return app.outbox.count() >= n }, 5*time.Second, time.Millisecond, "message %d was not sent", n)
	app.outbox.mu.Lock()
	defer app.outbox.mu.Unlock()
	require.Len(t, app.outbox.links, n)
	return slices.Clone(app.outbox.links)
}

// requestChange asks for a change and returns the notice and the
// confirmation it sent, which are messages n-1 and n.
func (app *verificationApp) requestChange(t *testing.T, userID, newEmail string, n int) (notice, confirm core.MailMessage) {
	t.Helper()
	result, err := app.plugin.RequestChange(actingFor(context.Background(), userID), emailverification.ChangeRequest{NewEmail: newEmail})
	require.NoError(t, err)
	require.True(t, result.Sent, result.Reason)
	msgs := app.mails(t, n)
	return msgs[n-2], msgs[n-1]
}

func (app *verificationApp) emailOf(t *testing.T, userID string) string {
	t.Helper()
	user, err := app.ac.Store.FindUserByID(context.Background(), userID)
	require.NoError(t, err)
	return user.Email
}

func (app *verificationApp) sessionWorks(rawSession string) bool {
	_, err := app.ac.SessionManager.Validate(context.Background(), rawSession)
	return err == nil
}

func changeError(err error, category errs.Category, code string) bool {
	de, ok := errors.AsType[*errs.DomainError](err)
	return ok && de.Category == category && de.Code == code
}

func invalidChangeLink(err error) bool {
	return changeError(err, errs.CategoryUnauthorized, emailverification.ErrorCodeInvalidChangeLink)
}

func emailTaken(err error) bool {
	return changeError(err, errs.CategoryConflict, emailverification.ErrorCodeEmailTaken)
}

// A change request leaves the address alone and sends two messages. The
// link at the new address applies the change, and the link at the old one
// undoes it afterwards and ends the user's sessions.
func TestEmailChangeConfirmAndRevert(t *testing.T) {
	ctx := context.Background()
	app := bootVerification(t, changeOptions())
	user, rawSession := app.verifiedUser(t, "ada@example.com")

	result, err := app.plugin.RequestChange(actingFor(ctx, user.ID), emailverification.ChangeRequest{
		NewEmail: " Ada@New.example.com ", RedirectURL: "/settings", Metadata: behemoth.M{"locale": "fr"},
	})
	require.NoError(t, err)
	assert.True(t, result.Sent)
	assert.Equal(t, "ada@example.com", result.OldEmail)
	assert.Equal(t, "ada@new.example.com", result.NewEmail)

	msgs := app.mails(t, 2)
	notice, confirm := msgs[0], msgs[1]
	addresses := behemoth.M{emailverification.DataOldEmail: "ada@example.com", emailverification.DataNewEmail: "ada@new.example.com"}

	assert.Equal(t, core.MailEmailChangeNotice, notice.Kind)
	assert.Equal(t, "ada@example.com", notice.To, "the notice goes to the address the account has")
	assert.True(t, strings.HasPrefix(notice.URL, "https://app.example.com/auth/undo-email-change?token="), notice.URL)
	assert.Equal(t, addresses, notice.Data)
	assert.Equal(t, behemoth.M{"locale": "fr"}, notice.Metadata)
	assert.WithinDuration(t, time.Now().Add(emailverification.DefaultRevertTTL), notice.ExpiresAt, time.Minute)

	assert.Equal(t, core.MailEmailChange, confirm.Kind)
	assert.Equal(t, "ada@new.example.com", confirm.To, "the confirmation goes to the address asked for")
	assert.True(t, strings.HasPrefix(confirm.URL, "https://app.example.com/auth/change-email?token="), confirm.URL)
	assert.Equal(t, addresses, confirm.Data)
	assert.WithinDuration(t, time.Now().Add(emailverification.DefaultChangeTTL), confirm.ExpiresAt, time.Minute)
	assert.Equal(t, confirm.ExpiresAt, result.ExpiresAt)

	assert.Equal(t, "ada@example.com", app.emailOf(t, user.ID), "nothing changes until the new address confirms")

	changed, err := app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirm.Token})
	require.NoError(t, err)
	assert.Equal(t, "ada@new.example.com", changed.User.Email)
	assert.True(t, changed.User.EmailVerified, "the link showed who controls the new address")
	assert.Equal(t, "/settings", changed.RedirectURL)
	assert.True(t, app.sessionWorks(rawSession), "a confirmed change leaves the sessions alone")
	_, err = app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirm.Token})
	assert.True(t, invalidChangeLink(err), "a confirmation works once: %v", err)

	reverted, err := app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: notice.Token})
	require.NoError(t, err)
	assert.Equal(t, "ada@example.com", reverted.Email)
	assert.True(t, reverted.EmailVerified)
	assert.Equal(t, "ada@example.com", app.emailOf(t, user.ID))
	assert.False(t, app.sessionWorks(rawSession), "undoing a change ends every session")
	_, err = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: notice.Token})
	assert.True(t, invalidChangeLink(err), "a revert works once: %v", err)

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 2, app.outbox.count(), "neither write sent a verification link: both addresses were confirmed by a link")

	for _, point := range []core.HookPoint{
		emailverification.HookChangeRequestAfter, emailverification.HookChangeConfirmAfter, emailverification.HookChangeRevertAfter,
	} {
		events := app.rec.Audit.OfType(string(point))
		require.Len(t, events, 1, point)
		assert.Equal(t, user.ID, events[0].SubjectID, point)
	}
	refused := app.rec.Audit.OfType(string(emailverification.HookChangeRevertFailed))
	require.Len(t, refused, 1)
	assert.Equal(t, "invalid_link", refused[0].Metadata["code"])
}

// Before the new address confirms, the notice's link drops the pending
// change. A new request replaces the pending one, and a revert ends the
// revert links issued after it.
func TestEmailChangeRevertBeforeConfirm(t *testing.T) {
	ctx := context.Background()
	app := bootVerification(t, changeOptions())
	user, rawSession := app.verifiedUser(t, "ada@example.com")

	firstNotice, firstConfirm := app.requestChange(t, user.ID, "ada@one.example.com", 2)
	secondNotice, secondConfirm := app.requestChange(t, user.ID, "ada@two.example.com", 4)
	_, err := app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: firstConfirm.Token})
	assert.True(t, invalidChangeLink(err), "the second request replaced the first: %v", err)

	kept, err := app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: firstNotice.Token})
	require.NoError(t, err)
	assert.Equal(t, "ada@example.com", kept.Email, "there was nothing to put back")
	assert.False(t, app.sessionWorks(rawSession), "the sessions end all the same")

	_, err = app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: secondConfirm.Token})
	assert.True(t, invalidChangeLink(err), "the pending change was dropped: %v", err)
	_, err = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: secondNotice.Token})
	assert.True(t, invalidChangeLink(err), "a revert link issued after the one that was used: %v", err)
	assert.Equal(t, "ada@example.com", app.emailOf(t, user.ID))
}

// After two changes in a row, the link at the older address wins: it puts
// its address back whatever happened since, and the link at the address in
// between can't undo that. Used first, the newer link does not end the
// older one.
func TestEmailChangeOlderRevertLinkWins(t *testing.T) {
	ctx := context.Background()
	// The account goes from A to B to C. The first return value is the
	// link sent to A, the second the one sent to B.
	changedTwice := func(t *testing.T) (app *verificationApp, userID, linkAtA, linkAtB string) {
		app = bootVerification(t, changeOptions())
		user, _ := app.verifiedUser(t, "a@example.com")
		noticeA, confirmB := app.requestChange(t, user.ID, "b@example.com", 2)
		_, err := app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirmB.Token})
		require.NoError(t, err)
		noticeB, confirmC := app.requestChange(t, user.ID, "c@example.com", 4)
		assert.Equal(t, "b@example.com", noticeB.To)
		_, err = app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirmC.Token})
		require.NoError(t, err)
		require.Equal(t, "c@example.com", app.emailOf(t, user.ID))
		return app, user.ID, noticeA.Token, noticeB.Token
	}

	t.Run("the older link first", func(t *testing.T) {
		app, userID, linkAtA, linkAtB := changedTwice(t)
		restored, err := app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: linkAtA})
		require.NoError(t, err)
		assert.Equal(t, "a@example.com", restored.Email, "back to the first address, past the one in between")
		_, err = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: linkAtB})
		assert.True(t, invalidChangeLink(err), "the link at B can't take the account back: %v", err)
		assert.Equal(t, "a@example.com", app.emailOf(t, userID))
	})

	t.Run("the newer link first", func(t *testing.T) {
		app, userID, linkAtA, linkAtB := changedTwice(t)
		restored, err := app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: linkAtB})
		require.NoError(t, err)
		assert.Equal(t, "b@example.com", restored.Email)
		restored, err = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: linkAtA})
		require.NoError(t, err, "using the link at B did not end the older link at A")
		assert.Equal(t, "a@example.com", restored.Email)
		assert.Equal(t, "a@example.com", app.emailOf(t, userID))
	})
}

// changedTwice changes a new account from a@ to b@ to c@, and returns the
// revert link sent to a@ and the one sent to b@.
func (app *verificationApp) changedTwice(t *testing.T) (userID, linkAtA, linkAtB string) {
	t.Helper()
	ctx := context.Background()
	user, _ := app.verifiedUser(t, "a@example.com")
	noticeA, confirmB := app.requestChange(t, user.ID, "b@example.com", 2)
	_, err := app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirmB.Token})
	require.NoError(t, err)
	noticeB, confirmC := app.requestChange(t, user.ID, "c@example.com", 4)
	_, err = app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirmC.Token})
	require.NoError(t, err)
	require.Equal(t, "c@example.com", app.emailOf(t, user.ID))
	return user.ID, noticeA.Token, noticeB.Token
}

// A confirm that read the account before the owner's revert, and writes
// after it, is refused: the address the revert put back stays. The revert
// runs in the gap between the confirm's lookup of the user and its write.
func TestEmailChangeConfirmCannotUndoARevert(t *testing.T) {
	ctx := context.Background()
	app := bootVerification(t, changeOptions())
	user, _ := app.verifiedUser(t, "a@example.com")
	noticeA, confirmB := app.requestChange(t, user.ID, "b@example.com", 2)
	_, err := app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirmB.Token})
	require.NoError(t, err)
	_, confirmC := app.requestChange(t, user.ID, "c@example.com", 4)

	var reverted *models.User
	var revertErr error
	app.gap.open(models.UserID, user.ID, false, func() {
		reverted, revertErr = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: noticeA.Token})
	})
	_, err = app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirmC.Token})
	require.NoError(t, revertErr, "the revert ran in the gap")
	require.NotNil(t, reverted)
	assert.Equal(t, "a@example.com", reverted.Email)
	assert.True(t, invalidChangeLink(err), "the confirm decided from an address the revert replaced: %v", err)
	assert.Equal(t, "a@example.com", app.emailOf(t, user.ID), "the revert's address stays")
}

// A revert by a newer link that read the account before a revert by an
// older link, and writes after it, is refused: the older link's address
// stays. The older revert runs in the gap after the newer one has used its
// link and looked the user up.
func TestEmailChangeNewerRevertCannotUndoAnOlderOne(t *testing.T) {
	ctx := context.Background()
	app := bootVerification(t, changeOptions())
	userID, linkAtA, linkAtB := app.changedTwice(t)

	var restored *models.User
	var olderErr error
	app.gap.open(models.UserID, userID, false, func() {
		restored, olderErr = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: linkAtA})
	})
	_, err := app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: linkAtB})
	require.NoError(t, olderErr, "the older revert ran in the gap")
	require.NotNil(t, restored)
	assert.Equal(t, "a@example.com", restored.Email)
	assert.True(t, invalidChangeLink(err), "the older link ended the newer one while it ran: %v", err)
	assert.Equal(t, "a@example.com", app.emailOf(t, userID), "the older link's address stays")
}

// After a change, the old address is kept for the account while the link
// sent to it works. A sign-up with it is refused as one with a taken address
// is, and so is another account's change to it, by the flow or by a direct
// write. The link then puts the address back.
func TestEmailChangeKeepsTheOldAddress(t *testing.T) {
	ctx := context.Background()
	app := bootVerification(t, changeOptions())
	user, _ := app.verifiedUser(t, "ada@example.com")
	other, _ := app.verifiedUser(t, "grace@example.com")
	notice, confirm := app.requestChange(t, user.ID, "ada@new.example.com", 2)
	_, err := app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirm.Token})
	require.NoError(t, err)

	_, err = app.passwords.SignUp(ctx, emailpassword.SignUpRequest{Email: "Ada@example.com", Password: "correct horse"})
	assert.True(t, changeError(err, errs.CategoryConflict, emailpassword.ErrorCodeEmailTaken), "a sign-up with the old address: %v", err)
	taken, err := app.plugin.RequestChange(actingFor(ctx, other.ID), emailverification.ChangeRequest{NewEmail: "ada@example.com"})
	require.NoError(t, err)
	assert.Equal(t, &emailverification.ChangeResult{Reason: emailverification.ReasonEmailTaken}, taken, "another account's change to it")
	_, err = app.ac.Store.UpdateUser(ctx, other.ID, behemoth.M{models.UserEmail: "ada@example.com"})
	assert.True(t, changeError(err, errs.CategoryConflict, "email_taken"), "a direct write of it: %v", err)
	assert.Equal(t, "grace@example.com", app.emailOf(t, other.ID))

	restored, err := app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: notice.Token})
	require.NoError(t, err)
	assert.Equal(t, "ada@example.com", restored.Email, "the link puts the address back")
	_, err = app.ac.Store.FindReservedValue(ctx, models.UserEmail, "ada@example.com")
	assert.True(t, errs.IsNotFound(err), "the account holds the address again, so its reservation is gone: %v", err)
}

// The old address stays the account's own, and its reservation ends when
// the link at it can no longer put it back.
func TestEmailChangeReservationEnds(t *testing.T) {
	ctx := context.Background()
	signUp := func(app *verificationApp, email string) error {
		_, err := app.passwords.SignUp(ctx, emailpassword.SignUpRequest{Email: email, Password: "correct horse"})
		return err
	}
	changed := func(t *testing.T) (*verificationApp, *models.User) {
		app := bootVerification(t, changeOptions())
		user, _ := app.verifiedUser(t, "ada@example.com")
		_, confirm := app.requestChange(t, user.ID, "ada@new.example.com", 2)
		_, err := app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirm.Token})
		require.NoError(t, err)
		return app, user
	}

	t.Run("the account changes back to it", func(t *testing.T) {
		app, user := changed(t)
		_, confirm := app.requestChange(t, user.ID, "ada@example.com", 4)
		back, err := app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirm.Token})
		require.NoError(t, err, "the reservation does not refuse its own account")
		assert.Equal(t, "ada@example.com", back.User.Email)
	})

	t.Run("its time is up", func(t *testing.T) {
		app, _ := changed(t)
		require.NoError(t, app.ac.DB.UpdateMany(ctx, &models.ReservedValue{},
			clause.Expression{Conditions: []clause.Condition{{Field: models.ReservedValueValue, Operator: clause.OpEqual, Value: "ada@example.com"}}},
			behemoth.M{models.ReservedValueExpiresAt: time.Now().UTC().Add(-time.Minute)}))
		assert.NoError(t, signUp(app, "ada@example.com"), "an expired reservation refuses nothing")
	})

	t.Run("the account is deleted", func(t *testing.T) {
		app, user := changed(t)
		require.NoError(t, app.ac.Store.DeleteUser(ctx, user.ID))
		_, err := app.ac.Store.FindReservedValue(ctx, models.UserEmail, "ada@example.com")
		assert.True(t, errs.IsNotFound(err), "the reservation goes with the account: %v", err)
		assert.NoError(t, signUp(app, "ada@example.com"))
	})

	t.Run("an older link ends a newer one", func(t *testing.T) {
		app := bootVerification(t, changeOptions())
		_, linkAtA, _ := app.changedTwice(t)
		_, err := app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: linkAtA})
		require.NoError(t, err)
		assert.NoError(t, signUp(app, "b@example.com"), "the link at b@ was revoked, so b@ is free")
		assert.NoError(t, signUp(app, "c@example.com"), "c@ was never reserved")
	})
}

// An address that belongs to another account: at the request nothing goes
// to it, at the confirm and at the revert the write is refused. At the
// revert it takes a write that bypassed the old address's reservation.
func TestEmailChangeToAnAddressThatIsTaken(t *testing.T) {
	ctx := context.Background()
	app := bootVerification(t, changeOptions())
	user, _ := app.verifiedUser(t, "ada@example.com")
	app.verifiedUser(t, "grace@example.com")

	taken, err := app.plugin.RequestChange(actingFor(ctx, user.ID), emailverification.ChangeRequest{NewEmail: "Grace@example.com"})
	require.NoError(t, err)
	assert.Equal(t, &emailverification.ChangeResult{Reason: emailverification.ReasonEmailTaken}, taken)
	assert.Empty(t, app.rec.Audit.OfType(string(emailverification.HookChangeRequestAfter)), "no confirmation went out")
	assert.Empty(t, app.rec.Logger.At(slog.LevelError), "a taken address is not a failure")
	msgs := app.mails(t, 1)
	assert.Equal(t, core.MailEmailChangeNotice, msgs[0].Kind, "the account's own address is still told")
	failed := app.rec.Audit.OfType(string(emailverification.HookChangeRequestFailed))
	require.Len(t, failed, 1)
	assert.Equal(t, "email_taken", failed[0].Metadata["code"])

	// Free at the request, taken before the confirm.
	_, confirm := app.requestChange(t, user.ID, "ada@new.example.com", 3)
	app.verifiedUser(t, "ada@new.example.com")
	_, err = app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirm.Token})
	assert.True(t, emailTaken(err), "%v", err)
	assert.Equal(t, "ada@example.com", app.emailOf(t, user.ID))

	// The old address is taken after a change went through, by a write
	// that its reservation did not stop.
	notice, confirm := app.requestChange(t, user.ID, "ada@third.example.com", 5)
	_, err = app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: confirm.Token})
	require.NoError(t, err)
	require.NoError(t, app.ac.DB.DeleteMany(ctx, &models.ReservedValue{}, clause.Expression{Conditions: []clause.Condition{
		{Field: models.ReservedValueValue, Operator: clause.OpEqual, Value: "ada@example.com"},
	}}))
	app.verifiedUser(t, "ada@example.com")
	_, rawSession, err := app.ac.SessionManager.Create(ctx, user.ID, core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	_, err = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: notice.Token})
	assert.True(t, emailTaken(err), "%v", err)
	assert.Equal(t, "ada@third.example.com", app.emailOf(t, user.ID), "the old address could not be put back")
	assert.False(t, app.sessionWorks(rawSession), "the sessions end all the same")
}

// A change whose notice can't be handed to the mail sender does not start.
func TestEmailChangeNeedsItsNotice(t *testing.T) {
	ctx := context.Background()
	app := bootVerification(t, changeOptions())
	user, _ := app.verifiedUser(t, "ada@example.com")

	down := errors.New("smtp down")
	app.outbox.mu.Lock()
	app.outbox.err = down
	app.outbox.mu.Unlock()
	_, err := app.plugin.RequestChange(actingFor(ctx, user.ID), emailverification.ChangeRequest{NewEmail: "ada@new.example.com"})
	assert.ErrorIs(t, err, down, "the request waits for the notice and reports its failure")
	app.outbox.mu.Lock()
	app.outbox.err = nil
	app.outbox.mu.Unlock()

	time.Sleep(50 * time.Millisecond)
	msgs := app.mails(t, 1)
	assert.Equal(t, core.MailEmailChangeNotice, msgs[0].Kind, "no confirmation was sent to the new address")
	_, err = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: msgs[0].Token})
	assert.True(t, invalidChangeLink(err), "the link of the notice that was not sent is revoked: %v", err)
	failed := app.rec.Audit.OfType(string(emailverification.HookChangeRequestFailed))
	require.Len(t, failed, 1)
	assert.Equal(t, "notice_failed", failed[0].Metadata["code"])
}

// Once the notice is out, a confirmation that can't be issued is a result
// and not an error: it can only happen for an address that is free. Its
// cause is logged, and the route answers as it does for a taken address.
func TestEmailChangeReportsAnUnsentConfirmationInItsResult(t *testing.T) {
	ctx := context.Background()
	vetoed := errs.NewForbidden("test handler", "vetoed", "no changes today")
	var failed []core.FailureReason
	app := bootVerification(t, changeOptions(), func(cfg *engine.BootConfig) {
		cfg.Hooks = func(reg core.HookRegistry) error {
			return errors.Join(
				reg.OnBefore(hooks.HookTokenBeforeIssue, func(_ *core.HookContext, payload behemoth.M) (behemoth.M, error) {
					if fmt.Sprint(payload["kind"]) == string(emailverification.TokenKindEmailChange) {
						return nil, vetoed
					}
					return nil, nil
				}, nil),
				reg.OnFailed(emailverification.HookChangeRequestFailed, func(_ *core.HookContext, reason core.FailureReason) error {
					failed = append(failed, reason)
					return nil
				}, nil),
			)
		}
	})
	user, rawSession := app.verifiedUser(t, "ada@example.com")
	app.verifiedUser(t, "grace@example.com")

	result, err := app.plugin.RequestChange(actingFor(ctx, user.ID), emailverification.ChangeRequest{NewEmail: "ada@new.example.com"})
	require.NoError(t, err)
	assert.Equal(t, &emailverification.ChangeResult{Reason: emailverification.ReasonIssueFailed}, result)
	assert.Equal(t, core.MailEmailChangeNotice, app.mails(t, 1)[0].Kind)
	require.Len(t, failed, 1)
	assert.Equal(t, "issue_failed", failed[0].Code)
	assert.ErrorIs(t, failed[0].Cause, vetoed)
	logged := app.rec.Logger.At(slog.LevelError)
	require.Len(t, logged, 1)
	assert.Contains(t, fmt.Sprint(logged[0]), vetoed.Error())
	assert.Empty(t, app.rec.Audit.OfType(string(emailverification.HookChangeRequestAfter)), "no confirmation went out")

	change := app.mounted["/api/auth"+emailverification.PathChange]
	free := callAs(t, app.ac, change, `{"email":"ada@new.example.com"}`, rawSession)
	taken := callAs(t, app.ac, change, `{"email":"grace@example.com"}`, rawSession)
	assert.Equal(t, http.StatusOK, free.Code)
	assert.Equal(t, taken.Code, free.Code)
	assert.Equal(t, taken.Body.String(), free.Body.String())
}

// callAs invokes a mounted route the way call does, with a session token.
func callAs(t *testing.T, ac *core.AuthContext, route httpapi.Route, body, rawSession string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, route.Path, strings.NewReader(body))
	if rawSession != "" {
		req.Header.Set("Authorization", "Bearer "+rawSession)
	}
	rctx := &httpapi.RequestContext{Request: req, Response: httpapi.NewResponseRecorder(), Values: behemoth.M{}, Auth: ac}
	rctx.Ctx = httpapi.ContextWithRequest(req.Context(), rctx)
	err := route.Handler(rctx)
	w := httptest.NewRecorder()
	if err != nil {
		status, body := (&httpapi.DefaultErrorMapper{}).Map(err)
		w.Code = status
		require.NoError(t, json.NewEncoder(w.Body).Encode(body))
		return w
	}
	rctx.Response.Flush(w)
	return w
}

// The request route needs a session that signed in recently, and answers
// the same for an address that is taken. The confirm and revert routes take
// the token from a mailbox and need no session.
func TestEmailChangeRoutes(t *testing.T) {
	ctx := context.Background()
	opts := changeOptions()
	opts.ChangeLimit = core.Limit{Max: 20, Window: time.Minute}
	app := bootVerification(t, opts)
	change := app.mounted["/api/auth"+emailverification.PathChange]
	confirm := app.mounted["/api/auth"+emailverification.PathChangeConfirm]
	revert := app.mounted["/api/auth"+emailverification.PathChangeRevert]
	require.NotNil(t, change.Handler)
	require.NotNil(t, confirm.Handler)
	require.NotNil(t, revert.Handler)

	user, rawSession := app.verifiedUser(t, "ada@example.com")
	app.verifiedUser(t, "grace@example.com")

	assert.Equal(t, http.StatusUnauthorized, callAs(t, app.ac, change, `{"email":"ada@new.example.com"}`, "").Code, "without a session")

	sent := callAs(t, app.ac, change, `{"email":"ada@new.example.com","redirect_url":"/settings"}`, rawSession)
	require.Equal(t, http.StatusOK, sent.Code, sent.Body.String())
	msgs := app.mails(t, 2)
	notice, link := msgs[0], msgs[1]
	assert.Equal(t, user.ID, link.User.ID, "the user is the session's")

	taken := callAs(t, app.ac, change, `{"email":"grace@example.com"}`, rawSession)
	assert.Equal(t, sent.Code, taken.Code)
	assert.Equal(t, sent.Body.String(), taken.Body.String(), "the response does not tell that the address has an account")

	for body, reason := range map[string]string{
		`{"email":"not an email"}`:    "not an address",
		`{"email":"ADA@example.com"}`: "the address the account has",
		`{"email":"ada@other.example.com","redirect_url":"https://evil.example.com/"}`: "a redirect outside the trusted origins",
	} {
		assert.Equal(t, http.StatusBadRequest, callAs(t, app.ac, change, body, rawSession).Code, reason)
	}

	presentingStale(t, ctx, app.ac, rawSession)
	require.True(t, app.sessionWorks(rawSession))
	stale := callAs(t, app.ac, change, `{"email":"ada@late.example.com"}`, rawSession)
	assert.Equal(t, http.StatusUnauthorized, stale.Code)
	assert.Contains(t, stale.Body.String(), errs.CodeSessionNotFresh)
	_, signedInAgain, err := app.ac.SessionManager.Create(ctx, user.ID, core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, callAs(t, app.ac, change, `{"email":"ada@late.example.com"}`, signedInAgain).Code, "signing in again makes a fresh session")
	msgs = app.mails(t, 5) // the taken address got a notice and no confirmation
	latest := msgs[4]
	assert.Equal(t, "ada@late.example.com", latest.To)

	assert.Equal(t, http.StatusBadRequest, call(t, app.ac, confirm, `{}`).Code, "a confirm without a token")
	w := call(t, app.ac, confirm, `{"token":"`+link.Token+`"}`)
	assert.Equal(t, http.StatusUnauthorized, w.Code, "the later request replaced this link")
	assert.Contains(t, w.Body.String(), emailverification.ErrorCodeInvalidChangeLink)

	w = call(t, app.ac, confirm, `{"token":"`+latest.Token+`"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		User models.User `json:"user"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "ada@late.example.com", body.User.Email)

	w = call(t, app.ac, revert, `{"token":"`+notice.Token+`"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"status":"reverted"}`, w.Body.String())
	assert.Equal(t, "ada@example.com", app.emailOf(t, user.ID))
	assert.False(t, app.sessionWorks(signedInAgain))
	assert.Equal(t, http.StatusUnauthorized, call(t, app.ac, revert, `{"token":"`+notice.Token+`"}`).Code)
}

// Change requests are limited per user, from any caller.
func TestEmailChangeRequestsAreLimitedPerUser(t *testing.T) {
	ctx := context.Background()
	opts := changeOptions()
	opts.ChangeLimit = core.Limit{Max: 2, Window: time.Minute}
	app := bootVerification(t, opts)
	user, _ := app.verifiedUser(t, "ada@example.com")
	other, _ := app.verifiedUser(t, "grace@example.com")

	app.requestChange(t, user.ID, "ada@one.example.com", 2)
	app.requestChange(t, user.ID, "ada@two.example.com", 4)
	_, err := app.plugin.RequestChange(actingFor(ctx, user.ID), emailverification.ChangeRequest{NewEmail: "ada@three.example.com"})
	assert.True(t, errs.IsCategory(err, errs.CategoryRateLimited), "the third request of the user: %v", err)
	app.requestChange(t, other.ID, "grace@new.example.com", 6)

	events := app.rec.Audit.OfType(telemetry.AuditRateLimitExceeded)
	require.Len(t, events, 1)
	assert.Equal(t, emailverification.RuleChangeUser, events[0].Metadata["rule"])
}

// The flow is off unless both of its pages are set, and one without the
// other stops Boot.
func TestEmailChangeIsOptIn(t *testing.T) {
	ctx := context.Background()
	app := bootVerification(t, emailverification.Options{})
	user, _ := app.verifiedUser(t, "ada@example.com")
	_, err := app.plugin.RequestChange(actingFor(ctx, user.ID), emailverification.ChangeRequest{NewEmail: "ada@new.example.com"})
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	_, err = app.plugin.ConfirmChange(ctx, emailverification.ConfirmChangeRequest{Token: "token"})
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	_, err = app.plugin.RevertChange(ctx, emailverification.RevertChangeRequest{Token: "token"})
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.Nil(t, app.mounted["/api/auth"+emailverification.PathChange].Handler, "its routes are not mounted")

	for name, opts := range map[string]emailverification.Options{
		"no revert page":           {ChangeLinkURL: "https://app.example.com/change"},
		"no change page":           {RevertLinkURL: "https://app.example.com/undo"},
		"a relative change page":   {ChangeLinkURL: "/change", RevertLinkURL: "https://app.example.com/undo"},
		"a negative revert window": {ChangeLinkURL: "https://app.example.com/change", RevertLinkURL: "https://app.example.com/undo", RevertTTL: -time.Hour},
	} {
		opts.LinkURL = "https://app.example.com/verify"
		prepared, err := engine.Prepare([]core.Plugin{emailverification.New(opts)}, engine.PrepareConfig{})
		require.NoError(t, err, name)
		_, err = testutils.Boot(t, ctx, prepared, app.ac.DB, engine.BootConfig{
			Crypto: crypto.Config{
				Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: strings.Repeat("ef", 32)}, Current: 1},
			},
			Mail: core.MailConfig{Sender: app.outbox},
		})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "emailverification", name)
	}
}
