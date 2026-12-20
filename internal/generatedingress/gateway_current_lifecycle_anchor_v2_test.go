package generatedingress

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/applifecycle"
)

func gatewayLifecycleAnchorPins(app gatewayCurrentAppRouteV2) applifecycle.GeneratedLifecyclePinsV1 {
	pins := applifecycle.GeneratedLifecyclePinsV1{
		Version: 1, DeploymentID: app.Runtime.DeploymentID, ReleaseID: app.Runtime.ReleaseID,
		ActiveGeneration: app.Runtime.ActiveGeneration, Slot: string(app.Runtime.Slot),
		BaselineDisposition: applifecycle.BaselineRunning,
	}
	for _, e := range app.Route.Endpoints {
		pins.Components = append(pins.Components, applifecycle.RetainedComponent{
			Name: e.Component, Role: e.Role, ContainerID: e.ContainerID,
			NetworkName: e.NetworkName, NetworkAlias: e.NetworkAlias, InternalPort: e.InternalPort,
		})
	}
	return pins
}

func TestGatewayCurrentLifecycleRouteAnchorSelection(t *testing.T) {
	for _, kind := range []string{"gateway_upgrade", "gateway_rebind"} {
		t.Run(kind, func(t *testing.T) {
			f := newGatewayCurrentStateFixture(t)
			state := gatewayCurrentRouteStateV2ForTest(t, f)
			var snapshot appaccess.GatewayRebindRecoverySnapshot
			if kind == "gateway_upgrade" {
				snapshot = gatewayCurrentUpgradeSnapshotForV2Test(t, f)
				state = gatewayCurrentProjectionV2UpgradeFixture(t, f, state)
				if state.Lineage.ProtectedGeneration != 0 || state.Lineage.ProtectedJournalDigest == "" {
					t.Fatal("expected a generation-zero upgrade")
				}
			} else {
				if err := f.store.installBaseline(f.baseline); err != nil {
					t.Fatal(err)
				}
				snapshot = gatewayCurrentRebindSnapshotForV2Test(f)
				if state.Lineage.ProtectedGeneration == 0 || state.Lineage.TerminalReceiptDigest == "" {
					t.Fatal("expected a positive rebind")
				}
			}
			f.manager.options.RebindCurrentStateRepository = gatewayCurrentSelectionRepositoryFunc(
				func(context.Context) (appaccess.GatewayRebindRecoverySnapshot, error) { return snapshot, nil })
			prepareGatewayCurrentPublicManagerTest(f.manager)
			ctx := gatewayCurrentV2TestScope(t, f.manager)
			fenced := false
			f.manager.options.RebindFenceCheck = func(context.Context) error {
				if fenced {
					return errGatewayLifecycleAnchor
				}
				return nil
			}
			unlock, err := f.manager.lockGateway(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := unlock(); err != nil {
					t.Error(err)
				}
			}()
			id := gatewayCurrentRouteStateV2FirstApp(t, state)
			pins := gatewayLifecycleAnchorPins(state.Apps[id])
			read := func() (applifecycle.AppRouteAnchor, error) {
				return f.manager.readGatewayLifecycleRouteAnchorLocked(ctx, id, pins)
			}
			if got, err := read(); err == nil || got != (applifecycle.AppRouteAnchor{}) {
				t.Fatal("legacy state produced an anchor")
			}
			gatewayCurrentInstallV2TestState(t, f.dataRoot, state)
			target, err := gatewayCurrentAppRouteDigestV2(id, state.Profile, state.Apps[id])
			if err != nil {
				t.Fatal(err)
			}
			got, err := read()
			if err != nil || got.Version != applifecycle.RouteAnchorVersionV2 || got.ProtectedFormatVersion != 2 ||
				got.SelectedLineageKind != kind || got.SelectedLineageOperationID != state.Lineage.OperationID ||
				got.SelectedLineageGeneration != int64(state.Lineage.ProtectedGeneration) ||
				got.SelectedLineageJournalDigest != state.Lineage.ProtectedJournalDigest ||
				got.SelectedLineageTerminalDigest != state.Lineage.TerminalReceiptDigest ||
				!validSHA256(got.OriginDigest) || got.TargetRecordDigest != target {
				t.Fatalf("wrong selected evidence: %v", err)
			}
			pins.Route = got
			if replay, err := read(); err != nil || replay != got {
				t.Fatalf("repeated read: %v", err)
			}
			if got, err := f.manager.readGatewayLifecycleRouteAnchorLocked(context.Background(), id, pins); err == nil || got != (applifecycle.AppRouteAnchor{}) {
				t.Fatal("missing deployment effects scope accepted")
			}
			fenced = true
			if got, err := read(); err == nil || got != (applifecycle.AppRouteAnchor{}) {
				t.Fatal("late SQL fence accepted")
			}
			fenced = false
			snapshot.CurrentSource = nil
			if got, err := read(); err == nil || got != (applifecycle.AppRouteAnchor{}) {
				t.Fatal("missing SQL selection accepted")
			}
		})
	}
}

func TestGatewayCurrentLifecycleRouteAnchorScope(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	_, state, neighbor, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	pins := gatewayLifecycleAnchorPins(state.Apps[id])
	anchor, err := gatewayCurrentLifecycleRouteAnchorV2(state, id, pins)
	if err != nil {
		t.Fatal(err)
	}
	pins.Route = anchor
	next := gatewayCurrentProjectionV2Dormant(t, state, neighbor, gatewayCurrentDesiredStoppedV2)
	next.Revision++
	gatewayCurrentProjectionV2Refresh(t, &next)
	pins.Components[0], pins.Components[1] = pins.Components[1], pins.Components[0]
	if got, err := gatewayCurrentLifecycleRouteAnchorV2(next, id, pins); err != nil || got != anchor {
		t.Fatalf("neighbor revision or component order invalidated unchanged target: %v", err)
	}
	for name, change := range map[string]func(*gatewayCurrentRouteStateV2){
		"source":   func(s *gatewayCurrentRouteStateV2) { s.SourceV1.Revision++ },
		"manifest": func(s *gatewayCurrentRouteStateV2) { s.TransferManifestDigest = strings.Repeat("5", 64) },
		"target authority": func(s *gatewayCurrentRouteStateV2) {
			app := s.Apps[id]
			app.Authority = gatewayCurrentRouteStateV2AuthoredAuthority(gatewayCurrentDesiredRunningV2, gatewayCurrentLifecyclePublishV2)
			s.Apps[id] = app
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := cloneGatewayCurrentRouteStateV2(state)
			change(&changed)
			gatewayCurrentProjectionV2Refresh(t, &changed)
			if got, err := gatewayCurrentLifecycleRouteAnchorV2(changed, id, pins); err == nil || got != (applifecycle.AppRouteAnchor{}) {
				t.Fatal("silently replaced immutable anchor")
			}
			fresh, err := gatewayCurrentLifecycleRouteAnchorV2(changed, id, gatewayLifecycleAnchorPins(changed.Apps[id]))
			targetChanged := name == "target authority"
			if err != nil || (fresh.TargetRecordDigest != anchor.TargetRecordDigest) != targetChanged ||
				(fresh.OriginDigest != anchor.OriginDigest) == targetChanged {
				t.Fatalf("incorrect digest scope: %v", err)
			}
		})
	}

	dormant := gatewayCurrentProjectionV2Dormant(t, state, id, gatewayCurrentDesiredStoppedV2)
	if _, err := gatewayCurrentLifecycleRouteAnchorV2(dormant, id, gatewayLifecycleAnchorPins(state.Apps[id])); err == nil {
		t.Fatal("dormant target treated as serving")
	}
	stopped := gatewayLifecycleAnchorPins(dormant.Apps[id])
	stopped.BaselineDisposition = applifecycle.BaselineStopped
	if _, err := gatewayCurrentLifecycleRouteAnchorV2(dormant, id, stopped); err != nil {
		t.Fatalf("stopped baseline: %v", err)
	}
	withdrawn := gatewayCurrentProjectionV2Dormant(t, state, id, gatewayCurrentDesiredRunningV2)
	if _, err := gatewayCurrentLifecycleRouteAnchorV2(withdrawn, id, stopped); err == nil {
		t.Fatal("temporary restart withdrawal treated as stopped")
	}
}

func TestGatewayCurrentLifecycleRouteAnchorRefusal(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	_, state, _, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	for name, change := range map[string]func(*applifecycle.GeneratedLifecyclePinsV1){
		"version":           func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Version++ },
		"deployment":        func(p *applifecycle.GeneratedLifecyclePinsV1) { p.DeploymentID += "x" },
		"release":           func(p *applifecycle.GeneratedLifecyclePinsV1) { p.ReleaseID += "x" },
		"active generation": func(p *applifecycle.GeneratedLifecyclePinsV1) { p.ActiveGeneration++ },
		"slot":              func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Slot = "blue" },
		"traffic":           func(p *applifecycle.GeneratedLifecyclePinsV1) { p.BaselineDisposition = applifecycle.BaselineStopped },
		"baseline":          func(p *applifecycle.GeneratedLifecyclePinsV1) { p.BaselineDisposition = "" },
		"missing":           func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Components = p.Components[:1] },
		"duplicate":         func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Components[1] = p.Components[0] },
		"name":              func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Components[1].Name += "x" },
		"role":              func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Components[1].Role = "server" },
		"container": func(p *applifecycle.GeneratedLifecyclePinsV1) {
			p.Components[1].ContainerID = p.Components[0].ContainerID
		},
		"network": func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Components[1].NetworkName += "x" },
		"alias":   func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Components[1].NetworkAlias += "x" },
		"port":    func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Components[1].InternalPort++ },
		"legacy":  func(p *applifecycle.GeneratedLifecyclePinsV1) { p.Route.ProtectedFormatVersion = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			pins := gatewayLifecycleAnchorPins(state.Apps[id])
			change(&pins)
			if got, err := gatewayCurrentLifecycleRouteAnchorV2(state, id, pins); err == nil || got != (applifecycle.AppRouteAnchor{}) {
				t.Fatal("accepted mismatched lifecycle pins")
			}
		})
	}
	pins := gatewayLifecycleAnchorPins(state.Apps[id])
	if _, err := gatewayCurrentLifecycleRouteAnchorV2(state, "absent", pins); err == nil {
		t.Fatal("missing target accepted")
	}
	state.Revision++
	if _, err := gatewayCurrentLifecycleRouteAnchorV2(state, id, pins); err == nil {
		t.Fatal("stale digest accepted")
	}
	state.Lineage.ProtectedGeneration = uint64(math.MaxInt64) + 1
	gatewayCurrentProjectionV2RefreshDigest(t, &state)
	if _, err := gatewayCurrentLifecycleRouteAnchorV2(state, id, pins); err == nil {
		t.Fatal("generation overflow accepted")
	}
}
