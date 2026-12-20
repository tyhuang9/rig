package generatedingress

import (
	"context"
	"errors"
	"math"
	"reflect"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

var errGatewayWithdrawalPlan = errors.New("generated ingress withdrawal plan unavailable")

type gatewayWithdrawalRepository interface {
	ReadWithdrawalProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
	RetainWithdrawal(context.Context, applifecycle.WorkerClaim, applifecycle.AppRouteAnchor) (applifecycle.WorkerProgress, error)
}

// Both states are detached. An observation-only plan leaves the entire
// protected record unchanged, including authority and revision.
type gatewayWithdrawalPlanV2 struct {
	Before    gatewayCurrentRouteStateV2
	Effective gatewayCurrentRouteStateV2
	Intent    applifecycle.Intent
	// Recorded means the protected withdrawal was already committed. The
	// original SQL intent may still be pending, but commands are forbidden.
	Recorded bool
}

// prepareGatewayWithdrawalLocked runs under the worker's effects lease and
// both gateway locks. The short journal transaction ends before the second
// protected read. A lost or refused readback leaves the intent unresolved.
// This function never writes a protected file, changes traffic or attests it.
func (m *Manager) prepareGatewayWithdrawalLocked(ctx context.Context, repo gatewayWithdrawalRepository,
	claim applifecycle.WorkerClaim,
) (gatewayWithdrawalPlanV2, error) {
	if m == nil || repo == nil || claim.JobID() == "" || claim.Attempt() < 1 ||
		m.options.RebindFenceCheck == nil || m.gatewayRebindAdmissionBlocked() {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	leave, err := deploymenteffects.EnterScope(ctx, m.options.WorkingDirectory)
	if err != nil {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	defer leave()
	progress, err := repo.ReadWithdrawalProgress(ctx, claim)
	if err != nil || progress.Complete || progress.Boundary != applifecycle.BoundaryWithdraw ||
		progress.Operation.JobID != claim.JobID() || progress.Operation.Pins.Route.Version != applifecycle.RouteAnchorVersionV2 {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	op := progress.Operation
	retained := progress
	if len(progress.Pending) == 0 {
		anchor, err := m.readGatewayLifecycleRouteAnchorLocked(ctx, op.ApplicationID, op.Pins)
		if err != nil {
			return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
		}
		retained, err = repo.RetainWithdrawal(ctx, claim, anchor)
		if err != nil || !reflect.DeepEqual(retained.Operation, op) {
			return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
		}
	}
	selection, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
	if err != nil || selection.V2 == nil || selection.Legacy != nil {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	plan, err := gatewayCurrentWithdrawalPlanV2(selection.V2.State, retained)
	if err != nil || ctx.Err() != nil || m.options.RebindFenceCheck(ctx) != nil {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	confirmed, err := repo.ReadWithdrawalProgress(ctx, claim)
	if err != nil || !reflect.DeepEqual(confirmed, retained) || plan.Intent.WriterAttempt > claim.Attempt() ||
		ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	return plan, nil
}

func gatewayCurrentWithdrawalPlanV2(state gatewayCurrentRouteStateV2,
	progress applifecycle.WorkerProgress,
) (gatewayWithdrawalPlanV2, error) {
	intent, err := progress.PendingWithdrawal()
	if err != nil {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	op := progress.Operation
	if intent.Request.Mode == applifecycle.EffectCommand && state.Apps[op.ApplicationID].Traffic == gatewayCurrentTrafficDormantV2 {
		return recoverRecordedWithdrawalV2(state, progress, intent)
	}
	return proposeGatewayWithdrawalV2(state, progress, intent)
}

func proposeGatewayWithdrawalV2(state gatewayCurrentRouteStateV2, progress applifecycle.WorkerProgress,
	intent applifecycle.Intent,
) (gatewayWithdrawalPlanV2, error) {
	op := progress.Operation
	if _, err := gatewayCurrentLifecycleRouteAnchorV2(state, op.ApplicationID, op.Pins); err != nil {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	target := state.Apps[op.ApplicationID]
	if target.Authority.DesiredRevision > op.ExpectedRevision {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	effective := cloneGatewayCurrentRouteStateV2(state)
	if intent.Request.Mode == applifecycle.EffectCommand {
		// Only a running Stop or Restart has a withdrawal command. A repeated
		// Stop on a dormant route must not replace the last traffic authority.
		previous, ok := previousServingAuthorityV2(progress)
		if state.Revision == math.MaxUint64 || !ok || !reflect.DeepEqual(target.Authority, previous) {
			return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
		}
		desired := gatewayCurrentDesiredStoppedV2
		if op.Action == applifecycle.Restart {
			desired = gatewayCurrentDesiredRunningV2
		}
		app := effective.Apps[op.ApplicationID]
		app.Traffic = gatewayCurrentTrafficDormantV2
		app.Authority = gatewayCurrentAppliedAuthorityV2{
			DesiredMode: desired, DesiredRevision: op.DesiredRevision,
			Lifecycle: &gatewayCurrentLifecycleAuthorityV2{
				OperationID: op.JobID, PinsDigest: op.PinsDigest,
				Boundary: gatewayCurrentLifecycleWithdrawV2, IntentDigest: intent.RequestDigest,
			},
		}
		effective.Apps[op.ApplicationID] = app
		effective.Revision++
		var err error
		effective.Digest, err = gatewayCurrentRouteStateDigestV2(effective)
		if err != nil {
			return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
		}
	}
	// Refuse an unrenderable projection before any physical command.
	// No challenge or configuration bytes escape.
	body, err := gatewayCurrentPhysicalConfigBytesV2(effective)
	clear(body)
	if err != nil {
		return gatewayWithdrawalPlanV2{}, errGatewayWithdrawalPlan
	}
	return gatewayWithdrawalPlanV2{Before: cloneGatewayCurrentRouteStateV2(state), Effective: effective, Intent: intent}, nil
}
