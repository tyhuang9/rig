package generatedingress

import (
	"bytes"
	"context"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

func gatewayWithdrawalProgress(t *testing.T, state gatewayCurrentRouteStateV2, id string, action applifecycle.Action) applifecycle.WorkerProgress {
	t.Helper()
	app := state.Apps[id]
	pins := gatewayLifecycleAnchorPins(app)
	mode := applifecycle.EffectCommand
	if app.Traffic == gatewayCurrentTrafficDormantV2 {
		pins.BaselineDisposition = applifecycle.BaselineStopped
		mode = applifecycle.EffectObservationOnly
	}
	pins.PlanRevision = applifecycle.RevisionRef{ID: "fixture-plan", Number: 1}
	pins.Configuration.PlanRevision = pins.PlanRevision
	sort.Slice(pins.Components, func(i, j int) bool { return pins.Components[i].Name < pins.Components[j].Name })
	for i := range pins.Components {
		c := &pins.Components[i]
		pins.Configuration.RuntimeComponents = append(pins.Configuration.RuntimeComponents, c.Name)
		c.Technology, c.ContainerName, c.ArtifactID = "node", "container-"+c.Name, "artifact-"+c.Name
		c.ImageContentID = "sha256:" + strings.Repeat("4", 64)
		c.BuildDefinitionDigest, c.RunCommandDigest = strings.Repeat("5", 64), strings.Repeat("6", 64)
		c.Limits = applifecycle.RetainedLimits{
			MemoryBytes: 1024, MemorySwapBytes: 1024, CPUQuota: 10000, CPUPeriod: 100000, PIDsLimit: 10,
			LogDriver: "local", LogMaxSize: "1m", LogMaxFiles: 1, HardeningPolicyVersion: "1",
		}
	}
	var err error
	pins.Route, err = gatewayCurrentLifecycleRouteAnchorV2(state, id, pins)
	if err != nil {
		t.Fatal(err)
	}
	op := applifecycle.Operation{
		ApplicationID: id, JobID: "e0c764ab-96c6-4832-a199-02dad24f0426", Action: action, Pins: pins,
		ExpectedRevision: app.Authority.DesiredRevision, DesiredRevision: app.Authority.DesiredRevision + 1,
	}
	op.PinsDigest, err = canonicalDigest(op.Pins)
	if err != nil {
		t.Fatal(err)
	}
	intent := applifecycle.Intent{
		JobID: op.JobID, WriterAttempt: 1, Key: applifecycle.EffectKey{Boundary: applifecycle.BoundaryWithdraw},
		Request: applifecycle.EffectRequestV1{
			Version: 1, OperationID: op.JobID, ApplicationID: id, DesiredRevision: op.DesiredRevision,
			Boundary: applifecycle.BoundaryWithdraw, Mode: mode, PinsDigest: op.PinsDigest,
		},
	}
	intent.RequestDigest, err = canonicalDigest(intent.Request)
	if err != nil {
		t.Fatal(err)
	}
	return applifecycle.WorkerProgress{Operation: op, Boundary: applifecycle.BoundaryWithdraw, Pending: []applifecycle.Intent{intent}}
}

func TestGatewayCurrentLifecycleWithdrawalProjection(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	_, state, neighbor, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	saved := cloneGatewayCurrentRouteStateV2(state)
	port := state.Apps[id].LAN.Raw.Port
	before, err := projectGatewayCurrentStateV2(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []applifecycle.Action{applifecycle.Stop, applifecycle.Restart} {
		t.Run(string(action), func(t *testing.T) {
			progress := gatewayWithdrawalProgress(t, state, id, action)
			plan, err := gatewayCurrentWithdrawalPlanV2(state, progress)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(state, saved) || !reflect.DeepEqual(plan.Before, saved) ||
				!sameGatewayCurrentRouteOriginV2(plan.Effective, saved) || plan.Effective.Revision != saved.Revision+1 ||
				!reflect.DeepEqual(plan.Effective.Apps[neighbor], saved.Apps[neighbor]) {
				t.Fatal("proposal changed origin, baseline or neighbor")
			}
			desired := gatewayCurrentDesiredStoppedV2
			if action == applifecycle.Restart {
				desired = gatewayCurrentDesiredRunningV2
			}
			target := plan.Effective.Apps[id]
			a := target.Authority
			if target.Traffic != gatewayCurrentTrafficDormantV2 || a.DesiredMode != desired ||
				a.DesiredRevision != progress.Operation.DesiredRevision || a.Lifecycle == nil ||
				a.Lifecycle.OperationID != progress.Operation.JobID || a.Lifecycle.IntentDigest != plan.Intent.RequestDigest ||
				a.Lifecycle.PinsDigest != progress.Operation.PinsDigest || a.Lifecycle.Boundary != gatewayCurrentLifecycleWithdrawV2 ||
				target.Runtime != state.Apps[id].Runtime || !reflect.DeepEqual(target.Route, state.Apps[id].Route) ||
				!reflect.DeepEqual(target.LAN, state.Apps[id].LAN) {
				t.Fatal("incorrect target, authority or retained identity")
			}
			after, err := projectGatewayCurrentStateV2(plan.Effective)
			if err != nil || !reflect.DeepEqual(after.ReservedPorts, before.ReservedPorts) ||
				!reflect.DeepEqual(after.NetworkOwners, before.NetworkOwners) ||
				!reflect.DeepEqual(after.ServingRoutes[neighbor], before.ServingRoutes[neighbor]) ||
				after.ReservedPorts[port] != id || !reflect.DeepEqual(after.DormantApps, []string{id}) {
				t.Fatalf("target withdrawal changed ownership or neighbor: %v", err)
			}
			if _, serving := after.ServingRoutes[id]; serving {
				t.Fatal("localhost route remained in serving projection")
			}
			if _, serving := after.ServingAssignments[port]; serving {
				t.Fatal("LAN route remained in serving projection")
			}
			want := gatewayCurrentProjectionV2Dormant(t, state, id, desired)
			if !bytes.Equal(gatewayCurrentProjectionV2ConfigBytes(t, plan.Effective), gatewayCurrentProjectionV2ConfigBytes(t, want)) {
				t.Fatal("withdrawn Caddy configuration differs from dormant projection")
			}
			plan.Effective.Apps[id].Route.Endpoints[0].NetworkAlias = "mutated"
			plan.Effective.Apps[id].LAN.Raw.Port++
			if !reflect.DeepEqual(plan.Before, saved) || !reflect.DeepEqual(state, saved) {
				t.Fatal("proposal aliases retained input")
			}
		})
	}
	stopped := gatewayCurrentProjectionV2Dormant(t, state, id, gatewayCurrentDesiredStoppedV2)
	for _, action := range []applifecycle.Action{applifecycle.Start, applifecycle.Restart, applifecycle.Stop} {
		t.Run("already_stopped_"+string(action), func(t *testing.T) {
			progress := gatewayWithdrawalProgress(t, stopped, id, action)
			plan, err := gatewayCurrentWithdrawalPlanV2(stopped, progress)
			if err != nil || plan.Intent.Request.Mode != applifecycle.EffectObservationOnly ||
				!reflect.DeepEqual(plan.Before, stopped) || !reflect.DeepEqual(plan.Effective, stopped) {
				t.Fatalf("observation changed protected history: %v", err)
			}
		})
	}
}

func TestGatewayCurrentLifecycleWithdrawalRefusal(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	_, state, _, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	for name, mutate := range map[string]func(*applifecycle.WorkerProgress){
		"already complete": func(p *applifecycle.WorkerProgress) { p.Complete = true },
		"wrong boundary":   func(p *applifecycle.WorkerProgress) { p.Boundary = applifecycle.BoundaryPublish },
		"missing":          func(p *applifecycle.WorkerProgress) { p.Pending = nil },
		"extra pending":    func(p *applifecycle.WorkerProgress) { p.Pending = append(p.Pending, p.Pending[0]) },
		"missing sibling":  func(p *applifecycle.WorkerProgress) { p.Missing = []applifecycle.EffectRequestV1{p.Pending[0].Request} },
		"wrong key":        func(p *applifecycle.WorkerProgress) { p.Pending[0].Key.ComponentName = "api" },
		"wrong mode":       func(p *applifecycle.WorkerProgress) { p.Pending[0].Request.Mode = applifecycle.EffectObservationOnly },
		"wrong attempt":    func(p *applifecycle.WorkerProgress) { p.Pending[0].WriterAttempt = 0 },
		"wrong intent":     func(p *applifecycle.WorkerProgress) { p.Pending[0].RequestDigest = strings.Repeat("0", 64) },
		"wrong pins":       func(p *applifecycle.WorkerProgress) { p.Operation.Pins.Components[0].ArtifactID += "x" },
		"foreign request":  func(p *applifecycle.WorkerProgress) { p.Pending[0].Request.ApplicationID += "x" },
		"legacy":           func(p *applifecycle.WorkerProgress) { p.Operation.Pins.Route.Version = 0 },
		"start running":    func(p *applifecycle.WorkerProgress) { p.Operation.Action = applifecycle.Start },
		"revision":         func(p *applifecycle.WorkerProgress) { p.Operation.ExpectedRevision++ },
	} {
		t.Run(name, func(t *testing.T) {
			progress := gatewayWithdrawalProgress(t, state, id, applifecycle.Stop)
			mutate(&progress)
			if plan, err := gatewayCurrentWithdrawalPlanV2(state, progress); err == nil || !reflect.DeepEqual(plan, gatewayWithdrawalPlanV2{}) {
				t.Fatal("invalid snapshot returned a plan")
			}
		})
	}
	progress := gatewayWithdrawalProgress(t, state, id, applifecycle.Stop)
	future := gatewayWithdrawalProgress(t, state, id, applifecycle.Restart)
	future.Operation.ExpectedRevision++
	future.Operation.DesiredRevision++
	future.Pending[0].Request.DesiredRevision++
	future.Pending[0].RequestDigest, _ = canonicalDigest(future.Pending[0].Request)
	if _, err := gatewayCurrentWithdrawalPlanV2(state, future); err == nil {
		t.Fatal("stale serving authority accepted")
	}
	overflow := cloneGatewayCurrentRouteStateV2(state)
	overflow.Revision = math.MaxUint64
	gatewayCurrentProjectionV2Refresh(t, &overflow)
	if _, err := gatewayCurrentWithdrawalPlanV2(overflow, progress); err == nil {
		t.Fatal("revision overflow accepted")
	}
	drift := cloneGatewayCurrentRouteStateV2(state)
	drift.Apps[id].Route.Endpoints[0].NetworkAlias += "-other"
	gatewayCurrentProjectionV2Refresh(t, &drift)
	if _, err := gatewayCurrentWithdrawalPlanV2(drift, progress); err == nil {
		t.Fatal("target drift accepted")
	}
}

type gatewayWithdrawalTestRepository struct {
	progress    applifecycle.WorkerProgress
	retains     int
	afterRetain func()
	blocked     bool
}

func (r *gatewayWithdrawalTestRepository) ReadWithdrawalProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	if r.blocked {
		return applifecycle.WorkerProgress{}, applifecycle.ErrEffectNotAuthorized
	}
	if r.retains == 0 {
		p := r.progress
		p.Missing = []applifecycle.EffectRequestV1{p.Pending[0].Request}
		p.Pending = nil
		return p, nil
	}
	return r.progress, nil
}

func (r *gatewayWithdrawalTestRepository) RetainWithdrawal(_ context.Context, _ applifecycle.WorkerClaim, a applifecycle.AppRouteAnchor) (applifecycle.WorkerProgress, error) {
	if a != r.progress.Operation.Pins.Route {
		return applifecycle.WorkerProgress{}, errGatewayWithdrawalPlan
	}
	r.retains++
	result := r.progress
	if r.afterRetain != nil {
		r.afterRetain()
	}
	return result, nil
}

func TestGatewayCurrentLifecycleWithdrawalSelectedUpgrade(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	state := gatewayCurrentProjectionV2UpgradeFixture(t, f, gatewayCurrentRouteStateV2ForTest(t, f))
	id := gatewayCurrentRouteStateV2FirstApp(t, state)
	snapshot := gatewayCurrentUpgradeSnapshotForV2Test(t, f)
	f.manager.options.RebindCurrentStateRepository = gatewayCurrentSelectionRepositoryFunc(
		func(context.Context) (appaccess.GatewayRebindRecoverySnapshot, error) { return snapshot, nil })
	prepareGatewayCurrentPublicManagerTest(f.manager)
	ctx := gatewayCurrentV2TestScope(t, f.manager)
	gatewayCurrentInstallV2TestState(t, f.dataRoot, state)
	repo := &gatewayWithdrawalTestRepository{progress: gatewayWithdrawalProgress(t, state, id, applifecycle.Stop)}
	claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: repo.progress.Operation.JobID, Attempt: 1, Status: string(jobs.Running)})
	if err != nil {
		t.Fatal(err)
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
	if _, err := f.manager.prepareGatewayWithdrawalLocked(context.Background(), repo, claim); err == nil || repo.retains != 0 {
		t.Fatal("missing scope reached journal")
	}
	plan, err := f.manager.prepareGatewayWithdrawalLocked(ctx, repo, claim)
	if err != nil || repo.retains != 1 || !reflect.DeepEqual(plan.Before, state) ||
		plan.Effective.Apps[id].Traffic != gatewayCurrentTrafficDormantV2 {
		t.Fatalf("upgrade projection failed: %v", err)
	}
	replayed, err := f.manager.prepareGatewayWithdrawalLocked(ctx, repo, claim)
	if err != nil || repo.retains != 1 || !reflect.DeepEqual(replayed, plan) {
		t.Fatal("pending intent was rewritten")
	}
	repo.retains = 0
	repo.afterRetain = func() { repo.progress.Complete = true }
	if _, err := f.manager.prepareGatewayWithdrawalLocked(ctx, repo, claim); err == nil || repo.retains != 1 {
		t.Fatal("stale worker readback accepted")
	}
	repo.retains = 0
	repo.progress.Complete = false
	repo.afterRetain = func() { repo.blocked = true }
	if _, err := f.manager.prepareGatewayWithdrawalLocked(ctx, repo, claim); err == nil || repo.retains != 1 {
		t.Fatal("new controller exclusion accepted")
	}
	repo.retains = 0
	repo.blocked = false
	repo.afterRetain = func() { snapshot.CurrentSource = nil }
	if _, err := f.manager.prepareGatewayWithdrawalLocked(ctx, repo, claim); err == nil || repo.retains != 1 {
		t.Fatal("lost SQL authority accepted")
	}
	store, err := newGatewayCurrentRouteStateV2StoreForOrigin(f.dataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
	if err != nil {
		t.Fatal(err)
	}
	onDisk, err := store.load()
	if err != nil || !reflect.DeepEqual(onDisk, state) {
		t.Fatalf("preparation mutated protected state: %v", err)
	}
}
