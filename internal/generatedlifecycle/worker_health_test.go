package generatedlifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
)

func requireHealthJournal(t *testing.T, f *retainedAdapterFixture, intents, receipts int) {
	t.Helper()
	requireHealthHistory(t, f, intents, receipts)
	for _, kind := range f.runner.kinds() {
		if kind != "container inspect" && kind != "network inspect" {
			t.Fatalf("health probe issued %s", kind)
		}
	}
}

func requireHealthHistory(t *testing.T, f *retainedAdapterFixture, intents, receipts int) {
	t.Helper()
	var started, observed, later int
	if err := f.db.QueryRow(`SELECT
		(SELECT count(*) FROM application_lifecycle_effect_intents WHERE job_id=?1 AND boundary='health'),
		(SELECT count(*) FROM application_lifecycle_effect_receipts WHERE job_id=?1 AND boundary='health'),
		(SELECT count(*) FROM application_lifecycle_effect_intents WHERE job_id=?1 AND boundary IN ('publish','complete'))`,
		f.claim.JobID()).Scan(&started, &observed, &later); err != nil || started != intents || observed != receipts || later != 0 {
		t.Fatalf("health intents=%d receipts=%d later=%d error=%v", started, observed, later, err)
	}

}

func TestWorkerHealthAfterRunningStartRecovery(t *testing.T) {
	f := newStartRecovery(t, 2)
	f.setAll("running")
	if err := f.adapter.ReconcileHealth(f.ctx, f.claim); !errors.Is(err, ErrRetainedAuthority) || len(f.runner.kinds()) != 0 {
		t.Fatalf("probe before start receipts: %v", err)
	}
	requireHealthJournal(t, f, 0, 0)
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); n != 2 || err != nil {
		t.Fatalf("running starts: %d %v", n, err)
	}
	before := f.runner.count("container inspect")
	if err := f.adapter.ReconcileHealth(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	requireHealthJournal(t, f, 1, 1)
	progress, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || progress.Boundary != applifecycle.BoundaryPublish || len(progress.Missing) != 1 || len(progress.Pending) != 0 {
		t.Fatalf("expected unstarted publication: %v", err)
	}
	if err := f.adapter.ReconcileHealth(f.ctx, f.claim); !errors.Is(err, ErrRetainedAuthority) || f.runner.count("container inspect") != before+4 {
		t.Fatalf("completed observation was repeated or incomplete: %v", err)
	}
	requireHealthJournal(t, f, 1, 1)
}

func TestWorkerHealthResumesOriginalIntentAfterAttemptChange(t *testing.T) {
	f := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineRunning)
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	// The single-connection controller must be available throughout the probe.
	var original applifecycle.Intent
	f.runner.armAfterNextObservation(func() {
		current, err := f.repo.ReadWorkerProgress(ctx, f.claim)
		if err != nil || current.Boundary != applifecycle.BoundaryHealth || len(current.Pending) != 1 {
			t.Fatalf("intent was not durable before inspection: %v", err)
		}
		original = current.Pending[0]
		if _, err := f.db.ExecContext(ctx, `UPDATE jobs SET attempt=attempt+1 WHERE id=?`, f.claim.JobID()); err != nil {
			t.Fatal(err)
		}
	})
	if err := f.adapter.ReconcileHealth(ctx, f.claim); !errors.Is(err, ErrRetainedAuthority) {
		t.Fatalf("accepted old attempt: %v", err)
	}
	requireHealthJournal(t, f, 1, 0)
	job, err := f.jobs.Get(f.claim.JobID())
	if err != nil {
		t.Fatal(err)
	}
	current, err := applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.adapter.ReconcileHealth(f.ctx, current); err != nil {
		t.Fatal(err)
	}
	requireHealthJournal(t, f, 1, 1)
	persisted := beginIntentLookup(t, f, applifecycle.BoundaryHealth, "")
	var encoded string
	var attempt int
	if err := f.db.QueryRow(`SELECT writer_attempt,proof_json FROM application_lifecycle_effect_receipts
		WHERE job_id=? AND boundary='health'`, f.claim.JobID()).Scan(&attempt, &encoded); err != nil {
		t.Fatal(err)
	}
	var proof applifecycle.EffectProofV1
	if err := json.Unmarshal([]byte(encoded), &proof); err != nil || persisted != original || persisted.WriterAttempt != f.claim.Attempt() ||
		persisted.Request.Mode != applifecycle.EffectObservationOnly || attempt != current.Attempt() || proof.IntentDigest != original.RequestDigest ||
		proof.Outcome != applifecycle.OutcomeHealthy || proof.ComponentName != "" || f.runner.count("container inspect") != 3 {
		t.Fatalf("retry failed to re-probe or bind original intent to current attempt: %v", err)
	}
}

func TestWorkerHealthRequiresCompleteHealthyRoster(t *testing.T) {
	f := newRetainedAdapterFixture(t, 2, applifecycle.Restart, applifecycle.BaselineStopped)
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	for _, pin := range f.operation.Pins.Components {
		writeAdapterEffect(t, f, applifecycle.BoundaryStart, pin.Name, applifecycle.EffectCommand, applifecycle.OutcomeContainerRunning)
	}
	second := f.operation.Pins.Components[1].Name
	f.runner.set(second, "exited")
	if err := f.adapter.ReconcileHealth(f.ctx, f.claim); err == nil {
		t.Fatal("stopped sibling accepted")
	}
	requireHealthJournal(t, f, 1, 0)
	f.runner.set(second, "running")
	f.runner.unhealthy = second
	if err := f.adapter.ReconcileHealth(f.ctx, f.claim); err == nil || f.ctx.Err() != nil {
		t.Fatal("unhealthy sibling accepted or parent context cancelled")
	}
	requireHealthJournal(t, f, 1, 0)
	f.runner.unhealthy = ""
	if err := f.adapter.ReconcileHealth(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	requireHealthJournal(t, f, 1, 1)
}

func TestWorkerHealthRejectsMissingOrForeignScope(t *testing.T) {
	f := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineRunning)
	other := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineRunning)
	mismatch, err := NewRetained(f.db, other.adapter.runtime)
	if err != nil {
		t.Fatal(err)
	}
	if err := mismatch.ReconcileHealth(f.ctx, f.claim); !errors.Is(err, ErrRetainedAuthority) {
		t.Fatalf("foreign engine: %v", err)
	}
	if err := f.release(); err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{context.Background(), other.ctx, f.ctx} {
		if err := f.adapter.ReconcileHealth(ctx, f.claim); !errors.Is(err, ErrRetainedAuthority) {
			t.Fatalf("invalid scope: %v", err)
		}
	}
	requireHealthJournal(t, f, 0, 0)
	if len(f.runner.kinds()) != 0 || len(other.runner.kinds()) != 0 {
		t.Fatal("unauthorized runtime inspection")
	}
}

func TestWorkerHealthInterruptionsLeaveIntentPending(t *testing.T) {
	for _, mode := range []string{"cancel context", "cancel job", "cancelling phase"} {
		t.Run(mode, func(t *testing.T) {
			f := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineRunning)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			f.runner.armAfterNextObservation(func() {
				switch mode {
				case "cancel context":
					cancel()
				case "cancel job":
					if _, err := f.jobs.Cancel(f.claim.JobID()); err != nil {
						t.Fatal(err)
					}
				case "cancelling phase":
					mustExec(t, f.db, `UPDATE jobs SET phase='cancelling' WHERE id=?`, f.claim.JobID())
				}
			})
			if err := f.adapter.ReconcileHealth(ctx, f.claim); err == nil || f.runner.count("network inspect") != 1 {
				t.Fatalf("interruption missed: %v", err)
			}
			requireHealthJournal(t, f, 1, 0)
			if mode == "cancel context" {
				if err := f.adapter.ReconcileHealth(f.ctx, f.claim); err != nil {
					t.Fatal(err)
				}
				requireHealthJournal(t, f, 1, 1)
			} else if err := f.adapter.ReconcileHealth(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) || f.runner.count("network inspect") != 1 {
				t.Fatalf("cancelled worker retried: %v", err)
			}
		})
	}
}

func TestWorkerHealthRollbackAndFreshRetry(t *testing.T) {
	for _, tc := range []struct {
		name, table, fault string
		wantIntents        int
	}{
		{"intent refused", "intents", `SELECT RAISE(ABORT,'intent failed');`, 0},
		{"receipt refused", "receipts", `SELECT RAISE(ABORT,'receipt failed');`, 1},
		{"lost authority", "receipts", `UPDATE jobs SET phase='cancelling' WHERE id=NEW.job_id;`, 1},
		{"active head lost", "receipts", `DELETE FROM generated_runtime_active_heads
			WHERE app_id=(SELECT app_id FROM application_lifecycle_operations WHERE job_id=NEW.job_id);`, 1},
		{"commit refused", "receipts", `INSERT INTO health_commit_fault VALUES('missing-app');`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineRunning)
			mustExec(t, f.db, `CREATE TABLE health_commit_fault(missing_app TEXT NOT NULL
				REFERENCES applications(id) DEFERRABLE INITIALLY DEFERRED)`)
			mustExec(t, f.db, `CREATE TEMP TRIGGER health_fault AFTER INSERT ON application_lifecycle_effect_`+tc.table+
				` WHEN NEW.boundary='health' BEGIN `+tc.fault+` END`)
			if err := f.adapter.ReconcileHealth(f.ctx, f.claim); err == nil || f.runner.count("container inspect") != 2*tc.wantIntents {
				t.Fatalf("write refusal missed or inspected without durable intent: %v", err)
			}
			requireHealthJournal(t, f, tc.wantIntents, 0)
			mustExec(t, f.db, `DROP TRIGGER health_fault`)
			f.setAll("exited")
			if err := f.adapter.ReconcileHealth(f.ctx, f.claim); err == nil {
				t.Fatal("previous proof reused after rollback")
			}
			requireHealthJournal(t, f, 1, 0)
			f.setAll("running")
			if err := f.adapter.ReconcileHealth(f.ctx, f.claim); err != nil {
				t.Fatal(err)
			}
			requireHealthJournal(t, f, 1, 1)
			if f.runner.count("container inspect") != 2*tc.wantIntents+3 {
				t.Fatal("missing fresh inspection")
			}
		})
	}
}
