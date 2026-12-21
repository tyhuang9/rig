package generatedingress

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/hostd/hostd/internal/applifecycle"
)

type gatewayCompletionJournal interface {
	ReadCompletionProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
	RetainCompletion(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
	CommitCompletion(context.Context, applifecycle.WorkerClaim, applifecycle.CompletionObservation) error
}

// CompleteRetained only observes. A missing or drifted postcondition
// requires reconciliation outside the immutable completed effects.
func (domain *GeneratedDomain) CompleteRetained(ctx context.Context, db *sql.DB, claim applifecycle.WorkerClaim,
	observe func() (string, error),
) error {
	if !domain.validRetainedGateway(ctx, db) || observe == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	repo := applifecycle.New(db)
	if _, err := repo.ReadCompletionProgress(ctx, claim); err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	m := domain.Gateway()
	leave, err := m.enterGeneratedDomainTypedMutation(ctx)
	if err != nil {
		return err
	}
	defer leave()
	d := gatewayWithdrawalDriver{newGatewayWithdrawalObserver(m)}
	return d.complete(ctx, repo, claim, observe)
}

func (d gatewayWithdrawalDriver) complete(ctx context.Context, repo gatewayCompletionJournal, claim applifecycle.WorkerClaim,
	observe func() (string, error),
) error {
	if repo == nil || observe == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return d.withLifecycleLocks(ctx, claim, func() error {
		return d.completeLocked(ctx, repo, claim, observe)
	})
}

func completionRouteMatches(state gatewayCurrentRouteStateV2, p applifecycle.WorkerProgress, attempt int) bool {
	intent, err := p.CompletionRoute()
	if err != nil || intent.WriterAttempt > attempt {
		return false
	}
	if p.Operation.Action != applifecycle.Stop {
		plan, err := publicationPlanForIntentV2(state, p, attempt, intent)
		return err == nil && plan.Recorded
	}
	if intent.Request.Mode == applifecycle.EffectCommand {
		_, err = recoverRecordedWithdrawalV2(state, p, intent)
		return err == nil
	}
	// A repeated Stop leaves the original stopped authority in place.
	authority, ok := previousStoppedAuthorityV2(p)
	if !ok || !reflect.DeepEqual(state.Apps[p.Operation.ApplicationID].Authority, authority) {
		return false
	}
	_, err = proposeGatewayWithdrawalV2(state, p, intent)
	return err == nil
}

func (d gatewayWithdrawalDriver) completeLocked(ctx context.Context, repo gatewayCompletionJournal, claim applifecycle.WorkerClaim,
	observe func() (string, error),
) error {
	fail := func() error { return gatewayCurrentPhysicalDriverError(ctx) }
	p, err := repo.ReadCompletionProgress(ctx, claim)
	if err != nil || p.Operation.JobID != claim.JobID() {
		return fail()
	}
	target, state, err := d.selectedWithdrawalLocked(ctx)
	if err != nil || !completionRouteMatches(state, p, claim.Attempt()) {
		return fail()
	}
	projection, ok := gatewayLifecycleProjection(target, state)
	if !ok {
		return fail()
	}
	if len(p.Pending) == 0 {
		retained, err := repo.RetainCompletion(ctx, claim)
		if err != nil || !reflect.DeepEqual(retained.Operation, p.Operation) || !completionRouteMatches(state, retained, claim.Attempt()) {
			return fail()
		}
		p = retained
	}
	intent, err := p.PendingCompletion()
	if err != nil || intent.WriterAttempt > claim.Attempt() {
		return fail()
	}
	check := func() bool {
		current, installed, err := d.selectedWithdrawalLocked(ctx)
		if err != nil || !reflect.DeepEqual(target, current) || !reflect.DeepEqual(state, installed) {
			return false
		}
		progress, err := repo.ReadCompletionProgress(ctx, claim)
		return err == nil && reflect.DeepEqual(p, progress) && ctx.Err() == nil && !d.manager.gatewayRebindAdmissionBlocked()
	}
	if !check() {
		return fail()
	}
	first, err := observe()
	if err != nil || !validSHA256(first) || !d.matchesLifecycleProjection(ctx, target, state, projection) || !check() {
		return fail()
	}
	last, err := observe()
	if err != nil || last != first || !check() {
		return fail()
	}
	if repo.CommitCompletion(ctx, claim, applifecycle.CompletionObservation{
		Attempt: claim.Attempt(), IntentDigest: intent.RequestDigest, RouteDigest: state.Digest, RuntimeDigest: last,
	}) != nil {
		return fail()
	}
	return nil
}
