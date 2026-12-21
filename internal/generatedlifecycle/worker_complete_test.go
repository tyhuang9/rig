package generatedlifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedingress"
	"github.com/hostd/hostd/internal/jobs"
)

func completionFixture(t *testing.T, action applifecycle.Action) (*retainedAdapterFixture, applifecycle.CompletionObservation) {
	t.Helper()
	f := stopDispatchFixture(t, action, applifecycle.BaselineRunning)
	ctx, repo, claim := f.ctx, f.repo, f.claim
	if _, err := repo.RetainCompletion(ctx, claim); err == nil {
		t.Fatal("completed before stops")
	}
	if n, err := f.adapter.dispatchStops(ctx, claim, time.Second, testGatewayCheck); err != nil || n != 2 {
		t.Fatalf("stops %d: %v", n, err)
	}
	if action == applifecycle.Restart {
		if n, err := f.adapter.dispatchStartup(ctx, claim, testGatewayCheck); err != nil || n != 2 {
			t.Fatalf("starts %d: %v", n, err)
		}
		if _, err := repo.RetainCompletion(ctx, claim); err == nil {
			t.Fatal("completed before publication")
		}
		p, err := repo.RetainPublication(ctx, claim, f.operation.Pins.Route)
		if err != nil {
			t.Fatal(err)
		}
		intent, err := p.PendingPublication()
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.CommitPublication(ctx, claim, applifecycle.PublicationObservation{Attempt: claim.Attempt(), IntentDigest: intent.RequestDigest, RouteDigest: strings.Repeat("b", 64)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.adapter.observeCompletion(ctx, claim); err == nil {
		t.Fatal("observed without intent")
	}
	p, err := repo.RetainCompletion(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := p.PendingCompletion()
	if err != nil || intent.Request.Mode != applifecycle.EffectObservationOnly {
		t.Fatalf("completion intent: %v", err)
	}
	digest, err := f.adapter.observeCompletion(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	return f, applifecycle.CompletionObservation{Attempt: claim.Attempt(), IntentDigest: intent.RequestDigest, RouteDigest: strings.Repeat("c", 64), RuntimeDigest: digest}
}

func TestWorkerCompletionAtomicity(t *testing.T) {
	f, obs := completionFixture(t, applifecycle.Stop)
	ctx, repo, claim := f.ctx, f.repo, f.claim
	jobID := claim.JobID()
	assertPending := func() {
		t.Helper()
		p, err := repo.ReadCompletionProgress(ctx, claim)
		if err != nil || len(p.Pending) != 1 || p.Pending[0].RequestDigest != obs.IntentDigest {
			t.Fatalf("lost completion intent: %v", err)
		}
		if _, err := repo.ReadCompletion(ctx, claim); !errors.Is(err, applifecycle.ErrEffectNotFound) {
			t.Fatalf("unexpected receipt: %v", err)
		}
		var events int
		if err := f.db.QueryRow("SELECT COUNT(*) FROM job_events WHERE job_id=? AND code='job_succeeded'", jobID).Scan(&events); err != nil || events != 0 {
			t.Fatalf("success events %d: %v", events, err)
		}
		unresolved, err := repo.ApplicationUnresolved(ctx, f.operation.ApplicationID)
		if err != nil || !unresolved {
			t.Fatalf("lost unresolved fence: %v", err)
		}
	}
	f.setAll("running")
	if _, err := f.adapter.observeCompletion(ctx, claim); err == nil {
		t.Fatal("running Stop target accepted")
	}
	f.setAll("exited")
	if f.adapter.DispatchCompletion(ctx, claim, &generatedingress.GeneratedDomain{}) == nil || repo.CommitCompletion(context.Background(), claim, obs) == nil {
		t.Fatal("accepted foreign domain or missing scope")
	}
	for _, mutate := range []func(*applifecycle.CompletionObservation){
		func(o *applifecycle.CompletionObservation) { o.Attempt++ },
		func(o *applifecycle.CompletionObservation) { o.IntentDigest = strings.Repeat("0", 64) },
		func(o *applifecycle.CompletionObservation) { o.RouteDigest = "" },
		func(o *applifecycle.CompletionObservation) { o.RuntimeDigest = "unknown" },
	} {
		bad := obs
		mutate(&bad)
		if repo.CommitCompletion(ctx, claim, bad) == nil {
			t.Fatal("bad observation accepted")
		}
	}
	assertPending()
	for _, test := range []struct{ name, trigger string }{
		{"lost attempt", "AFTER INSERT ON application_lifecycle_effect_receipts WHEN NEW.boundary='complete' BEGIN UPDATE jobs SET attempt=attempt+1 WHERE id=NEW.job_id; END"},
		{"cancelled", "AFTER INSERT ON application_lifecycle_effect_receipts WHEN NEW.boundary='complete' BEGIN UPDATE jobs SET phase='cancelling' WHERE id=NEW.job_id; END"},
		{"ignored status", "BEFORE UPDATE OF status ON jobs WHEN NEW.status='succeeded' BEGIN SELECT RAISE(IGNORE); END"},
		{"event failure", "BEFORE INSERT ON job_events WHEN NEW.code='job_succeeded' BEGIN SELECT RAISE(ABORT,'event refused'); END"},
		{"event omitted", "BEFORE INSERT ON job_events WHEN NEW.code='job_succeeded' BEGIN SELECT RAISE(IGNORE); END"},
		{"altered event", "AFTER INSERT ON job_events WHEN NEW.code='job_succeeded' BEGIN UPDATE job_events SET message='changed' WHERE id=NEW.id; END"},
		{"altered sequence", "AFTER INSERT ON job_events WHEN NEW.code='job_succeeded' BEGIN UPDATE job_events SET sequence=sequence+1 WHERE id=NEW.id; END"},
		{"altered checkpoint", "AFTER INSERT ON job_events WHEN NEW.code='job_succeeded' BEGIN UPDATE jobs SET checkpoint_json='{}' WHERE id=NEW.job_id; END"},
	} {
		t.Run(test.name, func(t *testing.T) {
			mustExec(t, f.db, "CREATE TEMP TRIGGER break_completion "+test.trigger)
			defer mustExec(t, f.db, "DROP TRIGGER break_completion")
			if repo.CommitCompletion(ctx, claim, obs) == nil {
				t.Fatal("partial completion committed")
			}
			assertPending()
		})
	}
	// Resume the exact retained intent with a new claim. The old worker
	// cannot finish the job or read this attempt's terminal acknowledgment.
	stale := claim
	mustExec(t, f.db, "UPDATE jobs SET attempt=attempt+1 WHERE id=?", jobID)
	if repo.CommitCompletion(ctx, stale, obs) == nil {
		t.Fatal("superseded claim accepted")
	}
	job, err := f.jobs.Get(jobID)
	if err != nil {
		t.Fatal(err)
	}
	claim, err = applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	p, err := repo.RetainCompletion(ctx, claim)
	if err != nil || len(p.Pending) != 1 || p.Pending[0].WriterAttempt != stale.Attempt() || p.Pending[0].RequestDigest != obs.IntentDigest {
		t.Fatalf("retry intent changed: %v", err)
	}
	obs.Attempt = claim.Attempt()
	obs.RuntimeDigest, err = f.adapter.observeCompletion(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CommitCompletion(ctx, claim, obs); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ReadCompletion(ctx, stale); err == nil {
		t.Fatal("old attempt read new success")
	}
	verifyCompletedWorker(t, f, claim, obs, applifecycle.OutcomeCompleteStopped)
}

func verifyCompletedWorker(t *testing.T, f *retainedAdapterFixture, claim applifecycle.WorkerClaim, obs applifecycle.CompletionObservation, outcome applifecycle.Outcome) {
	t.Helper()
	if f.repo.CommitCompletion(f.ctx, claim, obs) == nil {
		t.Fatal("completed a terminal job twice")
	}
	receipt, err := applifecycle.New(f.db).ReadCompletion(context.Background(), claim)
	if err != nil || receipt.Outcome != outcome || receipt.WriterAttempt != claim.Attempt() || receipt.Proof.IntentDigest != obs.IntentDigest {
		t.Fatalf("receipt: %v", err)
	}
	job, err := f.jobs.Get(claim.JobID())
	if err != nil || job.Status != string(jobs.Succeeded) || job.Phase != "succeeded" || job.Attempt != claim.Attempt() || job.Progress != 100 || job.Checkpoint != `{"phase":"succeeded"}` {
		t.Fatalf("terminal job: %v", err)
	}
	events, err := f.jobs.Events(claim.JobID(), 0)
	if err != nil {
		t.Fatal(err)
	}
	successes := 0
	for _, e := range events {
		if e.Code == "job_succeeded" {
			successes++
			if e.Attempt != claim.Attempt() || e.Phase != "succeeded" || !e.Timestamp.Equal(receipt.ObservedAt) || e.Message != "Application lifecycle operation completed" {
				t.Fatal("wrong terminal event")
			}
		}
	}
	if successes != 1 {
		t.Fatalf("success events %d", successes)
	}
	unresolved, err := f.repo.ApplicationUnresolved(f.ctx, f.operation.ApplicationID)
	if err != nil || unresolved {
		t.Fatalf("completion fence: %v", err)
	}
	if _, err := f.repo.ReadWorkerProgress(f.ctx, claim); err == nil {
		t.Fatal("terminal worker retained authority")
	}
}

func TestWorkerCompletionRestart(t *testing.T) {
	f, obs := completionFixture(t, applifecycle.Restart)
	f.runner.unhealthy = f.operation.Pins.Components[0].Name
	if _, err := f.adapter.observeCompletion(f.ctx, f.claim); err == nil {
		t.Fatal("unhealthy member accepted")
	}
	f.runner.unhealthy = ""
	f.setAll("exited")
	if _, err := f.adapter.observeCompletion(f.ctx, f.claim); err == nil {
		t.Fatal("stopped restart accepted")
	}
	f.setAll("running")
	digest, err := f.adapter.observeCompletion(f.ctx, f.claim)
	if err != nil || digest != obs.RuntimeDigest {
		t.Fatalf("roster: %v", err)
	}
	if err := f.repo.CommitCompletion(f.ctx, f.claim, obs); err != nil {
		t.Fatal(err)
	}
	verifyCompletedWorker(t, f, f.claim, obs, applifecycle.OutcomeCompleteRunning)
	mustExec(t, f.db, "UPDATE job_events SET message='invalid' WHERE job_id=? AND code='job_succeeded'", f.claim.JobID())
	if _, err := f.repo.ReadCompletion(f.ctx, f.claim); err == nil {
		t.Fatal("trusted changed acknowledgment")
	}
}

func TestWorkerCompletionBudget(t *testing.T) {
	f, obs := completionFixture(t, applifecycle.Stop)
	mustExec(t, f.db, `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<32)
		INSERT INTO job_events(job_id,sequence,attempt,timestamp,level,phase,code,message)
		SELECT ?,n+100,?,?,'info','running','phase_started','Working' FROM seq`, f.claim.JobID(), f.claim.Attempt(), f.operation.CreatedAt.Format(time.RFC3339Nano))
	if f.repo.CommitCompletion(f.ctx, f.claim, obs) == nil {
		t.Fatal("exceeded job event budget")
	}
	if _, err := f.repo.ReadCompletion(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotFound) {
		t.Fatalf("partial receipt: %v", err)
	}
	if _, err := f.repo.ReadCompletionProgress(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
}
