package generatedingress

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/hostd/hostd/internal/applifecycle"
)

type gatewayPublicationJournal interface {
	ReadPublicationProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
	RetainPublication(context.Context, applifecycle.WorkerClaim, applifecycle.AppRouteAnchor) (applifecycle.WorkerProgress, error)
	CommitPublication(context.Context, applifecycle.WorkerClaim, applifecycle.PublicationObservation) error
}

// PublishRetained is the synchronous worker handoff after health. The runtime
// checks the pinned roster while the gateway independently verifies endpoint
// identities and traffic. Neither a health receipt nor a probe is reusable.
func (domain *GeneratedDomain) PublishRetained(ctx context.Context, db *sql.DB, claim applifecycle.WorkerClaim, healthy func() error) error {
	if !domain.validRetainedGateway(ctx, db) || healthy == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	repo := applifecycle.New(db)
	if _, err := repo.ReadPublicationProgress(ctx, claim); err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	m := domain.Gateway()
	leave, err := m.enterGeneratedDomainTypedMutation(ctx)
	if err != nil {
		return err
	}
	defer leave()
	d := gatewayWithdrawalDriver{newGatewayWithdrawalObserver(m)}
	return d.publish(ctx, repo, claim, healthy)
}

func (d gatewayWithdrawalDriver) publish(ctx context.Context, repo gatewayPublicationJournal, claim applifecycle.WorkerClaim, healthy func() error) error {
	if repo == nil || healthy == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return d.withLifecycleLocks(ctx, claim, func() error {
		return d.publishLocked(ctx, repo, claim, healthy)
	})
}

func (d gatewayWithdrawalDriver) publishLocked(ctx context.Context, repo gatewayPublicationJournal, claim applifecycle.WorkerClaim, healthy func() error) error {
	m := d.manager
	fail := func() error { return gatewayCurrentPhysicalDriverError(ctx) }
	p, err := repo.ReadPublicationProgress(ctx, claim)
	if err != nil || p.Operation.JobID != claim.JobID() || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
		return fail()
	}
	target, state, err := d.selectedWithdrawalLocked(ctx)
	if err != nil {
		return fail()
	}
	if len(p.Pending) == 0 {
		if _, err := publicationSourceV2(state, p, claim.Attempt(), false); err != nil || healthy() != nil {
			return fail()
		}
		retained, err := repo.RetainPublication(ctx, claim, p.Operation.Pins.Route)
		if err != nil || !reflect.DeepEqual(p.Operation, retained.Operation) {
			return fail()
		}
		p = retained
	}
	plan, err := gatewayCurrentPublicationPlanV2(state, p, claim.Attempt())
	if err != nil {
		return fail()
	}
	projection, ok := gatewayLifecycleProjection(target, plan.Effective)
	if !ok {
		return fail()
	}
	// Re-read the exact selection and guarded history after each slow check.
	// Only the expected CAS below may change the protected snapshot.
	check := func() error {
		if ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() || healthy() != nil {
			return fail()
		}
		current, installed, err := d.selectedWithdrawalLocked(ctx)
		if err != nil || !reflect.DeepEqual(current, target) || !reflect.DeepEqual(installed, state) {
			return fail()
		}
		progress, err := repo.ReadPublicationProgress(ctx, claim)
		if err != nil || !reflect.DeepEqual(progress, p) || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
			return fail()
		}
		return nil
	}
	observe := func() bool {
		return check() == nil && d.matchesLifecycleProjection(ctx, target, plan.Effective, projection) && check() == nil
	}
	if !plan.Recorded {
		if check() != nil || d.applyPublicationLocked(ctx, target, plan, projection, check) != nil || !observe() {
			return fail()
		}
		selected, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
		if err != nil || selected.Legacy != nil || selected.V2 == nil || selected.V2.Store == nil ||
			selected.V2.Source.Kind != gatewayCurrentSelectionRebind || !reflect.DeepEqual(selected.V2.State, plan.Before) ||
			check() != nil || selected.V2.Store.saveNext(plan.Before, plan.Effective) != nil {
			return fail()
		}
		state = plan.Effective
	}
	// A lost receipt after the protected write is observation-only, even
	// when someone subsequently changes the live or restart configuration.
	if !observe() || repo.CommitPublication(ctx, claim, applifecycle.PublicationObservation{
		Attempt: claim.Attempt(), IntentDigest: plan.Intent.RequestDigest, RouteDigest: plan.Effective.Digest,
	}) != nil {
		return fail()
	}
	return nil
}
