package generatedlifecycle

import (
	"context"
	"database/sql"

	"github.com/hostd/hostd/internal/applifecycle"
)

// reconcileHealth retains or resumes one observation-only health intent,
// checks the complete pinned roster, and records its health. Success leaves
// publication unstarted. A receipt is historical evidence, never permission
// to route traffic or a substitute for a fresh serving check.
func (r *Retained) reconcileHealth(ctx context.Context, claim applifecycle.WorkerClaim, recheck func() error) error {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil || claim.JobID() == "" || claim.Attempt() < 1 || recheck == nil {
		return ErrRetainedAuthority
	}
	leave, err := r.enterControllerScope(ctx)
	if err != nil {
		return retainedAuthorityError(err)
	}
	defer leave()
	if err := r.runtime.CheckRetainedScope(ctx); err != nil {
		return retainedAuthorityError(err)
	}

	var pending applifecycle.WorkerProgress
	err = r.withHealthWriter(ctx, claim, func(tx *sql.Tx, current applifecycle.WorkerProgress) error {
		if len(current.Missing) == 1 && len(current.Pending) == 0 {
			intent, created, err := r.repository.BeginBoundaryTx(ctx, tx, claim, current.Operation, current.Missing[0])
			if err != nil || !created {
				return retainedAuthorityError(err)
			}
			updated, err := r.repository.GuardedWorkerProgressTx(ctx, tx, claim)
			if err != nil || !sameOperation(current.Operation, updated.Operation) || !pendingHealth(updated) || updated.Pending[0] != intent {
				return retainedAuthorityError(err)
			}
			current = updated
		}
		if !pendingHealth(current) {
			return ErrRetainedAuthority
		}
		pending = current
		return nil
	})
	if err != nil {
		return err
	}

	// The worker can disappear here. Never keep a transaction open while
	// waiting for Docker, and always probe again after an interrupted write.
	if err := recheck(); err != nil {
		return err
	}
	proof, err := r.healthy(ctx, claim, recheck)
	if err != nil {
		return err
	}
	return r.withHealthWriter(ctx, claim, func(tx *sql.Tx, current applifecycle.WorkerProgress) error {
		if !pendingHealth(current) || !sameOperation(pending.Operation, current.Operation) || current.Pending[0] != pending.Pending[0] {
			return ErrRetainedAuthority
		}
		receipt, created, err := r.repository.ObserveBoundaryTx(ctx, tx, claim, current.Pending[0], proof)
		if err != nil || !created || receipt.Proof != proof || receipt.WriterAttempt != claim.Attempt() {
			return retainedAuthorityError(err)
		}
		next, err := r.repository.GuardedWorkerProgressTx(ctx, tx, claim)
		if err != nil || !sameOperation(current.Operation, next.Operation) || next.Boundary != applifecycle.BoundaryPublish ||
			len(next.Missing) != 1 || len(next.Pending) != 0 {
			return retainedAuthorityError(err)
		}
		return nil
	})
}

func pendingHealth(progress applifecycle.WorkerProgress) bool {
	return progress.Boundary == applifecycle.BoundaryHealth && len(progress.Missing) == 0 && len(progress.Pending) == 1
}

func (r *Retained) withHealthWriter(ctx context.Context, claim applifecycle.WorkerClaim, write func(*sql.Tx, applifecycle.WorkerProgress) error) error {
	// Revalidate scope on each admission, including after the health wait.
	leave, err := r.enterControllerScope(ctx)
	if err != nil {
		return retainedAuthorityError(err)
	}
	defer leave()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET id=id WHERE 0`); err != nil {
		return err
	}
	current, err := r.repository.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil || current.Boundary != applifecycle.BoundaryHealth {
		return retainedAuthorityError(err)
	}
	if err := write(tx, current); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}
