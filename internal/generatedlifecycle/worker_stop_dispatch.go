package generatedlifecycle

import (
	"context"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedingress"
)

// DispatchStops withdraws traffic and stops a generated rebind app, or
// resumes at its first incomplete step. The count excludes withdrawal.
// The worker owns the outer effects lease. Report committed receipts even
// if the next component fails. Never start, remove, or publish anything.
func (r *Retained) DispatchStops(ctx context.Context, claim applifecycle.WorkerClaim,
	domain *generatedingress.GeneratedDomain, grace time.Duration,
) (int, error) {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil ||
		!r.runtime.OwnsRetainedDomain(domain) || grace < 0 || grace > 30*time.Second {
		return 0, ErrRetainedAuthority
	}
	var committed int
	err := domain.WithRetainedStopGateway(ctx, r.db, claim, func(recheck func() error) error {
		var err error
		committed, err = r.dispatchStops(ctx, claim, grace, recheck)
		return err
	})
	return committed, err
}

// The caller holds both gateway locks and has just verified withdrawal.
// The finite roster shrinks after every successful transaction. Always
// recover a prior stop before authorizing a command for its sibling.
func (r *Retained) dispatchStops(ctx context.Context, claim applifecycle.WorkerClaim,
	grace time.Duration, recheck func() error,
) (int, error) {
	if recheck == nil {
		return 0, ErrRetainedAuthority
	}
	if err := r.repository.RetainStopRoster(ctx, claim); err != nil {
		return 0, err
	}
	before, err := r.readComponentProgress(ctx, claim, applifecycle.BoundaryStop)
	if err != nil {
		return 0, err
	}
	committed, total := 0, len(before.Pending)
	for committed < total {
		proofs, err := r.stoppedProofs(ctx, before, recheck)
		if err != nil {
			return committed, err
		}
		if len(proofs) == 0 {
			intent := before.Pending[0]
			if intent.Request.Mode != applifecycle.EffectCommand {
				return committed, ErrRetainedAuthority
			}
			name := intent.Key.ComponentName
			observed, err := r.stop(ctx, claim, before, name, grace, recheck)
			if err != nil {
				return committed, err
			}
			// An unexpected sibling transition needs a new observation.
			proofs, err = r.stoppedProofs(ctx, before, recheck)
			if err != nil || len(proofs) != 1 || proofs[0] != observed {
				return committed, retainedAuthorityError(err)
			}
		}
		if err := r.commitComponentReceipts(ctx, claim, before, proofs); err != nil {
			return committed, err
		}
		committed += len(proofs)
		if committed < total {
			next, err := r.readComponentProgress(ctx, claim, applifecycle.BoundaryStop)
			if err != nil || !sameOperation(before.Operation, next.Operation) || len(next.Pending) != total-committed {
				return committed, retainedAuthorityError(err)
			}
			before = next
		}
	}
	return committed, nil
}
