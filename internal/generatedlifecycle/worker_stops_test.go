package generatedlifecycle

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
)

// Unit fixtures isolate the retained adapter from the real gateway. Keep
// single-component calls and simulated gateway admission test-only.
func (r *Retained) Stop(ctx context.Context, claim applifecycle.WorkerClaim, component string, grace time.Duration) (applifecycle.EffectProofV1, error) {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil {
		return applifecycle.EffectProofV1{}, ErrRetainedAuthority
	}
	leave, err := r.enterControllerScope(ctx)
	if err != nil {
		return applifecycle.EffectProofV1{}, retainedAuthorityError(err)
	}
	defer leave()
	before, err := r.readComponentProgress(ctx, claim, applifecycle.BoundaryStop)
	if err != nil {
		return applifecycle.EffectProofV1{}, err
	}
	return r.stop(ctx, claim, before, component, grace, func() error { return nil })
}

func (r *Retained) ReconcileStopped(ctx context.Context, claim applifecycle.WorkerClaim) (int, error) {
	if r == nil || r.repository == nil || r.runtime == nil || ctx == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return 0, ErrRetainedAuthority
	}
	leave, err := r.enterControllerScope(ctx)
	if err != nil {
		return 0, retainedAuthorityError(err)
	}
	defer leave()
	before, err := r.readComponentProgress(ctx, claim, applifecycle.BoundaryStop)
	if err != nil {
		return 0, err
	}
	proofs, err := r.stoppedProofs(ctx, before, func() error { return nil })
	if err != nil {
		return 0, err
	}
	if err := r.commitComponentReceipts(ctx, claim, before, proofs); err != nil {
		return 0, err
	}
	return len(proofs), nil
}

func requireStopHistory(t *testing.T, f *retainedAdapterFixture, intents, receipts, stops int) {
	t.Helper()
	var i, r int
	err := f.db.QueryRow(`SELECT
		(SELECT count(*) FROM application_lifecycle_effect_intents WHERE job_id=? AND boundary='stop'),
		(SELECT count(*) FROM application_lifecycle_effect_receipts WHERE job_id=? AND boundary='stop')`,
		f.operation.JobID, f.operation.JobID).Scan(&i, &r)
	if err != nil || i != intents || r != receipts || f.runner.count("container stop") != stops {
		t.Fatalf("intents=%d receipts=%d stops=%d error=%v", i, r, f.runner.count("container stop"), err)
	}
	for _, kind := range f.runner.kinds() {
		switch kind {
		case "container stop", "container inspect", "network inspect":
		default:
			t.Fatalf("unexpected stop command %s", kind)
		}
	}
}

func TestWorkerStopRosterRequiresWithdrawalAndLiveScope(t *testing.T) {
	f := newRetainedAdapterFixture(t, 2, applifecycle.Stop, applifecycle.BaselineRunning)
	if err := f.repo.RetainStopRoster(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("missing withdrawal: %v", err)
	}
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectCommand, applifecycle.OutcomeRoutesAbsent)
	if err := f.repo.RetainStopRoster(context.Background(), f.claim); err == nil {
		t.Fatal("retained outside effects exclusion")
	}
	mustExec(t, f.db, `CREATE TEMP TRIGGER interrupt_stop AFTER INSERT ON application_lifecycle_effect_intents
		WHEN NEW.boundary='stop' AND (SELECT count(*) FROM application_lifecycle_effect_intents
		WHERE job_id=NEW.job_id AND boundary='stop')=2 BEGIN UPDATE jobs SET attempt=attempt+1 WHERE id=NEW.job_id; END`)
	if err := f.repo.RetainStopRoster(f.ctx, f.claim); err == nil {
		t.Fatal("retained after attempt change")
	}
	requireStopHistory(t, f, 0, 0, 0)
	mustExec(t, f.db, "DROP TRIGGER interrupt_stop")
	member := f.operation.Pins.Components[1].Name
	original := beginAdapterEffect(t, f, applifecycle.BoundaryStop, member, applifecycle.EffectCommand)
	if _, err := f.adapter.Stop(f.ctx, f.claim, member, time.Second); err == nil {
		t.Fatal("partial roster reached stop")
	}
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); err == nil || n != 0 {
		t.Fatal("partial roster reached recovery")
	}
	for range 2 {
		if err := f.repo.RetainStopRoster(f.ctx, f.claim); err != nil {
			t.Fatal(err)
		}
	}
	progress, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || !slices.Contains(progress.Pending, original) || len(progress.Pending) != 2 {
		t.Fatalf("lost original stop intent: %v", err)
	}
	if err := f.release(); err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); err == nil || n != 0 {
		t.Fatal("expired scope reached recovery")
	}
	if len(f.runner.kinds()) != 0 {
		t.Fatal("inspected before admission")
	}
	requireStopHistory(t, f, 2, 0, 0)
}

func TestWorkerStopRecoveryAcrossAttempts(t *testing.T) {
	f := newRetainedAdapterFixture(t, 2, applifecycle.Restart, applifecycle.BaselineRunning)
	f.setAll("running")
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectCommand, applifecycle.OutcomeRoutesAbsent)
	if err := f.repo.RetainStopRoster(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); err != nil || n != 0 {
		t.Fatalf("running siblings: n=%d error=%v", n, err)
	}
	before, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || len(before.Pending) != 2 {
		t.Fatalf("initial stop progress: %v", err)
	}
	first, second := before.Pending[0].Key.ComponentName, before.Pending[1].Key.ComponentName
	// Simulate losing both the command acknowledgment and the worker before
	// the durable receipt. Recovery must observe the already stopped member.
	f.runner.loseStopAck = true
	if _, err := f.adapter.Stop(f.ctx, f.claim, second, time.Second); err != nil {
		t.Fatal(err)
	}
	requireStopHistory(t, f, 2, 0, 1)
	mustExec(t, f.db, "UPDATE jobs SET attempt=attempt+1 WHERE id=?", f.operation.JobID)
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); n != 0 || err == nil {
		t.Fatal("stale worker confirmed stop")
	}
	job, err := f.jobs.Get(f.operation.JobID)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repo.RetainStopRoster(f.ctx, claim); err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.ReconcileStopped(f.ctx, claim); n != 1 || err != nil {
		t.Fatalf("interrupted stop: n=%d error=%v", n, err)
	}
	progress, err := f.repo.ReadWorkerProgress(f.ctx, claim)
	if err != nil || !slices.Equal(progress.Pending, before.Pending[:1]) {
		t.Fatalf("wrong pending sibling: %v", err)
	}
	var writer int
	if err := f.db.QueryRow(`SELECT writer_attempt FROM application_lifecycle_effect_receipts
		WHERE job_id=? AND boundary='stop' AND component_name=?`, f.operation.JobID, second).Scan(&writer); err != nil || writer != claim.Attempt() {
		t.Fatalf("wrong receipt writer %d: %v", writer, err)
	}
	for _, status := range []string{"running", "restarting"} {
		f.runner.set(second, status)
		if _, err := f.adapter.Stop(f.ctx, claim, first, time.Second); err == nil {
			t.Fatalf("sibling %s allowed command", status)
		}
		f.runner.set(first, "exited")
		if n, err := f.adapter.ReconcileStopped(f.ctx, claim); n != 0 || err == nil {
			t.Fatalf("sibling %s allowed receipt", status)
		}
		f.runner.set(first, "running")
	}
	requireStopHistory(t, f, 2, 1, 1)
	f.runner.set(second, "exited")
	if _, err := f.adapter.Stop(f.ctx, claim, second, time.Second); err == nil {
		t.Fatal("reissued receipted stop")
	}
	if _, err := f.adapter.Stop(f.ctx, claim, first, time.Second); err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.ReconcileStopped(f.ctx, claim); n != 1 || err != nil {
		t.Fatalf("remaining stop: n=%d error=%v", n, err)
	}
	progress, err = f.repo.ReadWorkerProgress(f.ctx, claim)
	if err != nil || progress.Boundary != applifecycle.BoundaryStart || len(progress.Missing) != 2 {
		t.Fatalf("restart did not advance to both starts: %v", err)
	}
	if n, err := f.adapter.ReconcileStopped(f.ctx, claim); n != 0 || err == nil {
		t.Fatal("completed stop allowed another receipt")
	}
	requireStopHistory(t, f, 2, 2, 2)
}

func TestWorkerStopRecoveryObservationAndRollback(t *testing.T) {
	f := newRetainedAdapterFixture(t, 2, applifecycle.Stop, applifecycle.BaselineStopped)
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	if err := f.repo.RetainStopRoster(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	f.setAll("exited")
	f.runner.set(f.operation.Pins.Components[1].Name, "running")
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); err == nil || n != 0 {
		t.Fatal("running observation-only target allowed a sibling receipt")
	}
	requireStopHistory(t, f, 2, 0, 0)
	f.setAll("exited")
	mustExec(t, f.db, `CREATE TEMP TRIGGER interrupt_receipt AFTER INSERT ON application_lifecycle_effect_receipts
		WHEN NEW.boundary='stop' AND (SELECT count(*) FROM application_lifecycle_effect_receipts
		WHERE job_id=NEW.job_id AND boundary='stop')=2 BEGIN UPDATE jobs SET attempt=attempt+1 WHERE id=NEW.job_id; END`)
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); err == nil || n != 0 {
		t.Fatal("attempt change in receipt transaction was ignored")
	}
	requireStopHistory(t, f, 2, 0, 0)
	mustExec(t, f.db, "DROP TRIGGER interrupt_receipt")
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); n != 2 || err != nil {
		t.Fatalf("observation retry: n=%d error=%v", n, err)
	}
	progress, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || progress.Boundary != applifecycle.BoundaryComplete || len(progress.Missing) != 1 {
		t.Fatalf("stop did not reach completion boundary: %v", err)
	}
	requireStopHistory(t, f, 2, 2, 0)
}

func TestWorkerStopRecoveryRefusesUnstableEvidence(t *testing.T) {
	f := newRetainedAdapterFixture(t, 1, applifecycle.Stop, applifecycle.BaselineRunning)
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectCommand, applifecycle.OutcomeRoutesAbsent)
	if err := f.repo.RetainStopRoster(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	f.setAll("exited")
	f.runner.armAfterNextObservation(func() {
		f.runner.components[f.operation.Pins.Components[0].ContainerID].status = "running"
	})
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); n != 0 || !errors.Is(err, ErrRetainedAuthority) {
		t.Fatalf("unstable evidence: n=%d error=%v", n, err)
	}
	f.setAll("exited")
	f.runner.armAfterNextObservation(func() {
		f.runner.afterObserve = func() {
			mustExec(t, f.db, "UPDATE jobs SET phase='cancelling' WHERE id=?", f.operation.JobID)
		}
	})
	if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); n != 0 || !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("cancelled worker: n=%d error=%v", n, err)
	}
	requireStopHistory(t, f, 1, 0, 0)
}

func TestWorkerStopCommandRevalidatesDeployment(t *testing.T) {
	for _, stage := range []string{"before command", "after command"} {
		t.Run(stage, func(t *testing.T) {
			f := newRetainedAdapterFixture(t, 1, applifecycle.Stop, applifecycle.BaselineRunning)
			writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectCommand, applifecycle.OutcomeRoutesAbsent)
			if err := f.repo.RetainStopRoster(f.ctx, f.claim); err != nil {
				t.Fatal(err)
			}
			f.setAll("running")
			loseDeployment := func() {
				mustExec(t, f.db, "DELETE FROM generated_runtime_active_heads WHERE app_id=?", f.operation.ApplicationID)
			}
			wantStops := 0
			if stage == "before command" {
				f.runner.armAfterNextObservation(func() { f.runner.afterObserve = loseDeployment })
			} else {
				wantStops = 1
				f.runner.armAfterStopObservation(loseDeployment)
			}
			component := f.operation.Pins.Components[0].Name
			if proof, err := f.adapter.Stop(f.ctx, f.claim, component, time.Second); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) || proof != (applifecycle.EffectProofV1{}) {
				t.Fatalf("stale deployment allowed stop proof: %v", err)
			}
			if n, err := f.adapter.ReconcileStopped(f.ctx, f.claim); n != 0 || err == nil {
				t.Fatal("stale deployment allowed a stop receipt")
			}
			requireStopHistory(t, f, 1, 0, wantStops)
		})
	}
}
