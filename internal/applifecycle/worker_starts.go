package applifecycle

import (
	"context"
	"errors"

	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/database"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

// RetainStartRoster atomically fills the missing start intents of a running
// worker. The caller already holds the controller's effects exclusion. No
// reservation, command, or receipt is implied by success. A retry must still
// inspect the entire roster through PendingRuntimeStarts and the runtime.
func (r *Repository) RetainStartRoster(ctx context.Context, claim WorkerClaim) error {
	if r == nil || r.db == nil || ctx == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return ErrEffectNotAuthorized
	}
	working, err := database.GeneratedDomainEffectsDirectory(ctx, r.db)
	if err != nil {
		return errors.Join(ErrEffectNotAuthorized, err)
	}
	leave, err := deploymenteffects.EnterScope(ctx, working)
	if err != nil {
		return errors.Join(ErrEffectNotAuthorized, err)
	}
	defer leave()

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	progress, err := r.workerProgressTx(ctx, tx, claim)
	if err != nil {
		return err
	}
	if progress.Boundary != BoundaryStart {
		return ErrEffectNotAuthorized
	}
	if err := appaccess.CheckGatewayRebindFenceTx(ctx, tx); err != nil {
		return errors.Join(ErrEffectNotAuthorized, err)
	}

	// The pending-start fence is controller-wide. A prior partial write for
	// this operation is recoverable, but a foreign unresolved start is not.
	err = scanStartIntentsQuery(ctx, tx, func(owner Operation, _ Intent, receipt *Receipt) (bool, error) {
		if receipt == nil && owner.JobID != claim.JobID() {
			return false, ErrEffectNotAuthorized
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	for _, request := range progress.Missing {
		if _, created, err := r.BeginBoundaryTx(ctx, tx, claim, progress.Operation, request); err != nil {
			return err
		} else if !created {
			return ErrEffectConflict
		}
	}
	if len(progress.Missing) != 0 {
		// Refuse a changed attempt, graph or roster before committing even
		// when a storage hook reports a successful INSERT.
		current, err := r.workerProgressTx(ctx, tx, claim)
		if err != nil {
			return err
		}
		if current.Boundary != BoundaryStart || len(current.Missing) != 0 ||
			len(current.Pending) != len(progress.Missing)+len(progress.Pending) ||
			current.Operation.PinsDigest != progress.Operation.PinsDigest {
			return ErrInvalidEffect
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}
