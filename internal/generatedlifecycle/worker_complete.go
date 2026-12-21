package generatedlifecycle

import (
	"context"
	"reflect"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedingress"
	"github.com/hostd/hostd/internal/generatedruntime"
)

// DispatchCompletion performs no runtime commands. Recheck the entire
// retained roster on each side of the gateway's final listener checks.
func (r *Retained) DispatchCompletion(ctx context.Context, claim applifecycle.WorkerClaim, domain *generatedingress.GeneratedDomain) error {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil || !r.runtime.OwnsRetainedDomain(domain) {
		return ErrRetainedAuthority
	}
	return domain.CompleteRetained(ctx, r.db, claim, func() (string, error) {
		return r.observeCompletion(ctx, claim)
	})
}

func (r *Retained) observeCompletion(ctx context.Context, claim applifecycle.WorkerClaim) (string, error) {
	p, err := r.repository.ReadCompletionProgress(ctx, claim)
	if err != nil {
		return "", retainedAuthorityError(err)
	}
	intent, err := p.PendingCompletion()
	if err != nil {
		return "", retainedAuthorityError(err)
	}
	var observed []generatedruntime.RetainedObservation
	outcome := applifecycle.OutcomeCompleteRunning
	if p.Operation.Action == applifecycle.Stop {
		// There are no pending stop commands at the complete boundary.
		// observeStopRoster must therefore find every member stopped.
		outcome = applifecycle.OutcomeCompleteStopped
		observed, err = r.observeStopRoster(ctx, p)
	} else {
		observed, err = r.observeRunningRoster(ctx, p.Operation)
	}
	if err != nil {
		return "", retainedAuthorityError(err)
	}
	after, err := r.repository.ReadCompletionProgress(ctx, claim)
	if err != nil || !reflect.DeepEqual(p, after) || ctx.Err() != nil {
		return "", retainedAuthorityError(err)
	}
	proof, err := retainedProof(p.Operation, intent, outcome, observed)
	if err != nil {
		return "", err
	}
	return proof.EvidenceDigest, nil
}
