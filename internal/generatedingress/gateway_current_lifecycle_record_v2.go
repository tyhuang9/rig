package generatedingress

import (
	"context"
	"reflect"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

// Only revision zero can have an uninitialized serving authority. A later
// serving baseline must name the publish intent from the preceding completed
// operation in the guarded SQL history.
func previousServingAuthorityV2(progress applifecycle.WorkerProgress) (gatewayCurrentAppliedAuthorityV2, bool) {
	op, previous := progress.Operation, progress.PreviousPublication
	if op.ExpectedRevision == 0 {
		return gatewayCurrentAppliedAuthorityV2{DesiredMode: gatewayCurrentDesiredUninitializedV2}, previous == nil
	}
	if previous == nil || previous.WriterAttempt < 1 || previous.JobID == op.JobID ||
		previous.Key != (applifecycle.EffectKey{Boundary: applifecycle.BoundaryPublish}) {
		return gatewayCurrentAppliedAuthorityV2{}, false
	}
	req := previous.Request
	digest, err := canonicalDigest(req)
	if err != nil || digest != previous.RequestDigest || req.Version != 1 || req.OperationID != previous.JobID ||
		req.ApplicationID != op.ApplicationID || req.DesiredRevision != op.ExpectedRevision ||
		req.Boundary != applifecycle.BoundaryPublish || req.ComponentName != "" || req.Mode != applifecycle.EffectCommand {
		return gatewayCurrentAppliedAuthorityV2{}, false
	}
	return gatewayCurrentAppliedAuthorityV2{
		DesiredMode: gatewayCurrentDesiredRunningV2, DesiredRevision: req.DesiredRevision,
		Lifecycle: &gatewayCurrentLifecycleAuthorityV2{
			OperationID: previous.JobID, PinsDigest: req.PinsDigest,
			Boundary: gatewayCurrentLifecyclePublishV2, IntentDigest: previous.RequestDigest,
		},
	}, true
}

// The original anchor includes the previous authority, which the protected
// write replaced. Rebuild just that app in a detached copy and verify the
// original anchor, then replay the proposal in memory. Other apps may have
// advanced independently. Never install or command the reconstructed state.
func recoverRecordedWithdrawalV2(state gatewayCurrentRouteStateV2, progress applifecycle.WorkerProgress,
	intent applifecycle.Intent,
) (gatewayWithdrawalPlanV2, error) {
	authority, ok := previousServingAuthorityV2(progress)
	if !ok || state.Revision < 2 || !validGatewayCurrentRouteStateV2(state) {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	before := cloneGatewayCurrentRouteStateV2(state)
	id := progress.Operation.ApplicationID
	app := before.Apps[id]
	app.Traffic, app.Authority = gatewayCurrentTrafficServingV2, authority
	before.Apps[id] = app
	before.Revision--
	var err error
	before.Digest, err = gatewayCurrentRouteStateDigestV2(before)
	if err != nil {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	plan, err := proposeGatewayWithdrawalV2(before, progress, intent)
	if err != nil || !reflect.DeepEqual(plan.Effective, state) {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	plan.Recorded = true
	return plan, nil
}

type gatewayWithdrawalJournal interface {
	gatewayWithdrawalRepository
	CommitWithdrawal(context.Context, applifecycle.WorkerClaim, applifecycle.WithdrawalObservation) error
}

// The worker already owns the outer deployment-effects lease. Keep both
// gateway locks through receipt commit, including retries after process loss.
// Never expose a proof for submission in a later worker attempt.
func (d gatewayWithdrawalDriver) withdraw(ctx context.Context, repo gatewayWithdrawalJournal,
	claim applifecycle.WorkerClaim,
) (result error) {
	m := d.manager
	if m == nil || repo == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	leave, err := deploymenteffects.EnterScope(ctx, m.options.WorkingDirectory)
	if err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	defer leave()
	unlock, err := m.lockGateway(ctx)
	if err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	defer func() {
		if unlock() != nil {
			result = gatewayCurrentPhysicalDriverError(ctx)
		}
	}()
	observation, err := d.recordLocked(ctx, repo, claim)
	if err != nil || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() ||
		repo.CommitWithdrawal(ctx, claim, observation) != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return nil
}

// recordLocked holds the effects scope across physical reconciliation,
// protected replacement and fresh observation. The worker owns both gateway
// locks. A failure after saveNext leaves the pending intent in place. Only a
// fresh observation of the recorded state can then supply receipt evidence.
func (d gatewayWithdrawalDriver) recordLocked(ctx context.Context, repo gatewayWithdrawalRepository,
	claim applifecycle.WorkerClaim,
) (applifecycle.WithdrawalObservation, error) {
	invalid := func() (applifecycle.WithdrawalObservation, error) {
		return applifecycle.WithdrawalObservation{}, gatewayCurrentPhysicalDriverError(ctx)
	}
	m := d.manager
	if m == nil {
		return invalid()
	}
	leave, err := deploymenteffects.EnterScope(ctx, m.options.WorkingDirectory)
	if err != nil {
		return invalid()
	}
	defer leave()
	plan, err := m.prepareGatewayWithdrawalLocked(ctx, repo, claim)
	if err != nil || d.applyLocked(ctx, repo, claim, plan) != nil {
		return invalid()
	}
	if !plan.Recorded && plan.Intent.Request.Mode == applifecycle.EffectCommand {
		selected, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
		if err != nil || selected.Legacy != nil || selected.V2 == nil || selected.V2.Store == nil ||
			selected.V2.Source.Kind != gatewayCurrentSelectionRebind || !reflect.DeepEqual(selected.V2.State, plan.Before) {
			return invalid()
		}
		if _, err := d.withdrawalTargetLocked(ctx, repo, claim, plan); err != nil ||
			selected.V2.Store.saveNext(plan.Before, plan.Effective) != nil {
			return invalid()
		}
		plan.Recorded = true
		if d.observeLocked(ctx, repo, claim, plan) != nil {
			return invalid()
		}
	}
	if ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
		return invalid()
	}
	return applifecycle.WithdrawalObservation{
		Attempt: claim.Attempt(), IntentDigest: plan.Intent.RequestDigest, RouteDigest: plan.Effective.Digest,
	}, nil
}
