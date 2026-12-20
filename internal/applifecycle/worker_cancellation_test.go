package applifecycle

import (
	"context"
	"errors"
	"testing"
)

func TestCancellingPhaseRefusesLifecycleEffects(t *testing.T) {
	ctx := context.Background()
	f, op, claim := workerFixture(t, Start, BaselineStopped)
	withdraw := writeEffect(t, f, claim, op, BoundaryWithdraw, "", EffectObservationOnly, OutcomeRoutesAbsent)
	first := op.Pins.Components[0].Name
	pending, created, err := beginEffect(t, f, claim, op, BoundaryStart, first, EffectCommand)
	if err != nil || !created {
		t.Fatalf("pending start: created=%t err=%v", created, err)
	}
	if _, err := f.db.Exec(`UPDATE jobs SET phase='cancelling' WHERE id=? AND status='running'`, op.JobID); err != nil {
		t.Fatal(err)
	}
	job := mustJob(t, f.jobs, op.JobID)
	if job.Status != "running" || job.Phase != "cancelling" || job.Attempt != claim.Attempt() {
		t.Fatal("fixture did not retain the running attempt")
	}
	if _, err := WorkerClaimFor(job); !errors.Is(err, ErrEffectNotAuthorized) {
		t.Errorf("new claim for cancelling job: %v", err)
	}
	if _, err := f.repo.ReadWorkerProgress(ctx, claim); !errors.Is(err, ErrEffectNotAuthorized) {
		t.Errorf("worker progress while cancelling: %v", err)
	}
	if _, err := f.repo.PendingRuntimeBoundary(ctx, claim, BoundaryStart, first); !errors.Is(err, ErrEffectNotAuthorized) {
		t.Errorf("runtime effect authorized while cancelling: %v", err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// An exact historical read remains possible. It grants no new authority.
	if got, made, err := f.repo.BeginBoundaryTx(ctx, tx, claim, op, pending.Request); err != nil || made || got != pending {
		t.Fatalf("intent replay: made=%t err=%v", made, err)
	}
	if got, made, err := f.repo.ObserveBoundaryTx(ctx, tx, claim, withdraw.intent, withdraw.receipt.Proof); err != nil || made || got != withdraw.receipt {
		t.Fatalf("receipt replay: made=%t err=%v", made, err)
	}
	request := effectRequest(op, BoundaryStart, op.Pins.Components[1].Name, EffectCommand)
	if _, made, err := f.repo.BeginBoundaryTx(ctx, tx, claim, op, request); made || !errors.Is(err, ErrEffectNotAuthorized) {
		t.Errorf("new intent while cancelling: made=%t err=%v", made, err)
	}
	if _, made, err := f.repo.ObserveBoundaryTx(ctx, tx, claim, pending, effectProof(op, pending, OutcomeContainerRunning)); made || !errors.Is(err, ErrEffectNotAuthorized) {
		t.Errorf("new receipt while cancelling: made=%t err=%v", made, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertJournalCounts(t, f.db, op.JobID, 2, 1)
	if exists, err := f.repo.PendingStartExists(ctx); err != nil || !exists {
		t.Fatalf("pending fence lost: exists=%t err=%v", exists, err)
	}
}

func TestCancellingPhaseDuringJournalWriteRollsBackOnlyEffect(t *testing.T) {
	for _, kind := range []string{"intents", "receipts"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			f, op, claim := workerFixture(t, Start, BaselineStopped)
			writeEffect(t, f, claim, op, BoundaryWithdraw, "", EffectObservationOnly, OutcomeRoutesAbsent)
			name := op.Pins.Components[0].Name
			var intent Intent
			wantIntents := 1
			if kind == "receipts" {
				var err error
				intent, _, err = beginEffect(t, f, claim, op, BoundaryStart, name, EffectCommand)
				if err != nil {
					t.Fatal(err)
				}
				wantIntents++
			}
			if _, err := f.db.Exec(`CREATE TEMP TRIGGER cancel_insert AFTER INSERT ON application_lifecycle_effect_` + kind +
				` BEGIN UPDATE jobs SET phase='cancelling' WHERE id=NEW.job_id; END`); err != nil {
				t.Fatal(err)
			}
			tx, err := f.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(`INSERT INTO audit_events(actor_id,action,resource_type,resource_id,metadata_json,created_at)
				VALUES(?,'caller.cancel','application',?,'{}',?)`, f.actorID, f.appID, operationStamp()); err != nil {
				t.Fatal(err)
			}
			var made bool
			if kind == "intents" {
				_, made, err = f.repo.BeginBoundaryTx(ctx, tx, claim, op, effectRequest(op, BoundaryStart, name, EffectCommand))
			} else {
				_, made, err = f.repo.ObserveBoundaryTx(ctx, tx, claim, intent, effectProof(op, intent, OutcomeContainerRunning))
			}
			if made || !errors.Is(err, ErrEffectNotAuthorized) {
				t.Fatalf("unexpected journal write: made=%t err=%v", made, err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			assertJournalCounts(t, f.db, op.JobID, wantIntents, 1)
			assertAuditCount(t, f.db, f.appID, "caller.cancel", 1)
		})
	}
}
