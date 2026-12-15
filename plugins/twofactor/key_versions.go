package twofactor

import (
	"context"

	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/store"
)

// The plugin keeps values of both kinds that depend on a version of the
// master secret: TOTP secrets, sealed with Store.Seal, and recovery codes,
// hashed with a version's key.
var (
	_ core.SealedValuesPlugin = (*Plugin)(nil)
	_ core.HashedValuesPlugin = (*Plugin)(nil)
)

// purposeTOTPSecret is the purpose of a sealed TOTP secret, in secret and in
// pending_secret.
const purposeTOTPSecret = PluginName + ".totp_secret"

// SealPurposes lists the purpose of the TOTP secrets.
func (p *Plugin) SealPurposes() []string { return []string{purposeTOTPSecret} }

// Reseal moves the TOTP secrets sealed under version to the current version,
// in pending_secret and in secret, with Store.ResealColumn. A pending
// secret goes first: a confirmation moves it to secret, so a value that
// moves during the first column is read with the second. It returns the sum
// of both reports, and the error of the column that failed.
func (p *Plugin) Reseal(ctx context.Context, version int, opts store.ResealOptions) (store.ResealReport, error) {
	var report store.ResealReport
	if p.ac == nil {
		return report, errNotInitialized("twofactor.Reseal")
	}
	for _, column := range []string{colPendingSecret, colSecret} {
		columnReport, err := p.ac.Store.ResealColumn(ctx, &methodRow{}, column, version, opts, func(row map[string]any) store.SealBinding {
			userID, _ := row[colUserID].(string)
			return secretBinding(userID)
		})
		report.Add(columnReport)
		if err != nil {
			return report, err
		}
	}
	return report, nil
}

// CountHashed counts the recovery codes hashed under version that aren't
// used yet. A used code is never checked again, so it doesn't count.
func (p *Plugin) CountHashed(ctx context.Context, version int) ([]store.VersionCount, error) {
	if p.ac == nil {
		return nil, errNotInitialized("twofactor.CountHashed")
	}
	n, err := p.ac.Store.DB().Count(ctx, &recoveryCodeRow{}, unusedCodesUnder(version))
	if err != nil {
		return nil, err
	}
	return []store.VersionCount{{Table: RecoveryCodeTable, Column: colCodeHash, Count: int(n)}}, nil
}

// DropHashed deletes the recovery codes hashed under version that aren't
// used yet. Their users keep their methods, and generate new codes. A user
// whose only way through the second step was those codes has lost it, as
// after using them all.
func (p *Plugin) DropHashed(ctx context.Context, version int) error {
	if p.ac == nil {
		return errNotInitialized("twofactor.DropHashed")
	}
	return p.ac.Store.DB().DeleteMany(ctx, &recoveryCodeRow{}, unusedCodesUnder(version))
}

// unusedCodesUnder selects the recovery codes hashed under version that
// aren't used yet.
func unusedCodesUnder(version int) clause.Expression {
	return clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
		{Field: colKeyVersion, Operator: clause.OpEqual, Value: version},
		{Field: colUsedAt, Operator: clause.OpIsNull},
	}}
}

// errNotInitialized is the error of a method that needs Init to have run.
func errNotInitialized(op string) error {
	return errs.NewConfigurationError(op, "the plugin is not initialized: call it on a booted instance", nil)
}
