package generatedingress

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"slices"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

// This observer can check an already installed withdrawal on a rebind
// generation. It cannot install a config, commit state or issue a receipt.
type gatewayWithdrawalObserver struct {
	managerGatewayCurrentPhysicalRuntime
	preflight    func(gatewayProfileBinding) error
	servingProbe gatewayV2HostStatusProbe
}

func newGatewayWithdrawalObserver(m *Manager) gatewayWithdrawalObserver {
	return gatewayWithdrawalObserver{
		managerGatewayCurrentPhysicalRuntime: managerGatewayCurrentPhysicalRuntime{
			manager: m, containerProbe: m.probeGatewayV2ContainerChallenge,
			hostProbe: func(ctx context.Context, address string, port uint16, host, path string) gatewayV2HostProbeResult {
				return probeGatewayV2HostResponse(ctx, address, port, host, path, true)
			},
		},
		preflight:    gatewayV2SelectedInterfacePreflight,
		servingProbe: probeGatewayV2HostStatus,
	}
}

// The worker holds both gateway locks. Reconstruct the expected projection
// from protected and guarded reads on each side of the physical observation.
// A previous observation never grants permission for a later effect.
func (d gatewayWithdrawalObserver) observeLocked(ctx context.Context, repo gatewayWithdrawalRepository,
	claim applifecycle.WorkerClaim, plan gatewayWithdrawalPlanV2,
) error {
	m := d.manager
	if m == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	leave, err := deploymenteffects.EnterScope(ctx, m.options.WorkingDirectory)
	if err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	defer leave()
	target, err := d.withdrawalTargetLocked(ctx, repo, claim, plan)
	if err != nil || !d.matchesWithdrawal(ctx, target, plan.Effective) {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	confirmed, err := d.withdrawalTargetLocked(ctx, repo, claim, plan)
	if err != nil || !reflect.DeepEqual(target, confirmed) || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return nil
}

func (d gatewayWithdrawalObserver) withdrawalTargetLocked(ctx context.Context, repo gatewayWithdrawalRepository,
	claim applifecycle.WorkerClaim, plan gatewayWithdrawalPlanV2,
) (gatewayCurrentPhysicalTarget, error) {
	invalid := func() (gatewayCurrentPhysicalTarget, error) {
		return gatewayCurrentPhysicalTarget{}, gatewayCurrentPhysicalDriverError(ctx)
	}
	if repo == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return invalid()
	}
	target, state, err := d.selectedWithdrawalLocked(ctx)
	if err != nil {
		return invalid()
	}
	progress, err := repo.ReadWithdrawalProgress(ctx, claim)
	if err != nil || progress.Operation.JobID != claim.JobID() || plan.Intent.WriterAttempt > claim.Attempt() {
		return invalid()
	}
	expected, err := gatewayCurrentWithdrawalPlanV2(state, progress)
	if err != nil || !reflect.DeepEqual(expected, plan) || ctx.Err() != nil || d.manager.gatewayRebindAdmissionBlocked() {
		return invalid()
	}
	return target, nil
}

func (d gatewayWithdrawalObserver) selectedWithdrawalLocked(ctx context.Context) (gatewayCurrentPhysicalTarget, gatewayCurrentRouteStateV2, error) {
	m := d.manager
	if m == nil || d.preflight == nil || d.hostProbe == nil || d.servingProbe == nil || d.containerProbe == nil ||
		m.options.RebindFenceCheck == nil ||
		ctx == nil || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
		return gatewayCurrentPhysicalTarget{}, gatewayCurrentRouteStateV2{}, gatewayCurrentPhysicalDriverError(ctx)
	}
	selected, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
	if err != nil || selected.Legacy != nil || selected.V2 == nil ||
		selected.V2.Source.Kind != gatewayCurrentSelectionRebind || selected.V2.Source.State == nil {
		return gatewayCurrentPhysicalTarget{}, gatewayCurrentRouteStateV2{}, gatewayCurrentPhysicalDriverError(ctx)
	}
	target, err := gatewayCurrentPhysicalTargetFor(selected.V2.Source, *selected.V2.Source.State, nil, nil)
	if err != nil || d.preflight(selected.V2.State.Profile) != nil || m.options.RebindFenceCheck(ctx) != nil {
		return gatewayCurrentPhysicalTarget{}, gatewayCurrentRouteStateV2{}, gatewayCurrentPhysicalDriverError(ctx)
	}
	return target, selected.V2.State, nil
}

// Use the terminal for immutable Docker ownership only. The V2 projection
// supplies the retained network census and the separate serving endpoints.
func gatewayWithdrawalProjection(target gatewayCurrentPhysicalTarget, state gatewayCurrentRouteStateV2) (gatewayCurrentProjectionV2, bool) {
	projection, ok := gatewayLifecycleProjection(target, state)
	return projection, ok && len(projection.DormantApps) > 0
}

func gatewayLifecycleProjection(target gatewayCurrentPhysicalTarget, state gatewayCurrentRouteStateV2) (gatewayCurrentProjectionV2, bool) {
	projection, err := projectGatewayCurrentStateV2(state)
	if err != nil || state.SourceV1 == nil ||
		!validGatewayCurrentPhysicalTarget(target) || target.Pending != nil || target.LANRecovery != nil ||
		state.SourceV1.Digest != target.State.Digest || state.SourceV1.Revision != target.State.Revision ||
		!gatewayCurrentV2MatchesSelectedOrigin(state, gatewayCurrentSelection{
			Kind: gatewayCurrentSelectionRebind, Lineage: target.Lineage, State: &target.State,
		}) {
		return gatewayCurrentProjectionV2{}, false
	}
	for _, app := range projection.RetainedApps {
		for _, endpoint := range app.Route.Endpoints {
			if normalizeID(endpoint.ContainerID) == target.Resources.FinalContainer.ID {
				return gatewayCurrentProjectionV2{}, false
			}
		}
	}
	return projection, true
}

func (d gatewayWithdrawalObserver) matchesWithdrawal(ctx context.Context, target gatewayCurrentPhysicalTarget,
	state gatewayCurrentRouteStateV2,
) bool {
	projection, ok := gatewayWithdrawalProjection(target, state)
	return ok && d.matchesLifecycleProjection(ctx, target, state, projection)
}

func (d gatewayWithdrawalObserver) matchesLifecycleProjection(ctx context.Context, target gatewayCurrentPhysicalTarget,
	state gatewayCurrentRouteStateV2, projection gatewayCurrentProjectionV2,
) bool {
	expected, err := gatewayCurrentPhysicalConfigBytesV2(state)
	if err != nil {
		return false
	}
	defer clear(expected)
	first, err := d.readRouteInventory(ctx, target, projection.NetworkOwners, projection.ServingRoutes)
	if err != nil {
		return false
	}
	defer clearGatewayCurrentPhysicalInventory(&first)
	if !first.Final.Running || rejectGeneratedDomainDuplicateJSONKeys(first.LiveConfig) != nil ||
		rejectGeneratedDomainDuplicateJSONKeys(first.RestartConfig) != nil ||
		!sameCaddyConfig(expected, first.LiveConfig) || !sameCaddyConfig(expected, first.RestartConfig) ||
		ctx.Err() != nil || d.manager.gatewayRebindAdmissionBlocked() ||
		!d.manager.proveGatewayRouteEndpointTransports(ctx, first.Final.ID, projection.ServingRoutes) ||
		!d.checkListeners(ctx, first.Final.ID, state, projection) {
		return false
	}
	second, err := d.readRouteInventory(ctx, target, projection.NetworkOwners, projection.ServingRoutes)
	defer clearGatewayCurrentPhysicalInventory(&second)
	return err == nil && reflect.DeepEqual(first, second) && ctx.Err() == nil && !d.manager.gatewayRebindAdmissionBlocked()
}

func (d gatewayWithdrawalObserver) checkListeners(ctx context.Context, id string, state gatewayCurrentRouteStateV2,
	projection gatewayCurrentProjectionV2,
) bool {
	return d.checkWithdrawalListeners(ctx, id, state, projection, "")
}

// During withdrawal only the retiring app may have unhealthy upstreams.
// Caddy must still own and answer its static challenge on every bound listener.
func (d gatewayWithdrawalObserver) checkWithdrawalListeners(ctx context.Context, id string, state gatewayCurrentRouteStateV2,
	projection gatewayCurrentProjectionV2, withdrawing string,
) bool {
	token, err := gatewayCurrentPhysicalProbeTokenV2Validated(state)
	dormant, dormantErr := gatewayCurrentDormantExpectationsV2(state)
	if err != nil || dormantErr != nil || ctx.Err() != nil || projection.StateDigest != state.Digest {
		return false
	}
	const local = "127.0.0.1"
	localPort, lan := d.manager.options.HostPort, state.Profile.SelectedIPv4
	empty := func(address string, port uint16, host, path string) bool {
		r := d.hostProbe(ctx, address, port, host, path)
		return ctx.Err() == nil && r.Connected && r.Responded && r.Status == http.StatusNotFound && r.Body == ""
	}
	absent := func(address string, port uint16, host, challenge string) bool {
		return empty(address, port, host, gatewayV2ChallengePathPrefix+challenge) &&
			empty(address, port, host, "/") && empty(address, port, host, "/api") && empty(address, port, host, "/api/")
	}
	// A serving app can legitimately return its own 404 at the root. Probe
	// the ordinary route independently of Caddy's static challenge handler.
	responds := func(address string, port uint16, host string) bool {
		r := d.servingProbe(ctx, address, port, host, "/")
		return ctx.Err() == nil && r.Connected && r.Responded && r.Status >= 200 && r.Status < 500
	}
	present := func(port uint16, challenge string) bool {
		return exactGatewayV2HostChallenge(ctx, d.hostProbe, lan, port, lan, challenge) &&
			d.containerProbe(ctx, id, state.Network.ContainerIPv4, port, lan, challenge) && ctx.Err() == nil
	}
	if !empty(local, localPort, "wrong.invalid", "/") {
		return false
	}
	for _, appID := range slices.Sorted(maps.Keys(projection.ServingRoutes)) {
		host := appID + ".rig.localhost"
		if !exactGatewayV2HostChallenge(ctx, d.hostProbe, local, localPort, host, gatewayV2AppChallenge(token, appID)) ||
			(appID != withdrawing && !responds(local, localPort, host)) {
			return false
		}
	}
	for port := state.Profile.PortStart; port <= state.Profile.PortEnd; port++ {
		if d.manager.gatewayRebindAdmissionBlocked() || !present(port, gatewayV2PortChallenge(token, port)) || !empty(lan, port, "wrong.invalid", "/") {
			return false
		}
		loopback := d.hostProbe(ctx, local, port, lan, "/")
		if ctx.Err() != nil || loopback.Connected || loopback.Responded {
			return false
		}
		if assignment, serving := projection.ServingAssignments[port]; serving {
			if !present(port, gatewayV2LANAppChallenge(token, port, assignment)) ||
				(assignment.AppID != withdrawing && !responds(lan, port, lan)) {
				return false
			}
		} else if _, reserved := projection.ReservedPorts[port]; !reserved && !empty(lan, port, lan, "/") {
			return false
		}
	}
	for _, app := range dormant {
		if d.manager.gatewayRebindAdmissionBlocked() || !absent(local, localPort, app.LocalHost, app.LocalAppChallenge) ||
			(app.LAN != nil && !absent(lan, app.LAN.Port, lan, app.LAN.LANAppChallenge)) {
			return false
		}
	}
	return ctx.Err() == nil
}
