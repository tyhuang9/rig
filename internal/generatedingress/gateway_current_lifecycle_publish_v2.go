package generatedingress

import (
	"errors"
	"math"
	"reflect"

	"github.com/hostd/hostd/internal/applifecycle"
)

var errGatewayPublicationPlan = errors.New("generated ingress publication plan unavailable")

type gatewayPublicationPlanV2 struct {
	Before, Effective gatewayCurrentRouteStateV2
	Intent            applifecycle.Intent
	Recorded          bool
}

func publicationAuthorityV2(intent applifecycle.Intent, mode gatewayCurrentDesiredModeV2, boundary gatewayCurrentLifecycleBoundaryV2) gatewayCurrentAppliedAuthorityV2 {
	return gatewayCurrentAppliedAuthorityV2{
		DesiredMode: mode, DesiredRevision: intent.Request.DesiredRevision,
		Lifecycle: &gatewayCurrentLifecycleAuthorityV2{
			OperationID: intent.JobID, PinsDigest: intent.Request.PinsDigest,
			Boundary: boundary, IntentDigest: intent.RequestDigest,
		},
	}
}

// A repeated Stop observes an already withdrawn route. Only the original
// command can identify the authority replaced by a later publication.
func previousStoppedAuthorityV2(p applifecycle.WorkerProgress) (gatewayCurrentAppliedAuthorityV2, bool) {
	op, previous := p.Operation, p.PreviousStop
	if previous == nil || previous.WriterAttempt < 1 || previous.JobID == op.JobID ||
		previous.Key != (applifecycle.EffectKey{Boundary: applifecycle.BoundaryWithdraw}) {
		return gatewayCurrentAppliedAuthorityV2{}, false
	}
	req := previous.Request
	digest, err := canonicalDigest(req)
	if err != nil || digest != previous.RequestDigest || req.Version != 1 || req.OperationID != previous.JobID ||
		req.ApplicationID != op.ApplicationID || req.DesiredRevision < 1 || req.DesiredRevision > op.ExpectedRevision ||
		req.Boundary != applifecycle.BoundaryWithdraw || req.ComponentName != "" || req.Mode != applifecycle.EffectCommand {
		return gatewayCurrentAppliedAuthorityV2{}, false
	}
	return publicationAuthorityV2(*previous, gatewayCurrentDesiredStoppedV2, gatewayCurrentLifecycleWithdrawV2), true
}

// Derive the overwritten app identity exclusively from guarded SQL history.
// Rebuild a recorded source on a detached copy. Never use that copy as a
// command permit or a rollback file.
func publicationSourceV2(state gatewayCurrentRouteStateV2, p applifecycle.WorkerProgress, attempt int, recorded bool) (gatewayCurrentRouteStateV2, error) {
	op := p.Operation
	if !validGatewayCurrentRouteStateV2(state) || p.Complete || (p.Boundary != applifecycle.BoundaryPublish && p.Boundary != applifecycle.BoundaryComplete) ||
		op.Pins.Route.SelectedLineageKind != "gateway_rebind" || (op.Action != applifecycle.Start && op.Action != applifecycle.Restart) {
		return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
	}
	var source gatewayCurrentAppliedAuthorityV2
	traffic := gatewayCurrentTrafficDormantV2
	var ok bool
	var withdrawal applifecycle.Intent
	if op.Action == applifecycle.Start && op.Pins.BaselineDisposition == applifecycle.BaselineRunning {
		traffic = gatewayCurrentTrafficServingV2
		source, ok = previousServingAuthorityV2(p)
		if !ok || p.CompletedWithdrawal != nil {
			return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
		}
	} else {
		var err error
		withdrawal, err = p.PublicationWithdrawal()
		if err != nil || withdrawal.WriterAttempt > attempt {
			return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
		}
		if withdrawal.Request.Mode == applifecycle.EffectCommand {
			source = publicationAuthorityV2(withdrawal, gatewayCurrentDesiredRunningV2, gatewayCurrentLifecycleWithdrawV2)
		} else if source, ok = previousStoppedAuthorityV2(p); !ok {
			return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
		}
	}
	before := cloneGatewayCurrentRouteStateV2(state)
	app, found := before.Apps[op.ApplicationID]
	if !found {
		return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
	}
	if recorded {
		if state.Revision < 2 {
			return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
		}
		app.Traffic, app.Authority = traffic, source
		before.Apps[op.ApplicationID] = app
		before.Revision--
		var err error
		before.Digest, err = gatewayCurrentRouteStateDigestV2(before)
		if err != nil {
			return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
		}
	} else if app.Traffic != traffic || !reflect.DeepEqual(app.Authority, source) {
		return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
	}
	// A running Restart has overwritten its original anchor twice by the
	// time a lost publication receipt is recovered. Undo both in memory.
	if withdrawal.Request.Mode == applifecycle.EffectCommand {
		if _, err := recoverRecordedWithdrawalV2(before, p, withdrawal); err != nil {
			return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
		}
	} else if _, err := gatewayCurrentLifecycleRouteAnchorV2(before, op.ApplicationID, op.Pins); err != nil {
		return gatewayCurrentRouteStateV2{}, errGatewayPublicationPlan
	}
	return before, nil
}

func gatewayCurrentPublicationPlanV2(state gatewayCurrentRouteStateV2, p applifecycle.WorkerProgress, attempt int) (gatewayPublicationPlanV2, error) {
	intent, err := p.PendingPublication()
	if err != nil || intent.WriterAttempt > attempt {
		return gatewayPublicationPlanV2{}, errGatewayPublicationPlan
	}
	return publicationPlanForIntentV2(state, p, attempt, intent)
}

func publicationPlanForIntentV2(state gatewayCurrentRouteStateV2, p applifecycle.WorkerProgress, attempt int, intent applifecycle.Intent) (gatewayPublicationPlanV2, error) {
	id := p.Operation.ApplicationID
	authority := publicationAuthorityV2(intent, gatewayCurrentDesiredRunningV2, gatewayCurrentLifecyclePublishV2)
	recorded := reflect.DeepEqual(state.Apps[id].Authority, authority)
	before, err := publicationSourceV2(state, p, attempt, recorded)
	if err != nil || before.Revision == math.MaxUint64 {
		return gatewayPublicationPlanV2{}, errGatewayPublicationPlan
	}
	effective := cloneGatewayCurrentRouteStateV2(before)
	app := effective.Apps[id]
	app.Traffic, app.Authority = gatewayCurrentTrafficServingV2, authority
	effective.Apps[id] = app
	effective.Revision++
	effective.Digest, err = gatewayCurrentRouteStateDigestV2(effective)
	if err != nil || recorded && !reflect.DeepEqual(effective, state) {
		return gatewayPublicationPlanV2{}, errGatewayPublicationPlan
	}
	body, err := gatewayCurrentPhysicalConfigBytesV2(effective)
	clear(body)
	if err != nil {
		return gatewayPublicationPlanV2{}, errGatewayPublicationPlan
	}
	return gatewayPublicationPlanV2{Before: before, Effective: effective, Intent: intent, Recorded: recorded}, nil
}
