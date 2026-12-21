package generatedingress

import (
	"bytes"
	"context"
)

// The restart file must remain dormant until the new live routes have
// answered on every listener. A retry can finish that exact split, but
// cannot repair an unexplained restart-only publication or foreign config.
func (d gatewayWithdrawalDriver) applyPublicationLocked(ctx context.Context, target gatewayCurrentPhysicalTarget,
	plan gatewayPublicationPlanV2, projection gatewayCurrentProjectionV2, check func() error,
) error {
	m := d.manager
	fail := func() error { return gatewayCurrentPhysicalDriverError(ctx) }
	if plan.Recorded || check == nil {
		return fail()
	}
	before, err := gatewayCurrentPhysicalConfigBytesV2(plan.Before)
	if err != nil {
		return fail()
	}
	defer clear(before)
	after, err := gatewayCurrentPhysicalConfigBytesV2(plan.Effective)
	if err != nil {
		return fail()
	}
	defer clear(after)
	// An already serving Start can only refresh authority after the caller
	// observes both exact configs. Never attempt a repair for this case.
	if plan.Before.Apps[plan.Intent.Request.ApplicationID].Traffic == gatewayCurrentTrafficServingV2 {
		if !sameCaddyConfig(before, after) {
			return fail()
		}
		return nil
	}
	if sameCaddyConfig(before, after) {
		return fail()
	}
	inventory, err := d.readRouteInventory(ctx, target, projection.NetworkOwners, projection.ServingRoutes)
	if err != nil {
		return fail()
	}
	defer clearGatewayCurrentPhysicalInventory(&inventory)
	live, restart := sameCaddyConfig(after, inventory.LiveConfig), sameCaddyConfig(after, inventory.RestartConfig)
	if !inventory.Final.Running || restart && !live ||
		!withdrawalConfigMatches(inventory.LiveConfig, live, before, after) ||
		!withdrawalConfigMatches(inventory.RestartConfig, restart, before, after) {
		return fail()
	}
	if restart {
		return nil
	}
	dormant, ok := gatewayLifecycleProjection(target, plan.Before)
	if !ok {
		return fail()
	}
	guard := func(candidate, next bool) error {
		active, routes := plan.Before, dormant
		if live {
			active, routes = plan.Effective, projection
		}
		if !m.proveGatewayRouteEndpointTransports(ctx, inventory.Final.ID, projection.ServingRoutes) ||
			!d.checkListeners(ctx, inventory.Final.ID, active, routes) {
			return fail()
		}
		current, err := d.readRouteInventory(ctx, target, projection.NetworkOwners, projection.ServingRoutes)
		if err != nil {
			return fail()
		}
		defer clearGatewayCurrentPhysicalInventory(&current)
		if !sameWithdrawalInventory(inventory, current) ||
			!withdrawalConfigMatches(current.LiveConfig, live, before, after) ||
			!withdrawalConfigMatches(current.RestartConfig, restart, before, after) ||
			!m.withdrawalFilesMatch(ctx, target, current.RestartConfig, after, candidate, next) {
			return fail()
		}
		return check()
	}
	commands := gatewayCurrentPhysicalConfigCommands(target)
	if len(commands) != 4 {
		return fail()
	}
	validate, reload, stage, install := commands[0], commands[1], commands[2], commands[3]
	if err := m.copyGatewayV2ConfigGuarded(ctx, inventory.Final.ID, bytes.Clone(after),
		gatewayCurrentPhysicalConfigFilename, func() error { return guard(false, false) }); err != nil {
		return fail()
	}
	run := func(command []string, next bool) bool {
		return guard(true, next) == nil && m.runDiscard(ctx, m.options.CommandTimeout, command...) == nil
	}
	if !run(validate, false) {
		return fail()
	}
	if !live {
		if !run(reload, false) {
			return fail()
		}
		live = true
	}
	if !run(stage, false) || !run(install, true) {
		return fail()
	}
	restart = true
	return guard(true, false)
}
