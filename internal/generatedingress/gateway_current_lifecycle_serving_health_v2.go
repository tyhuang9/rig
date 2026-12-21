package generatedingress

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/hostd/hostd/internal/applifecycle"
)

// WithServingHealthGateway never withdraws or publishes traffic. Require the
// selected serving route to match the Start's original anchor and history
// throughout the synchronous worker's health checks.
func (domain *GeneratedDomain) WithServingHealthGateway(ctx context.Context, db *sql.DB,
	claim applifecycle.WorkerClaim, run func(func() error) error,
) error {
	if !domain.validRetainedGateway(ctx, db) || run == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	read := applifecycle.New(db).ReadServingHealthProgress
	if _, err := read(ctx, claim); err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	m := domain.Gateway()
	leave, err := m.enterGeneratedDomainTypedMutation(ctx)
	if err != nil {
		return err
	}
	defer leave()
	d := gatewayWithdrawalDriver{newGatewayWithdrawalObserver(m)}
	return d.withServingHealth(ctx, read, claim, run)
}

func (d gatewayWithdrawalDriver) withServingHealth(ctx context.Context, read deliveryReader,
	claim applifecycle.WorkerClaim, run func(func() error) error,
) error {
	if read == nil || run == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return d.withLifecycleLocks(ctx, claim, func() error {
		initial, err := read(ctx, claim)
		if err != nil || initial.Operation.JobID != claim.JobID() {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		target, state, err := d.selectedWithdrawalLocked(ctx)
		if err != nil {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		projection, ok := gatewayLifecycleProjection(target, state)
		if !ok {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		return runWithGatewayRecheck(ctx, run, func() error {
			p, err := read(ctx, claim)
			if err != nil || !reflect.DeepEqual(initial.Operation, p.Operation) || !servingHealthMatches(state, p, claim) {
				return gatewayCurrentPhysicalDriverError(ctx)
			}
			// The health intent may be retained between checks, never
			// during a probe. Keep the protected selection fixed throughout.
			selected := func() bool {
				t, s, err := d.selectedWithdrawalLocked(ctx)
				return err == nil && reflect.DeepEqual(target, t) && reflect.DeepEqual(state, s)
			}
			if !selected() || !d.matchesLifecycleProjection(ctx, target, state, projection) || !selected() {
				return gatewayCurrentPhysicalDriverError(ctx)
			}
			after, err := read(ctx, claim)
			if err != nil || !reflect.DeepEqual(p, after) || ctx.Err() != nil || d.manager.gatewayRebindAdmissionBlocked() {
				return gatewayCurrentPhysicalDriverError(ctx)
			}
			return nil
		})
	})
}

func servingHealthMatches(state gatewayCurrentRouteStateV2, p applifecycle.WorkerProgress, claim applifecycle.WorkerClaim) bool {
	op := p.Operation
	if op.JobID != claim.JobID() || op.Action != applifecycle.Start || op.Pins.BaselineDisposition != applifecycle.BaselineRunning ||
		op.Pins.Route.Version != applifecycle.RouteAnchorVersionV2 || op.Pins.Route.SelectedLineageKind != "gateway_rebind" ||
		p.Boundary != applifecycle.BoundaryHealth || p.Complete || p.CompletedWithdrawal != nil || p.CompletedPublication != nil {
		return false
	}
	previous, ok := previousServingAuthorityV2(p)
	if !ok || !reflect.DeepEqual(state.Apps[op.ApplicationID].Authority, previous) {
		return false
	}
	_, err := gatewayCurrentLifecycleRouteAnchorV2(state, op.ApplicationID, op.Pins)
	return err == nil
}
