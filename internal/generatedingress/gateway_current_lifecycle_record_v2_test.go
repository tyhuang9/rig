package generatedingress

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

type withdrawalRecordingJournal struct {
	*gatewayWithdrawalTestRepository
	observations []applifecycle.WithdrawalObservation
	fail         bool
}

func (r *withdrawalRecordingJournal) CommitWithdrawal(_ context.Context, claim applifecycle.WorkerClaim, observation applifecycle.WithdrawalObservation) error {
	if r.blocked || claim.JobID() != r.progress.Operation.JobID {
		return errGatewayWithdrawalPlan
	}
	r.observations = append(r.observations, observation)
	if r.fail {
		return errGatewayWithdrawalPlan
	}
	r.progress.CompletedWithdrawal = &r.progress.Pending[0]
	r.progress.Pending = nil
	r.progress.Boundary = applifecycle.BoundaryStop
	return nil
}

func (r *withdrawalRecordingJournal) ReadStopDeliveryProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	if r.blocked {
		return applifecycle.WorkerProgress{}, applifecycle.ErrEffectNotAuthorized
	}
	return r.progress, nil
}

func (r *withdrawalRecordingJournal) ReadStopProgress(ctx context.Context, claim applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	if r.progress.Boundary != applifecycle.BoundaryStop {
		return applifecycle.WorkerProgress{}, applifecycle.ErrEffectNotAuthorized
	}
	return r.ReadStopDeliveryProgress(ctx, claim)
}

func TestGatewayCurrentLifecycleWithdrawalRecordRecovery(t *testing.T) {
	f, ctx, state, neighbor, id := withdrawalGatewayFixture(t)
	repo := &withdrawalRecordingJournal{
		gatewayWithdrawalTestRepository: &gatewayWithdrawalTestRepository{progress: gatewayWithdrawalProgress(t, state, id, applifecycle.Stop)},
		fail:                            true,
	}
	claimFor := func(attempt int) applifecycle.WorkerClaim {
		t.Helper()
		c, err := applifecycle.WorkerClaimFor(jobs.Job{ID: repo.progress.Operation.JobID, Attempt: attempt, Status: string(jobs.Running)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	observer, runner := withdrawalTestObserver(t, f, target, state)
	r := &withdrawalExecutor{gatewayCurrentPhysicalExecutor: runner, t: t}
	f.manager.runner = r
	d := gatewayWithdrawalDriver{observer}
	delivered := 0
	deliver := func(ctx context.Context, attempt int) error {
		return d.withStopGateway(ctx, repo, claimFor(attempt), func(check func() error) error {
			delivered++
			return check()
		})
	}
	if deliver(context.Background(), 1) == nil || repo.retains != 0 || len(r.requests) != 0 {
		t.Fatal("missing effects lease reached gateway")
	}
	if deliver(ctx, 1) == nil || len(repo.observations) != 1 || len(r.effects) != 5 || repo.retains != 1 {
		t.Fatalf("expected failed SQL commit after protected write, observations=%d effects=%d retains=%d", len(repo.observations), len(r.effects), repo.retains)
	}
	store, err := newGatewayCurrentRouteStateV2StoreForOrigin(f.dataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.load()
	if err != nil || saved.Revision != state.Revision+1 || saved.Apps[id].Traffic != gatewayCurrentTrafficDormantV2 ||
		!reflect.DeepEqual(state.Apps[neighbor], saved.Apps[neighbor]) {
		t.Fatalf("missing exact saved route: %v", err)
	}
	frozen, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(frozen)
	// Lose the driver and original plan. A new worker must rely on the
	// pending intent and the selected protected store. No repair on drift.
	repo.fail = false
	r.effects = nil
	d = gatewayWithdrawalDriver{observer}
	good := r.live
	r.live = gatewayCurrentProjectionV2ConfigBytes(t, state)
	if deliver(ctx, 2) == nil || len(repo.observations) != 1 || len(r.effects) != 0 {
		t.Fatal("recovered protected state authorized unjournaled repair")
	}
	r.live = good
	if delivered != 0 {
		t.Fatal("stop invoked after refused withdrawal")
	}
	if err := deliver(ctx, 2); err != nil || delivered != 1 || len(repo.observations) != 2 ||
		repo.retains != 1 || len(r.effects) != 0 {
		t.Fatalf("read-only retry changed history: %v", err)
	}
	for i, observation := range repo.observations {
		if observation.IntentDigest != repo.progress.CompletedWithdrawal.RequestDigest || observation.Attempt != i+1 || observation.RouteDigest != saved.Digest {
			t.Fatal("receipt evidence does not bind current attempt, intent and route")
		}
	}
	if deliver(ctx, 3) != nil || delivered != 2 || repo.retains != 1 || len(repo.observations) != 2 || len(r.effects) != 0 {
		t.Fatal("completed withdrawal replayed")
	}
	current, err := os.ReadFile(store.path)
	defer clear(current)
	if err != nil || !bytes.Equal(current, frozen) {
		t.Fatal("retry rewrote protected bytes")
	}
}

func TestGatewayCurrentLifecycleWithdrawalRecordHistory(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	_, state, neighbor, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	app := state.Apps[id]
	app.Authority = gatewayCurrentRouteStateV2AuthoredAuthority(gatewayCurrentDesiredRunningV2, gatewayCurrentLifecyclePublishV2)
	prior := app.Authority.Lifecycle
	publication := applifecycle.Intent{
		JobID: prior.OperationID, Key: applifecycle.EffectKey{Boundary: applifecycle.BoundaryPublish}, WriterAttempt: 1,
		Request: applifecycle.EffectRequestV1{
			Version: 1, ApplicationID: id, OperationID: prior.OperationID, DesiredRevision: 1, Boundary: applifecycle.BoundaryPublish,
			PinsDigest: prior.PinsDigest, Mode: applifecycle.EffectCommand,
		},
	}
	var err error
	publication.RequestDigest, err = canonicalDigest(publication.Request)
	if err != nil {
		t.Fatal(err)
	}
	prior.IntentDigest = publication.RequestDigest
	state.Apps[id] = app
	state.Revision = 5
	gatewayCurrentProjectionV2Refresh(t, &state)
	progress := gatewayWithdrawalProgress(t, state, id, applifecycle.Restart)
	progress.PreviousPublication = &publication
	plan, err := gatewayCurrentWithdrawalPlanV2(state, progress)
	if err != nil || plan.Recorded {
		t.Fatalf("serving route with prior publication: %v", err)
	}
	recorded := plan.Effective
	recovered, err := gatewayCurrentWithdrawalPlanV2(recorded, progress)
	plan.Recorded = true
	if err != nil || !reflect.DeepEqual(recovered, plan) {
		t.Fatalf("exact recovery failed: %v", err)
	}
	other := gatewayCurrentProjectionV2Dormant(t, recorded, neighbor, gatewayCurrentDesiredStoppedV2)
	other.Revision++
	gatewayCurrentProjectionV2Refresh(t, &other)
	later, err := gatewayCurrentWithdrawalPlanV2(other, progress)
	if err != nil || !later.Recorded || !reflect.DeepEqual(later.Effective, other) {
		t.Fatalf("neighbor change lost: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*gatewayCurrentRouteStateV2, *applifecycle.WorkerProgress)
	}{
		{"missing publication", func(s *gatewayCurrentRouteStateV2, p *applifecycle.WorkerProgress) { p.PreviousPublication = nil }},
		{"wrong publication", func(s *gatewayCurrentRouteStateV2, p *applifecycle.WorkerProgress) {
			p.PreviousPublication.Request.PinsDigest = strings.Repeat("c", 64)
			p.PreviousPublication.RequestDigest, _ = canonicalDigest(p.PreviousPublication.Request)
		}},
		{"foreign authority", func(s *gatewayCurrentRouteStateV2, p *applifecycle.WorkerProgress) {
			s.Apps[id].Authority.Lifecycle.IntentDigest = strings.Repeat("1", 64)
		}},
		{"foreign route", func(s *gatewayCurrentRouteStateV2, p *applifecycle.WorkerProgress) {
			s.Apps[id].Route.Endpoints[0].NetworkAlias += "-changed"
		}},
		{"wrong desired mode", func(s *gatewayCurrentRouteStateV2, p *applifecycle.WorkerProgress) {
			a := s.Apps[id]
			a.Authority.DesiredMode = gatewayCurrentDesiredStoppedV2
			s.Apps[id] = a
		}},
		{"not advanced", func(s *gatewayCurrentRouteStateV2, p *applifecycle.WorkerProgress) { s.Revision = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := cloneGatewayCurrentRouteStateV2(recorded)
			p, previous := progress, publication
			p.PreviousPublication = &previous
			tc.change(&s, &p)
			gatewayCurrentProjectionV2Refresh(t, &s)
			if got, err := gatewayCurrentWithdrawalPlanV2(s, p); err == nil || !reflect.DeepEqual(got, gatewayWithdrawalPlanV2{}) {
				t.Fatal("foreign withdrawal accepted")
			}
		})
	}
}
