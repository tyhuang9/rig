package generatedlifecycle

import (
	"context"
	"errors"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedruntime"
)

// These entry points exercise component primitives in isolation. A production
// worker enters through the selected domain and cannot supply its own guard.
func testGatewayCheck() error { return nil }

func (r *Retained) Start(ctx context.Context, claim applifecycle.WorkerClaim, set *StartSet, component string) (applifecycle.EffectProofV1, error) {
	return r.start(ctx, claim, set, component, testGatewayCheck)
}

func (r *Retained) Healthy(ctx context.Context, claim applifecycle.WorkerClaim) (applifecycle.EffectProofV1, error) {
	return r.healthy(ctx, claim, testGatewayCheck)
}

func (r *Retained) ReconcileHealth(ctx context.Context, claim applifecycle.WorkerClaim) error {
	return r.reconcileHealth(ctx, claim, testGatewayCheck)
}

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

func (r *Retained) DispatchStarts(ctx context.Context, claim applifecycle.WorkerClaim) (int, error) {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return 0, ErrRetainedAuthority
	}
	leave, err := r.enterControllerScope(ctx)
	if err != nil {
		return 0, retainedAuthorityError(err)
	}
	defer leave()
	// A stale worker cannot initiate even accounting recovery on Docker.
	if _, err := r.repository.ReadWorkerProgress(ctx, claim); err != nil {
		return 0, err
	}
	committed := 0
	err = r.runtime.WithRetainedStartDispatch(ctx, claim.JobID(), func() (generatedruntime.RetainedReservation, error) {
		var unresolved generatedruntime.RetainedReservation
		var err error
		committed, unresolved, err = r.dispatchStartRoster(ctx, claim, testGatewayCheck)
		return unresolved, err
	})
	return committed, err
}
