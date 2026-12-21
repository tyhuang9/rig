package applifecycle

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/database"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

// RetainStartRoster atomically fills the missing start intents of a running
// worker. The caller already holds the controller's effects exclusion. No
// reservation, command, or receipt is implied by success. A retry must still
// inspect the entire roster through PendingRuntimeStarts and the runtime.
func (r *Repository) RetainStartRoster(ctx context.Context, claim WorkerClaim) error {
	_, err := r.retainWorkerBoundary(ctx, claim, BoundaryStart, AppRouteAnchor{})
	return err
}

// RetainStopRoster atomically retains every missing component stop after a
// proven withdrawal. Already receipted or pending members keep their history.
// An observation-only stop never grants permission to stop a running target.
func (r *Repository) RetainStopRoster(ctx context.Context, claim WorkerClaim) error {
	_, err := r.retainWorkerBoundary(ctx, claim, BoundaryStop, AppRouteAnchor{})
	return err
}

// RetainWithdrawal records the current worker's sole withdrawal intent after
// the gateway has matched the selected route. No physical effect, observation
// or permission to issue a command is implied by a new or replayed intent.
func (r *Repository) RetainWithdrawal(ctx context.Context, claim WorkerClaim, anchor AppRouteAnchor) (WorkerProgress, error) {
	if anchor.Version != RouteAnchorVersionV2 || !anchor.valid() {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	return r.retainWorkerBoundary(ctx, claim, BoundaryWithdraw, anchor)
}

// RetainPublication pins the original app route, not the temporary dormant
// projection. The gateway reconstructs and checks that anchor under its locks.
func (r *Repository) RetainPublication(ctx context.Context, claim WorkerClaim, anchor AppRouteAnchor) (WorkerProgress, error) {
	if anchor.Version != RouteAnchorVersionV2 || !anchor.valid() || anchor.SelectedLineageKind != "gateway_rebind" {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	return r.retainWorkerBoundary(ctx, claim, BoundaryPublish, anchor)
}

// ReadPublicationProgress requires completed health and current ownership.
func (r *Repository) ReadPublicationProgress(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	progress, err := r.readGatewayProgress(ctx, claim, BoundaryPublish)
	if err != nil {
		return WorkerProgress{}, err
	}
	if progress.Operation.Pins.Route.SelectedLineageKind != "gateway_rebind" {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	return progress, nil
}

// ReadWithdrawalProgress checks the worker, controller ownership, rebind
// fence and unresolved starts in one short transaction. The gateway repeats
// it after preparing a proposal. Neither snapshot is an effect permit.
func (r *Repository) ReadWithdrawalProgress(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	return r.readGatewayProgress(ctx, claim, BoundaryWithdraw)
}

// ReadStopProgress returns an exact guarded stop snapshot. The gateway must
// prove current traffic absence even when the withdrawal receipt is present.
func (r *Repository) ReadStopProgress(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	return r.readGatewayProgress(ctx, claim, BoundaryStop)
}

// ReadStopDeliveryProgress selects only the two recoverable boundaries
// of an operation that actually includes a stop. A stopped Restart goes
// directly from withdrawal to start and cannot enter this dispatcher.
func (r *Repository) ReadStopDeliveryProgress(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	progress, err := r.readGatewayProgress(ctx, claim, BoundaryWithdraw, BoundaryStop)
	if err != nil {
		return WorkerProgress{}, err
	}
	if !progress.Operation.includesStop() || progress.Operation.Pins.Route.SelectedLineageKind != "gateway_rebind" {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	return progress, nil
}

// ReadServingHealthProgress admits only a Start on an already serving V2
// rebind app. It can never authorize a withdrawal or container command.
func (r *Repository) ReadServingHealthProgress(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	p, err := r.readGatewayProgress(ctx, claim, BoundaryHealth)
	if err != nil {
		return WorkerProgress{}, err
	}
	if p.Operation.Action != Start || p.Operation.Pins.BaselineDisposition != BaselineRunning ||
		p.Operation.Pins.Route.SelectedLineageKind != "gateway_rebind" || p.CompletedWithdrawal != nil ||
		(p.Operation.ExpectedRevision != 0 && p.PreviousPublication == nil) {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	return p, nil
}

// ReadStartDeliveryProgress admits dormant starts and restarts. Only a
// stopped baseline can enter here before withdrawal. A running Restart must
// already have every stop receipt, and a running Start stays on serving routes.
func (r *Repository) ReadStartDeliveryProgress(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	progress, err := r.readGatewayProgress(ctx, claim, BoundaryWithdraw, BoundaryStart, BoundaryHealth)
	if err != nil {
		return WorkerProgress{}, err
	}
	op := progress.Operation
	if !op.includesStart() || op.Pins.Route.SelectedLineageKind != "gateway_rebind" ||
		progress.Boundary == BoundaryWithdraw && op.Pins.BaselineDisposition != BaselineStopped {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	return progress, nil
}

func (r *Repository) readGatewayProgress(ctx context.Context, claim WorkerClaim, boundaries ...Boundary) (WorkerProgress, error) {
	leave, err := r.enterWorkerScope(ctx, claim)
	if err != nil {
		return WorkerProgress{}, err
	}
	defer leave()
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WorkerProgress{}, err
	}
	defer tx.Rollback()
	progress, err := r.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil {
		return WorkerProgress{}, err
	}
	if !slices.Contains(boundaries, progress.Boundary) || progress.Operation.Pins.Route.Version != RouteAnchorVersionV2 {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	if err := tx.Commit(); err != nil {
		return WorkerProgress{}, err
	}
	return progress, nil
}

func (r *Repository) enterWorkerScope(ctx context.Context, claim WorkerClaim) (func(), error) {
	if r == nil || r.db == nil || ctx == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return nil, ErrEffectNotAuthorized
	}
	working, err := database.GeneratedDomainEffectsDirectory(ctx, r.db)
	if err != nil {
		return nil, errors.Join(ErrEffectNotAuthorized, err)
	}
	leave, err := deploymenteffects.EnterScope(ctx, working)
	if err != nil {
		return nil, errors.Join(ErrEffectNotAuthorized, err)
	}
	return leave, nil
}

func (r *Repository) retainWorkerBoundary(ctx context.Context, claim WorkerClaim, boundary Boundary, anchor AppRouteAnchor) (WorkerProgress, error) {
	leave, err := r.enterWorkerScope(ctx, claim)
	if err != nil {
		return WorkerProgress{}, err
	}
	defer leave()

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkerProgress{}, err
	}
	defer tx.Rollback()
	progress, err := r.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil {
		return WorkerProgress{}, err
	}
	route := boundary == BoundaryWithdraw || boundary == BoundaryPublish
	if progress.Boundary != boundary || (boundary != BoundaryStart && boundary != BoundaryStop && !route && boundary != BoundaryComplete) {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	if route && progress.Operation.Pins.Route != anchor {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	if (route || boundary == BoundaryComplete) && len(progress.Missing)+len(progress.Pending) != 1 {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	for _, request := range progress.Missing {
		if _, created, err := r.BeginBoundaryTx(ctx, tx, claim, progress.Operation, request); err != nil {
			return WorkerProgress{}, err
		} else if !created {
			return WorkerProgress{}, ErrEffectConflict
		}
	}
	if len(progress.Missing) != 0 {
		// Refuse a changed attempt, graph or roster before committing even
		// when a storage hook reports a successful INSERT.
		current, err := r.GuardedWorkerProgressTx(ctx, tx, claim)
		if err != nil {
			return WorkerProgress{}, err
		}
		if current.Boundary != boundary || len(current.Missing) != 0 ||
			len(current.Pending) != len(progress.Missing)+len(progress.Pending) ||
			current.Operation.PinsDigest != progress.Operation.PinsDigest {
			return WorkerProgress{}, ErrInvalidEffect
		}
		progress = current
	}
	switch boundary {
	case BoundaryWithdraw:
		_, err = progress.PendingWithdrawal()
	case BoundaryPublish:
		_, err = progress.PendingPublication()
	case BoundaryComplete:
		_, err = progress.PendingCompletion()
	}
	if err != nil {
		return WorkerProgress{}, err
	}
	if err := ctx.Err(); err != nil {
		return WorkerProgress{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkerProgress{}, err
	}
	return progress, nil
}

// GuardedWorkerProgressTx checks the worker's full history and controller-wide
// exclusions in the caller's transaction. Callers hold the matching deployment
// effects scope. This read alone never permits a command or proves a receipt.
func (r *Repository) GuardedWorkerProgressTx(ctx context.Context, tx *sql.Tx, claim WorkerClaim) (WorkerProgress, error) {
	if r == nil || r.db == nil || ctx == nil || tx == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	progress, err := r.workerProgressTx(ctx, tx, claim)
	if err != nil {
		return WorkerProgress{}, err
	}
	if err := checkWorkerExclusionTx(ctx, tx, claim); err != nil {
		return WorkerProgress{}, err
	}
	return progress, nil
}

func checkWorkerExclusionTx(ctx context.Context, tx *sql.Tx, claim WorkerClaim) error {
	if err := appaccess.CheckGatewayRebindFenceTx(ctx, tx); err != nil {
		return errors.Join(ErrEffectNotAuthorized, err)
	}
	// A partial write for this job is recoverable. A foreign unresolved
	// start blocks progress even after the owning job has stopped running.
	return scanStartIntentsQuery(ctx, tx, func(owner Operation, _ Intent, receipt *Receipt) (bool, error) {
		if receipt == nil && owner.JobID != claim.JobID() {
			return false, ErrEffectNotAuthorized
		}
		return false, nil
	})
}
