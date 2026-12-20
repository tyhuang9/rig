package generatedlifecycle

import (
	"context"
	"errors"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedruntime"
)

// DispatchStarts runs only the start boundary under the caller's deployment
// effects exclusion. It counts newly committed receipts, including any that
// survived a later failure. Success leaves health unstarted.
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
		if err := r.repository.RetainStartRoster(ctx, claim); err != nil {
			return nil, err
		}
		before, err := r.readStartProgress(ctx, claim)
		if err != nil {
			return nil, err
		}
		total := len(before.Pending)
		for committed < total {
			n, unresolved, err := r.dispatchStartStep(ctx, claim, before)
			committed += n
			if err != nil || committed == total {
				return unresolved, err
			}
			// A receipt invalidates this admission. Rebuild the full roster
			// and charge all remaining stopped members before another start.
			next, err := r.readStartProgress(ctx, claim)
			if err != nil || !sameOperation(before.Operation, next.Operation) || len(next.Pending) != total-committed {
				return nil, retainedAuthorityError(err)
			}
			before = next
		}
		return nil, ErrRetainedAuthority
	})
	return committed, err
}

func (r *Retained) dispatchStartStep(ctx context.Context, claim applifecycle.WorkerClaim, before applifecycle.WorkerProgress) (int, generatedruntime.RetainedReservation, error) {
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
		if _, err := r.Start(ctx, claim, set, name); err != nil {
			return refuse(err)
		}
		// The command observes only its target. Require a fresh complete
		// census with exactly that transition before recording a receipt.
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
