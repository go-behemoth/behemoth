package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
)

// secretRecordTimeout bounds the writes of the log lines and the audit
// event of a reseal or a retirement. They use a context of their own, so a
// run that the caller's context cut short is recorded too.
const secretRecordTimeout = 10 * time.Second

// resealFailuresLogged caps how many of the values that didn't open the Warn
// line names. The report returned names them all.
const resealFailuresLogged = 100

// Reseal moves the values sealed under version to the current version of
// the master secret: first the store's own, the OAuth tokens of the
// accounts (Store.Reseal), then those of each plugin that implements
// core.SealedValuesPlugin, in the order the plugins booted. It returns the
// sum of their reports. A value keeps its plaintext and its binding.
//
// Before it reads anything, it returns a validation error for:
//
//   - a version under 1
//   - the current version
//   - a version the key manager doesn't hold, since the values sealed under
//     it can't be opened
//   - a negative opts.BatchSize
//
// An owner's error stops the run. Reseal then returns the report so far,
// and an error that names the owner and wraps the owner's. Values already
// moved stay moved. Reseal reads only values still under the version, so
// running it again is safe, as is running it in two processes at once.
//
// Each run logs one line from the crypto component with the counts: Info
// when it ends, Error when an owner's error stops it. A Warn line names the
// first 100 values that didn't open, by table, primary key, and column. A
// run that isn't a dry run records the
// audit event telemetry.AuditSecretResealed with the counts, and with the
// outcome failure when an owner's error stopped it. Its actor is the caller
// in ctx (identity.WithCaller), or the system without one. With
// opts.DryRun, nothing moves, Left counts the values found, and no audit
// event is recorded.
//
// See ADR-0016 for the rest of retiring a version.
func (i *Instance) Reseal(ctx context.Context, version int, opts store.ResealOptions) (store.ResealReport, error) {
	const op = "Instance.Reseal"
	var report store.ResealReport
	keys := i.Auth.Crypto.Keys
	current := keys.CurrentVersion()
	switch {
	case version < 1:
		return report, errs.NewInvalidInputError(op, "version", fmt.Sprintf("version %d is under 1: versions of the master secret start at 1", version), nil)
	case version == current:
		return report, errs.NewInvalidInputError(op, "version", fmt.Sprintf("version %d is the current version of the master secret: a reseal moves values off another version", version), nil)
	case !slices.Contains(keys.Versions(), version):
		return report, errs.NewInvalidInputError(op, "version", fmt.Sprintf("the key manager doesn't hold version %d of the master secret, so the values sealed under it can't be opened", version), nil)
	case opts.BatchSize < 0:
		return report, errs.NewInvalidInputError(op, "batch_size", fmt.Sprintf("batch size %d is negative", opts.BatchSize), nil)
	}

	stoppedAt, err := i.resealOwners(ctx, version, opts, &report)
	if err != nil {
		err = fmt.Errorf("%s: %s stopped the reseal: %w", op, stoppedAt, err)
	}

	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), secretRecordTimeout)
	defer cancel()
	i.recordReseal(recordCtx, version, current, opts.DryRun, report, stoppedAt, err)
	return report, err
}

// resealOwners runs the store's reseal, then each plugin's, adding each
// report to report. When an owner returns an error, it stops, and returns
// the owner's name, as the error names it, with the error.
func (i *Instance) resealOwners(ctx context.Context, version int, opts store.ResealOptions, report *store.ResealReport) (string, error) {
	part, err := i.Auth.Store.Reseal(ctx, version, opts)
	report.Add(part)
	if err != nil {
		return "the store", err
	}
	for _, p := range i.plugins {
		sealer, ok := p.(core.SealedValuesPlugin)
		if !ok {
			continue
		}
		part, err := sealer.Reseal(ctx, version, opts)
		report.Add(part)
		if err != nil {
			return fmt.Sprintf("plugin %q", p.Meta().Name), err
		}
	}
	return "", nil
}

// recordReseal logs a reseal's counts and records its audit event, as
// Reseal describes.
func (i *Instance) recordReseal(ctx context.Context, version, current int, dryRun bool, report store.ResealReport, stoppedAt string, err error) {
	tel := i.Auth.Telemetry.Named("crypto")
	fields := behemoth.M{
		"version": version, "current": current, "dryRun": dryRun,
		"resealed": report.Resealed, "changed": report.Changed, "failed": len(report.Failed), "left": report.Left,
	}
	if err != nil {
		fields["stoppedAt"] = stoppedAt
		tel.Logger.Error(ctx, "the reseal of a version of the master secret stopped on an error; running it again is safe",
			telemetry.ErrorFields(err, fields))
	} else {
		tel.Logger.Info(ctx, "values sealed under a version of the master secret were resealed", fields)
	}
	if len(report.Failed) > 0 {
		named := make([]string, 0, min(len(report.Failed), resealFailuresLogged))
		for _, f := range report.Failed[:cap(named)] {
			named = append(named, fmt.Sprintf("%s/%s/%s", f.Table, f.Key, f.Column))
		}
		tel.Logger.Warn(ctx, "sealed values didn't open, and stay under their version of the master secret", behemoth.M{
			"version": version, "failed": len(report.Failed), "values": named,
		})
	}
	if dryRun {
		return
	}
	event := telemetry.AuditEvent{
		Type: telemetry.AuditSecretResealed,
		Metadata: behemoth.M{
			"version": version, "current_version": current,
			"resealed": report.Resealed, "changed": report.Changed, "failed": len(report.Failed), "left": report.Left,
		},
	}
	if err != nil {
		event.Outcome = telemetry.OutcomeFailure
		event.Metadata["stopped_at"] = stoppedAt
		event.Metadata["cause"] = errors.Unwrap(err).Error()
	}
	_ = tel.RecordAudit(ctx, event) // a failed record is reported by RecordAudit
}
