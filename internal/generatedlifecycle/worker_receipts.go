package generatedlifecycle

import (
	"context"
	"database/sql"
	"slices"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/database"
	"github.com/hostd/hostd/internal/generatedruntime"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

func (r *Retained) enterControllerScope(ctx context.Context) (func(), error) {
	working, err := database.GeneratedDomainEffectsDirectory(ctx, r.db)
	if err != nil {
		return nil, err
	}
	return deploymenteffects.EnterScope(ctx, working)
}

func (r *Retained) readStartProgress(ctx context.Context, claim applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	return r.readComponentProgress(ctx, claim, applifecycle.BoundaryStart)
}

func (r *Retained) readComponentProgress(ctx context.Context, claim applifecycle.WorkerClaim, boundary applifecycle.Boundary) (applifecycle.WorkerProgress, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return applifecycle.WorkerProgress{}, err
	}
	defer tx.Rollback()
	progress, err := r.repository.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil || progress.Boundary != boundary || len(progress.Missing) != 0 || len(progress.Pending) == 0 {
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
	if before.Boundary != applifecycle.BoundaryStart {
		return ErrRetainedAuthority
	}
	return r.commitComponentReceipts(ctx, claim, before, proofs)
}

func (r *Retained) commitComponentReceipts(ctx context.Context, claim applifecycle.WorkerClaim, before applifecycle.WorkerProgress, proofs []applifecycle.EffectProofV1) error {
	if before.Boundary != applifecycle.BoundaryStart && before.Boundary != applifecycle.BoundaryStop {
		return ErrRetainedAuthority
	}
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
	if err != nil || current.Boundary != before.Boundary || len(current.Missing) != 0 ||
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
		next, count := applifecycle.BoundaryHealth, 1
		if before.Boundary == applifecycle.BoundaryStop {
			next = applifecycle.BoundaryComplete
			if before.Operation.Action == applifecycle.Restart {
				next, count = applifecycle.BoundaryStart, len(before.Operation.Pins.Components)
			}
		}
		if after.Boundary != next || len(after.Missing) != count {
			return ErrRetainedAuthority
		}
	} else {
		if after.Boundary != before.Boundary || len(after.Missing) != 0 {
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
