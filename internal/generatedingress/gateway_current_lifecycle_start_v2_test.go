package generatedingress

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

type startProgressReader struct{ *withdrawalRecordingJournal }

func (r *startProgressReader) ReadStartDeliveryProgress(ctx context.Context, claim applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	return r.ReadStopDeliveryProgress(ctx, claim)
}

func (r *startProgressReader) CommitWithdrawal(ctx context.Context, claim applifecycle.WorkerClaim, observation applifecycle.WithdrawalObservation) error {
	if err := r.withdrawalRecordingJournal.CommitWithdrawal(ctx, claim, observation); err != nil {
		return err
	}
	r.progress.Boundary = applifecycle.BoundaryStart
	return nil
}

func TestGatewayCurrentLifecycleStartGateway(t *testing.T) {
	for _, action := range []applifecycle.Action{applifecycle.Stop, applifecycle.Restart} {
		t.Run(string(action), func(t *testing.T) {
			f, ctx, state, _, id := withdrawalGatewayFixture(t)
			target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
			p := gatewayWithdrawalProgress(t, state, id, action)
			plan, err := gatewayCurrentWithdrawalPlanV2(state, p)
			if err != nil {
				t.Fatal(err)
			}
			store, err := newGatewayCurrentRouteStateV2StoreForOrigin(f.dataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
			if err != nil {
				t.Fatal(err)
			}
			if err := store.saveNext(state, plan.Effective); err != nil {
				t.Fatal(err)
			}
			frozen, err := os.ReadFile(store.path)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(frozen)
			observer, runner := withdrawalTestObserver(t, f, target, plan.Effective)
			d := gatewayWithdrawalDriver{observer}
			if action == applifecycle.Restart {
				p.CompletedWithdrawal = &p.Pending[0]
				p.Pending = nil
				p.Boundary = applifecycle.BoundaryStart
			} else {
				p = gatewayWithdrawalProgress(t, plan.Effective, id, applifecycle.Start)
			}
			claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: p.Operation.JobID, Attempt: 2, Status: string(jobs.Running)})
			if err != nil {
				t.Fatal(err)
			}
			repo := &startProgressReader{&withdrawalRecordingJournal{gatewayWithdrawalTestRepository: &gatewayWithdrawalTestRepository{progress: p}}}
			run := func(fn func(func() error) error) error {
				return d.withDormantGateway(ctx, startDelivery(repo), claim, fn)
			}
			var saved func() error
			if err := run(func(check func() error) error {
				saved = check
				if repo.progress.Boundary != applifecycle.BoundaryStart {
					t.Fatal("startup before receipt")
				}
				repo.progress.Boundary = applifecycle.BoundaryHealth
				return check()
			}); err != nil || saved == nil {
				t.Fatalf("start through health: %v", err)
			}
			if (action == applifecycle.Stop && len(repo.observations) != 1) || (action == applifecycle.Restart && len(repo.observations) != 0) {
				t.Fatal("unexpected withdrawal receipt")
			}
			before := len(runner.requests)
			if saved() == nil || len(runner.requests) != before {
				t.Fatal("escaped gateway lock")
			}
			for _, field := range []string{"live", "restart", "worker"} {
				admitted := false
				err := run(func(check func() error) error {
					admitted = true
					name := target.Identity.Rebind.ActiveConfigFilename
					live, restart := runner.live, runner.files[name]
					serving := gatewayCurrentProjectionV2ConfigBytes(t, state)
					defer clear(serving)
					switch field {
					case "live":
						runner.live = serving
					case "restart":
						runner.files[name] = serving
					case "worker":
						repo.blocked = true
					}
					if check() == nil {
						t.Fatalf("accepted drift of %s", field)
					}
					runner.live, runner.files[name], repo.blocked = live, restart, false
					if check() == nil {
						t.Fatal("refused check reused")
					}
					return nil
				})
				if !admitted || err == nil {
					t.Fatalf("ignored %s drift: %v", field, err)
				}
			}
			for _, boundary := range []applifecycle.Boundary{applifecycle.BoundaryStop, applifecycle.BoundaryPublish} {
				repo.progress.Boundary = boundary
				if run(func(func() error) error { t.Fatal("wrong boundary admitted"); return nil }) == nil {
					t.Fatal("boundary accepted")
				}
			}
			after, err := os.ReadFile(store.path)
			defer clear(after)
			if err != nil || !bytes.Equal(frozen, after) {
				t.Fatal("changed dormant projection")
			}
		})
	}
}
