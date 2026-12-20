package generatedlifecycle

import (
	"context"
	"slices"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedruntime"
)

// stoppedProofs only inspects targets. A running command target stays
// pending. A running observation-only or receipted target blocks the roster.
func (r *Retained) stoppedProofs(ctx context.Context, before applifecycle.WorkerProgress, recheck func() error) ([]applifecycle.EffectProofV1, error) {
	first, err := r.observeStopRoster(ctx, before)
	if err != nil {
		return nil, err
	}
	// Bracket slow gateway probes with fresh physical observations.
	// A roster with no receipts to write is checked again at command time.
	for _, current := range first {
		if _, pending := stopIntent(before, current.Component); pending && current.State == generatedruntime.RetainedStopped {
			if err := recheck(); err != nil {
				return nil, err
			}
			break
		}
	}
	last, err := r.observeStopRoster(ctx, before)
	if err != nil || !slices.Equal(first, last) {
		return nil, retainedAuthorityError(err)
	}
	var proofs []applifecycle.EffectProofV1
	for _, current := range last {
		intent, pending := stopIntent(before, current.Component)
		if !pending || current.State != generatedruntime.RetainedStopped {
			continue
		}
		proof, err := retainedProof(before.Operation, intent, applifecycle.OutcomeContainerStopped, []generatedruntime.RetainedObservation{current})
		if err != nil {
			return nil, err
		}
		proofs = append(proofs, proof)
	}
	return proofs, nil
}

func stopIntent(progress applifecycle.WorkerProgress, name string) (applifecycle.Intent, bool) {
	for _, intent := range progress.Pending {
		if intent.Key.ComponentName == name && intent.Key.Boundary == applifecycle.BoundaryStop {
			return intent, true
		}
	}
	return applifecycle.Intent{}, false
}

// readComponentProgress validated the complete journal and rejected missing
// intents. Any pinned member outside Pending must therefore have a receipt.
func (r *Retained) observeStopRoster(ctx context.Context, progress applifecycle.WorkerProgress) ([]generatedruntime.RetainedObservation, error) {
	targets, ordered, err := targetsForOperation(progress.Operation)
	if err != nil {
		return nil, err
	}
	values := make([]generatedruntime.RetainedTarget, 0, len(ordered))
	for _, name := range ordered {
		values = append(values, targets[name])
	}
	observed, err := r.runtime.ObserveRetained(ctx, values)
	if err != nil || len(observed) != len(ordered) {
		return nil, retainedAuthorityError(err)
	}
	for index, current := range observed {
		if current.Component != ordered[index] {
			return nil, ErrRetainedAuthority
		}
		if current.State != generatedruntime.RetainedStopped {
			intent, pending := stopIntent(progress, current.Component)
			if !pending || intent.Request.Mode != applifecycle.EffectCommand || current.State != generatedruntime.RetainedRunning {
				return nil, ErrRetainedAuthority
			}
		}
	}
	return observed, nil
}

// Check the entire physical roster first, then refresh durable authority
// immediately before the command or before returning a stopped proof.
func (r *Retained) checkStopTarget(ctx context.Context, claim applifecycle.WorkerClaim, before applifecycle.WorkerProgress,
	component string, state generatedruntime.RetainedState,
) error {
	observed, err := r.observeStopRoster(ctx, before)
	if err != nil {
		return err
	}
	// An already stopped pending sibling must be recovered first, even if
	// it stopped during the gateway probe.
	if state == generatedruntime.RetainedRunning {
		for _, sibling := range observed {
			if _, pending := stopIntent(before, sibling.Component); pending && sibling.State != generatedruntime.RetainedRunning {
				return ErrRetainedAuthority
			}
		}
	}
	if !slices.ContainsFunc(observed, func(o generatedruntime.RetainedObservation) bool {
		return o.Component == component && o.State == state
	}) {
		return ErrRetainedAuthority
	}
	current, err := r.readComponentProgress(ctx, claim, applifecycle.BoundaryStop)
	if err != nil || !sameOperation(before.Operation, current.Operation) ||
		!slices.Equal(before.Pending, current.Pending) || ctx.Err() != nil {
		return retainedAuthorityError(err)
	}
	intent, pending := stopIntent(current, component)
	if !pending {
		return ErrRetainedAuthority
	}
	if _, err := r.repository.AuthorizePending(ctx, claim, intent); err != nil {
		return retainedAuthorityError(err)
	}
	return ctx.Err()
}
