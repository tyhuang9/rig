package generatedingress

import (
	"context"
	"errors"
	"math"

	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedroute"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

var errGatewayLifecycleAnchor = errors.New("generated ingress lifecycle route anchor unavailable")

// readGatewayLifecycleRouteAnchorLocked requires the gateway and effects
// exclusions. It neither promotes legacy state nor grants permission to mutate
// traffic. Supplied historical pins must match exactly, never be re-anchored.
func (m *Manager) readGatewayLifecycleRouteAnchorLocked(ctx context.Context, appID string,
	pins applifecycle.GeneratedLifecyclePinsV1,
) (applifecycle.AppRouteAnchor, error) {
	if m == nil || m.gatewayRebindAdmissionBlocked() || m.options.RebindFenceCheck == nil {
		return applifecycle.AppRouteAnchor{}, errGatewayLifecycleAnchor
	}
	leave, err := deploymenteffects.EnterScope(ctx, m.options.WorkingDirectory)
	if err != nil {
		return applifecycle.AppRouteAnchor{}, errGatewayLifecycleAnchor
	}
	defer leave()

	selected, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
	if err != nil || selected.V2 == nil || selected.Legacy != nil {
		return applifecycle.AppRouteAnchor{}, errGatewayLifecycleAnchor
	}
	anchor, err := gatewayCurrentLifecycleRouteAnchorV2(selected.V2.State, appID, pins)
	if err != nil || ctx.Err() != nil || m.options.RebindFenceCheck(ctx) != nil || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
		return applifecycle.AppRouteAnchor{}, errGatewayLifecycleAnchor
	}
	return anchor, nil
}

func gatewayCurrentLifecycleRouteAnchorV2(state gatewayCurrentRouteStateV2, appID string,
	pins applifecycle.GeneratedLifecyclePinsV1,
) (applifecycle.AppRouteAnchor, error) {
	app, ok := state.Apps[appID]
	lineage := state.Lineage
	if !ok || lineage.ProtectedGeneration > math.MaxInt64 || !validGatewayCurrentRouteStateV2(state) ||
		!gatewayLifecycleRouteMatchesPins(app, pins) {
		return applifecycle.AppRouteAnchor{}, errGatewayLifecycleAnchor
	}
	// Bind the same immutable fields as sameGatewayCurrentRouteOriginV2.
	// Neighbors and global revision change independently of this operation.
	origin, err := canonicalDigest(struct {
		Purpose                string                             `json:"purpose"`
		Version                uint64                             `json:"version"`
		Lineage                appaccess.GatewayCurrentLineageRef `json:"lineage"`
		Profile                gatewayProfileBinding              `json:"profile"`
		Identity               gatewayCurrentIdentity             `json:"identity"`
		Network                gatewayV2NetworkPlan               `json:"network"`
		TransferManifestDigest string                             `json:"transferManifestDigest"`
		SourceV1               *gatewayCurrentRouteSourceV1       `json:"sourceV1,omitempty"`
		SourceUpgrade          *gatewayCurrentRouteSourceUpgrade  `json:"sourceUpgrade,omitempty"`
	}{
		Purpose: "hostd/generated-ingress/routes/current/v2/lifecycle-origin/v1",
		Version: state.Version, Lineage: lineage, Profile: state.Profile,
		Identity: state.Identity, Network: state.Network, TransferManifestDigest: state.TransferManifestDigest,
		SourceV1: state.SourceV1, SourceUpgrade: state.SourceUpgrade,
	})
	if err != nil {
		return applifecycle.AppRouteAnchor{}, errGatewayLifecycleAnchor
	}
	target, err := gatewayCurrentAppRouteDigestV2(appID, state.Profile, app)
	if err != nil {
		return applifecycle.AppRouteAnchor{}, errGatewayLifecycleAnchor
	}
	anchor := applifecycle.AppRouteAnchor{
		Version: applifecycle.RouteAnchorVersionV2, ProtectedFormatVersion: int(state.Version),
		SelectedLineageKind: string(lineage.Kind), SelectedLineageGeneration: int64(lineage.ProtectedGeneration),
		SelectedLineageOperationID: lineage.OperationID, SelectedLineageTerminalDigest: lineage.TerminalReceiptDigest,
		SelectedLineageJournalDigest: lineage.ProtectedJournalDigest, OriginDigest: origin, TargetRecordDigest: target,
	}
	if pins.Route != (applifecycle.AppRouteAnchor{}) && pins.Route != anchor {
		return applifecycle.AppRouteAnchor{}, errGatewayLifecycleAnchor
	}
	return anchor, nil
}

func gatewayLifecycleRouteMatchesPins(app gatewayCurrentAppRouteV2, pins applifecycle.GeneratedLifecyclePinsV1) bool {
	if pins.Version != 1 || app.Runtime.DeploymentID != pins.DeploymentID || app.Runtime.ReleaseID != pins.ReleaseID ||
		string(app.Runtime.Slot) != pins.Slot || app.Runtime.ActiveGeneration != pins.ActiveGeneration ||
		len(app.Route.Endpoints) != len(pins.Components) {
		return false
	}
	switch pins.BaselineDisposition {
	case applifecycle.BaselineRunning:
		if app.Traffic != gatewayCurrentTrafficServingV2 {
			return false
		}
	case applifecycle.BaselineStopped:
		if app.Traffic != gatewayCurrentTrafficDormantV2 || app.Authority.DesiredMode != gatewayCurrentDesiredStoppedV2 {
			return false
		}
	default:
		return false
	}
	endpoints := make(map[string]generatedroute.RouteEndpoint, len(app.Route.Endpoints))
	for _, endpoint := range app.Route.Endpoints {
		endpoints[endpoint.Component] = endpoint
	}
	for _, c := range pins.Components {
		endpoint, ok := endpoints[c.Name]
		if !ok || endpoint.Role != c.Role || endpoint.ContainerID != c.ContainerID ||
			endpoint.NetworkName != c.NetworkName || endpoint.NetworkAlias != c.NetworkAlias || endpoint.InternalPort != c.InternalPort {
			return false
		}
		delete(endpoints, c.Name)
	}
	return len(endpoints) == 0
}
