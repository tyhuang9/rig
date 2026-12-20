package generatedlifecycle

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
)

func newStartRecovery(t *testing.T, count int) *retainedAdapterFixture {
	t.Helper()
	f := newRetainedAdapterFixture(t, count, applifecycle.Start, applifecycle.BaselineStopped)
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	if err := f.repo.RetainStartRoster(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, kind := range f.runner.kinds() {
			if kind != "container inspect" && kind != "network inspect" {
				t.Errorf("observation-only recovery issued %s", kind)
			}
		}
	})
	return f
}

func requireStartReceipts(t *testing.T, f *retainedAdapterFixture, want int) {
	t.Helper()
	var count int
	if err := f.db.QueryRow(`SELECT count(*) FROM application_lifecycle_effect_receipts
		WHERE job_id=? AND boundary='start'`, f.operation.JobID).Scan(&count); err != nil || count != want {
		t.Fatalf("start receipts=%d want=%d error=%v", count, want, err)
	}
	pending, err := f.repo.PendingStartExists(f.ctx)
	if err != nil || pending != (want < len(f.operation.Pins.Components)) {
		t.Fatalf("pending start fence=%t error=%v", pending, err)
	}
}

func TestWorkerRecoversRunningStartsAcrossAttempts(t *testing.T) {
	f := newStartRecovery(t, 2)
	first := f.operation.Pins.Components[0].Name
	second := f.operation.Pins.Components[1].Name
	f.setAll("exited")
	before, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || len(before.Pending) != 2 {
		t.Fatalf("initial progress: %v", err)
	}
	// Repeated inspection must return the entire unused capacity charge.
	for range 3 {
		if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); n != 0 || err != nil {
			t.Fatalf("stopped roster: n=%d err=%v", n, err)
		}
	}
	requireStartReceipts(t, f, 0)

	// The previous attempt's physical effect survived its missing receipt.
	f.runner.set(second, "running")
	mustExec(t, f.db, `UPDATE jobs SET attempt=attempt+1 WHERE id=?`, f.operation.JobID)
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err == nil || n != 0 {
		t.Fatal("stale worker confirmed a start")
	}
	job, err := f.jobs.Get(f.operation.JobID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, current); n != 1 || err != nil {
		t.Fatalf("partial recovery: n=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 1)
	partial, err := f.repo.ReadWorkerProgress(f.ctx, current)
	if err != nil || len(partial.Pending) != 1 || partial.Pending[0].Key.ComponentName != first ||
		!slices.Contains(before.Pending, partial.Pending[0]) {
		t.Fatalf("pending sibling changed: %v", err)
	}
	roster, err := f.repo.PendingRuntimeStarts(f.ctx, current)
	if err != nil || len(roster) != 2 {
		t.Fatalf("partial roster: %v", err)
	}
	for _, member := range roster {
		if member.Intent.Key.ComponentName == second && (member.Receipt == nil ||
			member.Receipt.WriterAttempt != current.Attempt() || member.Intent.WriterAttempt != f.claim.Attempt() ||
			member.Receipt.Proof.IntentDigest != member.Intent.RequestDigest) {
			t.Fatal("recovery did not preserve the original writer and bind the new observation")
		}
	}
	f.runner.set(second, "exited")
	f.runner.set(first, "running")
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, current); n != 0 || err == nil {
		t.Fatal("drifted receipt allowed a sibling receipt")
	}
	requireStartReceipts(t, f, 1)
	f.runner.set(second, "running")
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, current); n != 1 || err != nil {
		t.Fatalf("second recovery: n=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 2)
	after, err := f.repo.ReadWorkerProgress(f.ctx, current)
	if err != nil || after.Boundary != applifecycle.BoundaryHealth || len(after.Missing) != 1 {
		t.Fatalf("recovery went past health: %v", err)
	}
	count := len(f.runner.kinds())
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, current); err == nil || n != 0 || len(f.runner.kinds()) != count {
		t.Fatal("completed starts authorized a new observation")
	}
}

func TestWorkerRunningStartReceiptRollback(t *testing.T) {
	for _, tc := range []struct{ name, fault string }{
		{"second insert fails", `SELECT RAISE(ABORT,'receipt failure');`},
		{"attempt changes", `UPDATE jobs SET attempt=attempt+1 WHERE id=NEW.job_id;`},
		{"deferred commit fails", `INSERT INTO receipt_commit_fault VALUES('missing-app');`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartRecovery(t, 2)
			f.setAll("running")
			mustExec(t, f.db, `CREATE TABLE receipt_commit_fault(missing_app TEXT NOT NULL
				REFERENCES applications(id) DEFERRABLE INITIALLY DEFERRED)`)
			mustExec(t, f.db, `CREATE TEMP TRIGGER receipt_fault AFTER INSERT ON application_lifecycle_effect_receipts
				WHEN NEW.boundary='start' AND (SELECT COUNT(*) FROM application_lifecycle_effect_receipts
				WHERE job_id=NEW.job_id AND boundary='start')=2 BEGIN `+tc.fault+` END`)
			if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err == nil || n != 0 {
				t.Fatal("claimed receipts despite a failed observation transaction")
			}
			requireStartReceipts(t, f, 0)
			mustExec(t, f.db, `DROP TRIGGER receipt_fault`)
			if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err != nil || n != 2 {
				t.Fatalf("retry: n=%d err=%v", n, err)
			}
			requireStartReceipts(t, f, 2)
		})
	}
}

func TestWorkerRunningStartRefusesUncertainObservation(t *testing.T) {
	t.Run("known state changes between inspections", func(t *testing.T) {
		f := newStartRecovery(t, 1)
		f.setAll("exited")
		f.runner.armAfterNextObservation(func() {
			f.runner.components[f.operation.Pins.Components[0].ContainerID].status = "running"
		})
		if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); !errors.Is(err, ErrRetainedAuthority) || n != 0 {
			t.Fatalf("state change: n=%d err=%v", n, err)
		}
		requireStartReceipts(t, f, 0)
		if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err != nil || n != 1 {
			t.Fatalf("fresh stable retry: n=%d err=%v", n, err)
		}
	})
	t.Run("sibling unknown on second inspection", func(t *testing.T) {
		f := newStartRecovery(t, 2)
		f.setAll("running")
		f.runner.makeUnknownAt(f.operation.Pins.Components[1].Name, 2)
		if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err == nil || n != 0 {
			t.Fatal("unknown sibling allowed an observation")
		}
		requireStartReceipts(t, f, 0)
	})
	t.Run("authority changes during final inspection", func(t *testing.T) {
		f := newStartRecovery(t, 1)
		f.setAll("running")
		// The runner holds its mutex over each hook. A successful independent
		// SQL write also proves no transaction spans the Docker inspection.
		ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
		defer cancel()
		f.runner.armAfterNextObservation(func() {
			f.runner.afterObserve = func() {
				if _, err := f.db.ExecContext(ctx, `UPDATE jobs SET attempt=attempt+1 WHERE id=?`, f.operation.JobID); err != nil {
					t.Fatal(err)
				}
			}
		})
		if n, err := f.adapter.ReconcileRunningStarts(ctx, f.claim); !errors.Is(err, ErrRetainedAuthority) || n != 0 {
			t.Fatalf("stale observation: n=%d err=%v", n, err)
		}
		requireStartReceipts(t, f, 0)
	})
	t.Run("cancel during final inspection", func(t *testing.T) {
		f := newStartRecovery(t, 1)
		f.setAll("running")
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		f.runner.armAfterNextObservation(func() { f.runner.afterObserve = cancel })
		if n, err := f.adapter.ReconcileRunningStarts(ctx, f.claim); err == nil || n != 0 || ctx.Err() == nil {
			t.Fatal("cancelled observation accepted")
		}
		requireStartReceipts(t, f, 0)
	})
	t.Run("job cancelled after inspection without cancelling context", func(t *testing.T) {
		f := newStartRecovery(t, 1)
		f.setAll("running")
		f.runner.armAfterNextObservation(func() {
			f.runner.afterObserve = func() {
				if _, err := f.jobs.Cancel(f.operation.JobID); err != nil {
					t.Fatal(err)
				}
			}
		})
		if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) || n != 0 || f.ctx.Err() != nil {
			t.Fatalf("persisted cancellation: n=%d err=%v", n, err)
		}
		requireStartReceipts(t, f, 0)
	})
	t.Run("runtime of another controller", func(t *testing.T) {
		f := newStartRecovery(t, 1)
		other := newStartRecovery(t, 1)
		mismatch, err := NewRetained(f.db, other.adapter.runtime)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := mismatch.ReconcileRunningStarts(f.ctx, f.claim); err == nil || n != 0 {
			t.Fatal("foreign runtime accepted")
		}
		requireStartReceipts(t, f, 0)
		if len(f.runner.kinds()) != 0 || len(other.runner.kinds()) != 0 {
			t.Fatal("foreign runtime reached inspection")
		}
	})
	t.Run("cancelling phase on a running job", func(t *testing.T) {
		f := newStartRecovery(t, 1)
		f.setAll("running")
		f.runner.armAfterNextObservation(func() {
			f.runner.afterObserve = func() {
				mustExec(t, f.db, `UPDATE jobs SET phase='cancelling' WHERE id=?`, f.operation.JobID)
			}
		})
		if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) || n != 0 {
			t.Fatalf("cancellation during observation: n=%d err=%v", n, err)
		}
		requireStartReceipts(t, f, 0)
	})
	t.Run("incomplete roster and invalid scope", func(t *testing.T) {
		f := newRetainedAdapterFixture(t, 2, applifecycle.Restart, applifecycle.BaselineStopped)
		writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
		beginAdapterEffect(t, f, applifecycle.BoundaryStart, f.operation.Pins.Components[0].Name, applifecycle.EffectCommand)
		if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err == nil || n != 0 {
			t.Fatal("partial start roster accepted")
		}
		if err := f.repo.RetainStartRoster(f.ctx, f.claim); err != nil {
			t.Fatal(err)
		}
		other := newStartRecovery(t, 1)
		if err := f.release(); err != nil {
			t.Fatal(err)
		}
		for _, ctx := range []context.Context{context.Background(), other.ctx, f.ctx} {
			if n, err := f.adapter.ReconcileRunningStarts(ctx, f.claim); err == nil || n != 0 {
				t.Fatal("invalid scope accepted")
			}
		}
		requireStartReceipts(t, f, 0)
		if len(f.runner.kinds()) != 0 {
			t.Fatal("runtime inspected before admission")
		}
	})
}

func TestWorkerRunningStartAfterInterruptedCommand(t *testing.T) {
	f := newRetainedAdapterFixture(t, 1, applifecycle.Restart, applifecycle.BaselineStopped)
	f.setAll("exited")
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	if err := f.repo.RetainStartRoster(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	set, err := f.adapter.PrepareStarts(f.ctx, f.claim)
	if err != nil {
		t.Fatal(err)
	}
	component := f.operation.Pins.Components[0].Name
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.runner.armAfterStartObservation(cancel)
	if proof, err := f.adapter.Start(ctx, f.claim, set, component); err == nil || proof != (applifecycle.EffectProofV1{}) || ctx.Err() == nil {
		t.Fatal("interrupted command returned a usable proof")
	}
	requireStartReceipts(t, f, 0)
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err != nil || n != 1 {
		t.Fatalf("recovery after interrupted command: n=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 1)
	// Recovery must not consume the original attempted reservation. Only
	// the runtime's fresh exact observation can release it.
	if err := f.adapter.ReleaseStarts(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	if f.runner.countStart(component) != 1 || f.runner.count("container stop") != 0 || f.runner.hasDestructive() {
		t.Fatalf("unexpected recovery commands: %v", f.runner.kinds())
	}
}
