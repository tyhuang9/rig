package generatedlifecycle

import (
	"context"
	"errors"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedingress"
	"github.com/hostd/hostd/internal/generatedruntime"
)

// DispatchServingHealth observes a Start on an already running app. It does
// not reserve capacity or issue commands. Publication remains a separate step.
func (r *Retained) DispatchServingHealth(ctx context.Context, claim applifecycle.WorkerClaim, domain *generatedingress.GeneratedDomain) error {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil || !r.runtime.OwnsRetainedDomain(domain) {
		return ErrRetainedAuthority
	}
	return domain.WithServingHealthGateway(ctx, r.db, claim, func(recheck func() error) error {
		return r.reconcileHealth(ctx, claim, recheck)
	})
}

// DispatchStartsAndHealth resumes one withdrawn rebind application under the
// caller's effects lease. Return newly committed component receipts even on
// failure. Success leaves publish unstarted and the gateway dormant.
func (r *Retained) DispatchStartsAndHealth(ctx context.Context, claim applifecycle.WorkerClaim, domain *generatedingress.GeneratedDomain) (int, error) {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil || !r.runtime.OwnsRetainedDomain(domain) {
		return 0, ErrRetainedAuthority
	}
	var committed int
	err := domain.WithRetainedStartGateway(ctx, r.db, claim, func(recheck func() error) error {
		var err error
		committed, err = r.dispatchStartup(ctx, claim, recheck)
		return err
	})
	return committed, err
}

func (r *Retained) dispatchStartup(ctx context.Context, claim applifecycle.WorkerClaim, recheck func() error) (int, error) {
	if recheck == nil {
		return 0, ErrRetainedAuthority
	}
	progress, err := r.repository.ReadStartDeliveryProgress(ctx, claim)
	if err != nil {
		return 0, err
	}
	if progress.Boundary != applifecycle.BoundaryStart && progress.Boundary != applifecycle.BoundaryHealth {
		return 0, ErrRetainedAuthority
	}
	// Even at health, recover an outstanding charge if the last start
	// receipt committed just before a failed release. No command can be
	// authorized by accounting recovery.
	var committed int
	err = r.runtime.WithRetainedStartDispatch(ctx, claim.JobID(), func() (generatedruntime.RetainedReservation, error) {
		if progress.Boundary == applifecycle.BoundaryStart {
			var unresolved generatedruntime.RetainedReservation
			var err error
			committed, unresolved, err = r.dispatchStartRoster(ctx, claim, recheck)
			if err != nil || unresolved != nil {
				return unresolved, err
			}
		}
		if err := recheck(); err != nil {
			return nil, err
		}
		return nil, r.reconcileHealth(ctx, claim, recheck)
	})
	return committed, err
}

// The caller owns the effects lease, gateway locks and engine dispatch slot.
// Report receipts that committed even when a later step fails.
func (r *Retained) dispatchStartRoster(ctx context.Context, claim applifecycle.WorkerClaim, recheck func() error) (int, generatedruntime.RetainedReservation, error) {
	committed := 0
	if err := r.repository.RetainStartRoster(ctx, claim); err != nil {
		return committed, nil, err
	}
	before, err := r.readStartProgress(ctx, claim)
	if err != nil {
		return committed, nil, err
	}
	total := len(before.Pending)
	for committed < total {
		n, unresolved, err := r.dispatchStartStep(ctx, claim, before, recheck)
		committed += n
		if err != nil || committed == total {
			return committed, unresolved, err
		}
		// A receipt invalidates this admission. Rebuild the full roster
		// and charge all remaining stopped members before another start.
		next, err := r.readStartProgress(ctx, claim)
		if err != nil || !sameOperation(before.Operation, next.Operation) || len(next.Pending) != total-committed {
			return committed, nil, retainedAuthorityError(err)
		}
		before = next
	}
	return committed, nil, ErrRetainedAuthority
}

func (r *Retained) dispatchStartStep(ctx context.Context, claim applifecycle.WorkerClaim, before applifecycle.WorkerProgress, recheck func() error) (int, generatedruntime.RetainedReservation, error) {
	set, err := r.PrepareStarts(ctx, claim)
	if err != nil {
		return 0, nil, err
	}
	// Refusals before a command can return the whole charge without
	// inspecting Docker, even during cancellation. An attempted command
	// keeps its handle until a fresh running observation is possible.
	refuse := func(cause error) (int, generatedruntime.RetainedReservation, error) {
		if err := r.runtime.ReleaseUnattemptedRetainedReservation(ctx, set.reservation); err != nil {
			return 0, set.reservation, errors.Join(cause, err)
		}
		return 0, nil, cause
	}
	if err := recheck(); err != nil {
		return refuse(err)
	}
	proofs, err := r.observeRunningStarts(ctx, set, before, "")
	if err != nil {
		return refuse(err)
	}
	if len(proofs) == 0 {
		intent := before.Pending[0]
		name := intent.Key.ComponentName
		if intent.Request.Mode != applifecycle.EffectCommand || set.observations[name].State != generatedruntime.RetainedStopped {
			return refuse(ErrRetainedAuthority)
		}
		if _, err := r.start(ctx, claim, set, name, recheck); err != nil {
			return refuse(err)
		}
		// The command observes only its target. Require a fresh complete
		// census with exactly that transition before recording a receipt.
		if err := recheck(); err != nil {
			return refuse(err)
		}
		proofs, err = r.observeRunningStarts(ctx, set, before, name)
		if err != nil || len(proofs) != 1 || proofs[0].ComponentName != name {
			return refuse(retainedAuthorityError(err))
		}
	} else {
		// The observation-only path has no attempted shares to recover.
		if err := r.runtime.ReleaseUnattemptedRetainedReservation(ctx, set.reservation); err != nil {
			return 0, set.reservation, err
		}
		if err := r.commitRunningStarts(ctx, claim, before, proofs); err != nil {
			return 0, nil, err
		}
		return len(proofs), nil, nil
	}
	if err := r.commitRunningStarts(ctx, claim, before, proofs); err != nil {
		return refuse(err)
	}
	if err := r.ReleaseStarts(ctx, set); err != nil {
		return len(proofs), set.reservation, err
	}
	return len(proofs), nil, nil
}
