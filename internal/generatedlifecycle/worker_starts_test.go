package generatedlifecycle

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

func requireStartIntentCount(t *testing.T, f *retainedAdapterFixture, want int) {
	t.Helper()
	var count int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM application_lifecycle_effect_intents
		WHERE job_id=? AND boundary='start'`, f.operation.JobID).Scan(&count); err != nil || count != want {
		t.Fatalf("start intent count=%d want=%d error=%v", count, want, err)
	}
	if len(f.runner.kinds()) != 0 {
		t.Fatal("retaining start intents issued a runtime command")
	}
}

func TestWorkerStartRosterRollsBackBothIntents(t *testing.T) {
	for _, test := range []struct {
		name    string
		trigger string
	}{
		{"second insert rejected", `SELECT RAISE(ABORT,'second component refused');`},
		{"attempt changes after second insert", `UPDATE jobs SET attempt=attempt+1 WHERE id=NEW.job_id;`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRetainedAdapterFixture(t, 2, applifecycle.Restart, applifecycle.BaselineStopped)
			writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
			mustExec(t, f.db, `CREATE TEMP TRIGGER fault_on_second_start AFTER INSERT ON application_lifecycle_effect_intents
				WHEN NEW.boundary='start' AND (SELECT COUNT(*) FROM application_lifecycle_effect_intents
				 WHERE job_id=NEW.job_id AND boundary='start')=2 BEGIN `+test.trigger+` END`)
			if err := f.repo.RetainStartRoster(f.ctx, f.claim); err == nil {
				t.Fatal("incomplete or stale roster accepted")
			}
			requireStartIntentCount(t, f, 0)
			mustExec(t, f.db, `DROP TRIGGER fault_on_second_start`)
			if err := f.repo.RetainStartRoster(f.ctx, f.claim); err != nil {
				t.Fatal(err)
			}
			requireStartIntentCount(t, f, 2)
		})
	}
}

func TestWorkerStartRosterPreservesPendingIntentAcrossAttempts(t *testing.T) {
	f := newRetainedAdapterFixture(t, 2, applifecycle.Start, applifecycle.BaselineStopped)
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	original := beginAdapterEffect(t, f, applifecycle.BoundaryStart, f.operation.Pins.Components[1].Name, applifecycle.EffectCommand)
	mustExec(t, f.db, `UPDATE jobs SET attempt=attempt+1 WHERE id=?`, f.operation.JobID)
	if err := f.repo.RetainStartRoster(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("stale worker error=%v", err)
	}
	requireStartIntentCount(t, f, 1)
	job, err := f.jobs.Get(f.operation.JobID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	for retry := 0; retry < 2; retry++ {
		if err := f.repo.RetainStartRoster(f.ctx, current); err != nil {
			t.Fatal(err)
		}
		roster, err := f.repo.PendingRuntimeStarts(f.ctx, current)
		if err != nil || len(roster) != 2 || !roster[0].IsPending() || !roster[1].IsPending() ||
			roster[0].Intent.WriterAttempt != current.Attempt() || !reflect.DeepEqual(roster[1].Intent, original) {
			t.Fatalf("previous start was lost or rewritten on retry %d: %v", retry, err)
		}
		requireStartIntentCount(t, f, 2)
	}
}

func TestWorkerStartRosterRequiresLiveScopeAndWithdrawal(t *testing.T) {
	f := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineStopped)
	if err := f.repo.RetainStartRoster(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("missing withdrawal error=%v", err)
	}
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	foreign := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineStopped)
	for _, ctx := range []context.Context{context.Background(), foreign.ctx} {
		if err := f.repo.RetainStartRoster(ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
			t.Fatalf("missing or foreign scope error=%v", err)
		}
	}
	canceled, cancel := context.WithCancel(f.ctx)
	cancel()
	if err := f.repo.RetainStartRoster(canceled, f.claim); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled worker error=%v", err)
	}
	if err := f.release(); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.RetainStartRoster(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("expired scope error=%v", err)
	}
	requireStartIntentCount(t, f, 0)
}

func TestWorkerStartRosterRejectsCancelledWorker(t *testing.T) {
	f := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineStopped)
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	job, err := f.jobs.Cancel(f.operation.JobID)
	if err != nil || job.Status != string(jobs.Waiting) {
		t.Fatalf("cancel worker: %v", err)
	}
	if err := f.repo.RetainStartRoster(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("cancelled worker error=%v", err)
	}
	requireStartIntentCount(t, f, 0)
}
