package generatedlifecycle

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/database"
	"github.com/hostd/hostd/internal/generatedruntime"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

// ReconcileRunningStarts records already-running members of a complete start
// roster after an interrupted attempt. It never issues a start. A stopped
// member remains pending and needs a separate, freshly admitted command.
// The result counts newly committed receipts, not healthy or serving slots.
func (r *Retained) ReconcileRunningStarts(ctx context.Context, claim applifecycle.WorkerClaim) (int, error) {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return 0, ErrRetainedAuthority
	}
	leave, err := r.enterControllerScope(ctx)
	if err != nil {
		return 0, retainedAuthorityError(err)
	}
	defer leave()

	// No transaction spans a capacity wait or a runtime inspection.
	before, err := r.readStartProgress(ctx, claim)
	if err != nil {
		return 0, err
	}
	set, err := r.PrepareStarts(ctx, claim)
	if err != nil {
		return 0, err
	}
	// The reservation is private to this observation. No command can have
	// consumed a share, even if cancellation or scope shutdown interrupts it.
	proofs, observeErr := r.observeRunningStarts(ctx, set, before, "")
	releaseErr := r.runtime.ReleaseUnattemptedRetainedReservation(ctx, set.reservation)
	if observeErr != nil || releaseErr != nil {
		return 0, errors.Join(observeErr, releaseErr)
	}
	if err := r.commitRunningStarts(ctx, claim, before, proofs); err != nil {
		return 0, err
	}
	return len(proofs), nil
}

func (r *Retained) enterControllerScope(ctx context.Context) (func(), error) {
	working, err := database.GeneratedDomainEffectsDirectory(ctx, r.db)
	if err != nil {
		return nil, err
	}
	return deploymenteffects.EnterScope(ctx, working)
}

func (r *Retained) readStartProgress(ctx context.Context, claim applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return applifecycle.WorkerProgress{}, err
	}
	defer tx.Rollback()
	progress, err := r.repository.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil || progress.Boundary != applifecycle.BoundaryStart || len(progress.Missing) != 0 || len(progress.Pending) == 0 {
		return applifecycle.WorkerProgress{}, retainedAuthorityError(err)
	}
	return progress, tx.Commit()
}

// Require a stable complete census except for the single stopped member
// that must now be running after a start. Never mutate the prepared set.
func (r *Retained) observeRunningStarts(ctx context.Context, set *StartSet, before applifecycle.WorkerProgress, started string) ([]applifecycle.EffectProofV1, error) {
	if !sameOperation(set.operation, before.Operation) {
		return nil, ErrRetainedAuthority
	}
	observed, err := r.observeStartRoster(ctx, set)
	if err != nil {
		return nil, err
	}
	var proofs []applifecycle.EffectProofV1
	for _, current := range observed {
		previous, ok := set.observations[current.Component]
		if current.Component == started {
			previous.State = generatedruntime.RetainedRunning
		}
		if !ok || previous.TargetDigest != current.TargetDigest || previous.State != current.State {
			return nil, ErrRetainedAuthority
		}
		member := set.authorities[current.Component]
		if !member.IsPending() || current.State != generatedruntime.RetainedRunning {
			continue
		}
		proof, err := retainedProof(set.operation, member.Intent, applifecycle.OutcomeContainerRunning, []generatedruntime.RetainedObservation{current})
		if err != nil {
			return nil, err
		}
		proofs = append(proofs, proof)
	}
	return proofs, nil
}

func (r *Retained) commitRunningStarts(ctx context.Context, claim applifecycle.WorkerClaim, before applifecycle.WorkerProgress, proofs []applifecycle.EffectProofV1) error {
	// Recheck the exact controller and scope after inspection. A concurrent
	// close can prevent new admissions while the outer lease is still pinned.
	leave, err := r.enterControllerScope(ctx)
	if err != nil {
		return retainedAuthorityError(err)
	}
	defer leave()
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: len(proofs) == 0})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Reserve the SQLite writer before reading current authority, as for
	// ordinary deployment observation writes.
	if len(proofs) != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET id=id WHERE 0`); err != nil {
			return err
		}
	}
	current, err := r.repository.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil || current.Boundary != applifecycle.BoundaryStart || len(current.Missing) != 0 ||
		!sameOperation(before.Operation, current.Operation) || !slices.Equal(before.Pending, current.Pending) {
		return retainedAuthorityError(err)
	}
	if len(proofs) == 0 {
		return tx.Commit()
	}
	remaining := make(map[string]applifecycle.Intent, len(current.Pending))
	for _, intent := range current.Pending {
		remaining[intent.Key.ComponentName] = intent
	}
	for _, proof := range proofs {
		intent, ok := remaining[proof.ComponentName]
		if !ok {
			return ErrRetainedAuthority
		}
		receipt, created, err := r.repository.ObserveBoundaryTx(ctx, tx, claim, intent, proof)
		if err != nil || !created || receipt.Proof != proof || receipt.WriterAttempt != claim.Attempt() {
			return retainedAuthorityError(err)
		}
		delete(remaining, proof.ComponentName)
	}
	after, err := r.repository.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil || !sameOperation(before.Operation, after.Operation) || len(after.Pending) != len(remaining) {
		return retainedAuthorityError(err)
	}
	if len(remaining) == 0 {
		if after.Boundary != applifecycle.BoundaryHealth || len(after.Missing) != 1 {
			return ErrRetainedAuthority
		}
	} else {
		if after.Boundary != applifecycle.BoundaryStart || len(after.Missing) != 0 {
			return ErrRetainedAuthority
		}
		for _, intent := range after.Pending {
			if remaining[intent.Key.ComponentName] != intent {
				return ErrRetainedAuthority
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}
