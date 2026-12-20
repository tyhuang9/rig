package generatedingress

import (
	"bytes"
	"context"
	"reflect"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

// The worker holds both gateway locks from intent preparation through final
// observation. A successful return is not a receipt or a protected write.
type gatewayWithdrawalDriver struct {
	gatewayWithdrawalObserver
}

func (d gatewayWithdrawalDriver) applyLocked(ctx context.Context, repo gatewayWithdrawalRepository,
	claim applifecycle.WorkerClaim, plan gatewayWithdrawalPlanV2,
) error {
	if plan.Recorded || plan.Intent.Request.Mode == applifecycle.EffectObservationOnly {
		return d.observeLocked(ctx, repo, claim, plan)
	}
	m := d.manager
	if m == nil || plan.Intent.Request.Mode != applifecycle.EffectCommand {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	leave, err := deploymenteffects.EnterScope(ctx, m.options.WorkingDirectory)
	if err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	defer leave()
	target, err := d.withdrawalTargetLocked(ctx, repo, claim, plan)
	if err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	projection, ok := gatewayWithdrawalProjection(target, plan.Effective)
	if !ok {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	before, err := gatewayCurrentPhysicalConfigBytesV2(plan.Before)
	if err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	defer clear(before)
	after, err := gatewayCurrentPhysicalConfigBytesV2(plan.Effective)
	if err != nil || sameCaddyConfig(before, after) {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	defer clear(after)
	inventory, err := d.readRouteInventory(ctx, target, projection.NetworkOwners, projection.ServingRoutes)
	if err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	defer clearGatewayCurrentPhysicalInventory(&inventory)
	live, restart := sameCaddyConfig(after, inventory.LiveConfig), sameCaddyConfig(after, inventory.RestartConfig)
	if !inventory.Final.Running || rejectGeneratedDomainDuplicateJSONKeys(inventory.LiveConfig) != nil ||
		rejectGeneratedDomainDuplicateJSONKeys(inventory.RestartConfig) != nil ||
		(!live && !sameCaddyConfig(before, inventory.LiveConfig)) ||
		(!restart && !sameCaddyConfig(before, inventory.RestartConfig)) {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	if live && restart {
		return d.observeLocked(ctx, repo, claim, plan)
	}

	// Probe before staging. The retiring app may already have stopped, but
	// every neighbor must still serve and every route must belong to Caddy.
	active := plan.Before
	if live {
		active = plan.Effective
	}
	activeProjection, err := projectGatewayCurrentStateV2(active)
	if err != nil || !m.proveGatewayRouteEndpointTransports(ctx, inventory.Final.ID, projection.ServingRoutes) ||
		!d.checkWithdrawalListeners(ctx, inventory.Final.ID, active, activeProjection, plan.Intent.Request.ApplicationID) {
		return gatewayCurrentPhysicalDriverError(ctx)
	}

	// Only the two expected configs can change, and only at their own
	// command boundaries. Do not hold an SQL transaction across Docker I/O.
	guard := func(candidate, next bool) error {
		current, err := d.readRouteInventory(ctx, target, projection.NetworkOwners, projection.ServingRoutes)
		if err != nil {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		defer clearGatewayCurrentPhysicalInventory(&current)
		if !sameWithdrawalInventory(inventory, current) ||
			!withdrawalConfigMatches(current.LiveConfig, live, before, after) ||
			!withdrawalConfigMatches(current.RestartConfig, restart, before, after) ||
			!m.withdrawalFilesMatch(ctx, target, current.RestartConfig, after, candidate, next) {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		confirmed, err := d.withdrawalTargetLocked(ctx, repo, claim, plan)
		if err != nil || !reflect.DeepEqual(confirmed, target) || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		return nil
	}
	commands := gatewayCurrentPhysicalConfigCommands(target)
	if len(commands) != 4 {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	validate, reload, stage, install := commands[0], commands[1], commands[2], commands[3]
	if err := m.copyGatewayV2ConfigGuarded(ctx, inventory.Final.ID, bytes.Clone(after),
		gatewayCurrentPhysicalConfigFilename, func() error { return guard(false, false) }); err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	run := func(command []string, requireNext bool) bool {
		return guard(true, requireNext) == nil && m.runDiscard(ctx, m.options.CommandTimeout, command...) == nil
	}
	if !run(validate, false) {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	// Install the restart file first. A gateway restart following a live
	// withdrawal must never bring back the previous route. On uncertainty
	// stop here. A new invocation observes both files before doing any work.
	if !restart {
		if !run(stage, false) || !run(install, true) {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		restart = true
	}
	if !live {
		if !run(reload, false) {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		live = true
	}
	if err := guard(true, false); err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return d.observeLocked(ctx, repo, claim, plan)
}

func sameWithdrawalInventory(a, b gatewayCurrentPhysicalInventory) bool {
	a.LiveConfig, a.RestartConfig = nil, nil
	b.LiveConfig, b.RestartConfig = nil, nil
	return reflect.DeepEqual(a, b)
}

func withdrawalConfigMatches(actual []byte, withdrawn bool, before, after []byte) bool {
	expected := before
	if withdrawn {
		expected = after
	}
	return rejectGeneratedDomainDuplicateJSONKeys(actual) == nil && sameCaddyConfig(expected, actual)
}
