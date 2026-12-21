package generatedlifecycle

import (
	"context"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedingress"
	"github.com/hostd/hostd/internal/generatedruntime"
)

// DispatchPublication resumes only after all required health receipts.
// Completion remains a separate transition under the worker's effects lease.
func (r *Retained) DispatchPublication(ctx context.Context, claim applifecycle.WorkerClaim, domain *generatedingress.GeneratedDomain) error {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil || !r.runtime.OwnsRetainedDomain(domain) {
		return ErrRetainedAuthority
	}
	return domain.PublishRetained(ctx, r.db, claim, func() error {
		return r.checkPublicationHealth(ctx, claim)
	})
}

// Check the exact pinned containers, including roles, limits and runtime
// identity, even on recovery from a lost gateway or SQL acknowledgment.
func (r *Retained) checkPublicationHealth(ctx context.Context, claim applifecycle.WorkerClaim) error {
	before, err := r.repository.ReadPublicationProgress(ctx, claim)
	if err != nil {
		return retainedAuthorityError(err)
	}
	if _, err := r.observeRunningRoster(ctx, before.Operation); err != nil {
		return err
	}
	after, err := r.repository.ReadPublicationProgress(ctx, claim)
	if err != nil || !sameOperation(before.Operation, after.Operation) || ctx.Err() != nil {
		return retainedAuthorityError(err)
	}
	return nil
}

func (r *Retained) observeRunningRoster(ctx context.Context, operation applifecycle.Operation) ([]generatedruntime.RetainedObservation, error) {
	targets, names, err := targetsForOperation(operation)
	if err != nil {
		return nil, ErrRetainedAuthority
	}
	values := make([]generatedruntime.RetainedTarget, 0, len(names))
	for _, name := range names {
		values = append(values, targets[name])
	}
	observed, err := r.runtime.ObserveRetained(ctx, values)
	if err != nil || len(observed) != len(values) {
		return nil, retainedAuthorityError(err)
	}
	for i, o := range observed {
		if o.Component != names[i] || o.State != generatedruntime.RetainedRunning || !o.Healthy {
			return nil, ErrRetainedAuthority
		}
	}
	return observed, nil
}
