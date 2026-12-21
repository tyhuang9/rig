package applifecycle

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/database"
	"github.com/hostd/hostd/internal/jobs"
)

func workerFixture(t *testing.T, action Action, baseline BaselineDisposition) (*operationFixture, Operation, WorkerClaim) {
	t.Helper()
	f := newOperationFixture(t, 2)
	request := f.request(action, baseline, "worker-progress", 0)
	accepted, err := f.repo.Accept(context.Background(), f.jobs, request, f.pins)
	if err != nil {
		t.Fatal(err)
	}
	return f, accepted.Operation, runningClaim(t, f, accepted.Operation.JobID)
}

func requireProgress(t *testing.T, f *operationFixture, claim WorkerClaim, operation Operation, boundary Boundary, missing []EffectRequestV1, pending []Intent) {
	t.Helper()
	progress, err := f.repo.ReadWorkerProgress(context.Background(), claim)
	if err != nil || !reflect.DeepEqual(progress.Operation, operation) || progress.Boundary != boundary ||
		progress.Complete != (boundary == "") || !reflect.DeepEqual(progress.Missing, missing) ||
		!reflect.DeepEqual(progress.Pending, pending) {
		t.Fatalf("expected %q with %d missing and %d pending, got %q with %d missing and %d pending, complete=%t err=%v",
			boundary, len(missing), len(pending), progress.Boundary, len(progress.Missing), len(progress.Pending), progress.Complete, err)
	}
}

func requireProgressRefused(t *testing.T, ctx context.Context, f *operationFixture, claim WorkerClaim, want error) {
	t.Helper()
	progress, err := f.repo.ReadWorkerProgress(ctx, claim)
	if !errors.Is(err, want) || !reflect.DeepEqual(progress, WorkerProgress{}) {
		t.Fatalf("expected empty refused result with %v, got boundary=%q complete=%t err=%v", want, progress.Boundary, progress.Complete, err)
	}
}

func TestLifecycleWorkerProgressAllBoundaries(t *testing.T) {
	for _, test := range []struct {
		action   Action
		baseline BaselineDisposition
		order    []Boundary
	}{
		{Stop, BaselineRunning, []Boundary{BoundaryWithdraw, BoundaryStop, BoundaryComplete}},
		{Stop, BaselineStopped, []Boundary{BoundaryWithdraw, BoundaryStop, BoundaryComplete}},
		{Start, BaselineRunning, []Boundary{BoundaryHealth, BoundaryPublish, BoundaryComplete}},
		{Start, BaselineStopped, []Boundary{BoundaryWithdraw, BoundaryStart, BoundaryHealth, BoundaryPublish, BoundaryComplete}},
		{Restart, BaselineStopped, []Boundary{BoundaryWithdraw, BoundaryStart, BoundaryHealth, BoundaryPublish, BoundaryComplete}},
		{Restart, BaselineRunning, []Boundary{BoundaryWithdraw, BoundaryStop, BoundaryStart, BoundaryHealth, BoundaryPublish, BoundaryComplete}},
	} {
		t.Run(string(test.action)+"-"+string(test.baseline), func(t *testing.T) {
			f, op, claim := workerFixture(t, test.action, test.baseline)
			outcomes := map[Boundary]Outcome{
				BoundaryWithdraw: OutcomeRoutesAbsent, BoundaryStop: OutcomeContainerStopped, BoundaryStart: OutcomeContainerRunning,
				BoundaryHealth: OutcomeHealthy, BoundaryPublish: OutcomeServing, BoundaryComplete: OutcomeCompleteRunning,
			}
			if test.action == Stop {
				outcomes[BoundaryComplete] = OutcomeCompleteStopped
			}
			n := 0
			for _, boundary := range test.order {
				mode := modeFor(op, boundary)
				names := []string{""}
				if boundary == BoundaryStart || boundary == BoundaryStop {
					names = op.Pins.Configuration.RuntimeComponents
				}
				var requests []EffectRequestV1
				for _, name := range names {
					requests = append(requests, effectRequest(op, boundary, name, mode))
				}
				for i := len(names) - 1; i >= 0; i-- {
					requireProgress(t, f, claim, op, boundary, requests[:i+1], nil)
					assertJournalCounts(t, f.db, op.JobID, n, n)
					writeEffect(t, f, claim, op, boundary, names[i], mode, outcomes[boundary])
					n++
				}
			}
			requireProgress(t, f, claim, op, "", nil, nil)
			assertJournalCounts(t, f.db, op.JobID, n, n)
		})
	}
}

func TestLifecycleWorkerProgressReopensPendingStartWithoutReplay(t *testing.T) {
	f, op, claim := workerFixture(t, Start, BaselineStopped)
	writeEffect(t, f, claim, op, BoundaryWithdraw, "", EffectObservationOnly, OutcomeRoutesAbsent)
	first, second := op.Pins.Components[0].Name, op.Pins.Components[1].Name
	intent, created, err := beginEffect(t, f, claim, op, BoundaryStart, first, EffectCommand)
	if err != nil || !created {
		t.Fatalf("start intent created=%t err=%v", created, err)
	}
	requireProgress(t, f, claim, op, BoundaryStart, []EffectRequestV1{effectRequest(op, BoundaryStart, second, EffectCommand)}, []Intent{intent})
	writeEffect(t, f, claim, op, BoundaryStart, second, EffectCommand, OutcomeContainerRunning)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(f.dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f.db, f.repo = db, New(db)
	if _, err := db.Exec(`UPDATE jobs SET attempt=attempt+1 WHERE id=?`, op.JobID); err != nil {
		t.Fatal(err)
	}
	requireProgressRefused(t, context.Background(), f, claim, ErrEffectNotAuthorized)
	resumed, err := WorkerClaimFor(mustJob(t, jobs.New(db), op.JobID))
	if err != nil {
		t.Fatal(err)
	}
	requireProgress(t, f, resumed, op, BoundaryStart, nil, []Intent{intent})
	assertJournalCounts(t, db, op.JobID, 3, 2)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, created, err := f.repo.ObserveBoundaryTx(context.Background(), tx, resumed, intent, effectProof(op, intent, OutcomeContainerRunning)); err != nil || !created {
		t.Fatalf("new attempt receipt created=%t err=%v", created, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	requireProgress(t, f, resumed, op, BoundaryHealth, []EffectRequestV1{effectRequest(op, BoundaryHealth, "", EffectObservationOnly)}, nil)
	assertJournalCounts(t, db, op.JobID, 3, 3)
}

func TestLifecycleWorkerProgressNewRevisionAfterCompleteHistory(t *testing.T) {
	f, op, claim := workerFixture(t, Start, BaselineRunning)
	runCompleteGraph(t, f, claim, op)
	if _, err := f.db.Exec(`UPDATE jobs SET status='succeeded',phase='succeeded' WHERE id=?`, op.JobID); err != nil {
		t.Fatal(err)
	}
	request := f.request(Restart, BaselineRunning, "next", 1)
	accepted, err := f.repo.Accept(context.Background(), f.jobs, request, f.pins)
	if err != nil {
		t.Fatal(err)
	}
	next := accepted.Operation
	current := runningClaim(t, f, next.JobID)
	requireProgress(t, f, current, next, BoundaryWithdraw, []EffectRequestV1{effectRequest(next, BoundaryWithdraw, "", EffectCommand)}, nil)
	previous, err := intentByKey(context.Background(), f.db, op.JobID, BoundaryPublish, "")
	if err != nil {
		t.Fatal(err)
	}
	read, err := f.repo.ReadWorkerProgress(context.Background(), current)
	if err != nil || read.PreviousPublication == nil || *read.PreviousPublication != previous {
		t.Fatalf("missing previous publication: %v", err)
	}
	read.PreviousPublication.Request.ApplicationID = "mutated"
	again, err := f.repo.ReadWorkerProgress(context.Background(), current)
	if err != nil || again.PreviousPublication == nil || *again.PreviousPublication != previous {
		t.Fatal("previous publication aliased the caller")
	}
	assertJournalCounts(t, f.db, op.JobID, 3, 3)
	assertJournalCounts(t, f.db, next.JobID, 0, 0)
	writeEffect(t, f, current, next, BoundaryWithdraw, "", EffectCommand, OutcomeRoutesAbsent)
	withdrawn, err := f.repo.ReadWorkerProgress(context.Background(), current)
	if err != nil || withdrawn.Boundary != BoundaryStop || withdrawn.CompletedWithdrawal == nil ||
		withdrawn.CompletedWithdrawal.JobID != next.JobID || withdrawn.PreviousPublication == nil || *withdrawn.PreviousPublication != previous {
		t.Fatalf("stop lost its history: %v", err)
	}
	withdrawn.CompletedWithdrawal.Request.ApplicationID = "mutated"
	check, err := f.repo.ReadWorkerProgress(context.Background(), current)
	if err != nil || check.CompletedWithdrawal == nil || check.CompletedWithdrawal.Request.ApplicationID != next.ApplicationID {
		t.Fatal("stop history aliased the caller")
	}
	if _, err := check.PendingWithdrawal(); err == nil {
		t.Fatal("completed withdrawal became pending")
	}
	assertJournalCounts(t, f.db, next.JobID, 1, 1)
	for _, boundary := range []Boundary{BoundaryStop, BoundaryStart} {
		nextBoundary, outcome := BoundaryStart, OutcomeContainerStopped
		if boundary == BoundaryStart {
			nextBoundary, outcome = BoundaryHealth, OutcomeContainerRunning
		}
		for _, name := range next.Pins.Configuration.RuntimeComponents {
			writeEffect(t, f, current, next, boundary, name, modeFor(next, boundary), outcome)
		}
		p, err := f.repo.ReadWorkerProgress(context.Background(), current)
		if err != nil || p.Boundary != nextBoundary || p.CompletedWithdrawal == nil ||
			*p.CompletedWithdrawal != *check.CompletedWithdrawal || p.PreviousPublication == nil || *p.PreviousPublication != previous {
			t.Fatalf("lost restart history at %s: %v", nextBoundary, err)
		}
	}
}

func TestLifecycleWorkerProgressRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("cancellation and inactive claims", func(t *testing.T) {
		f, op, claim := workerFixture(t, Stop, BaselineRunning)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		requireProgressRefused(t, canceled, f, claim, context.Canceled)
		requireProgressRefused(t, ctx, f, WorkerClaim{}, ErrEffectNotAuthorized)
		if _, err := f.jobs.Cancel(op.JobID); err != nil {
			t.Fatal(err)
		}
		requireProgressRefused(t, ctx, f, claim, ErrEffectNotAuthorized)
		for _, status := range []string{"waiting_user", "succeeded"} {
			var pause any
			if status == "waiting_user" {
				pause = "route_reconciliation_required"
			}
			if _, err := f.db.Exec(`UPDATE jobs SET status=?,phase=?,pause_disposition=? WHERE id=?`, status, status, pause, op.JobID); err != nil {
				t.Fatal(err)
			}
			requireProgressRefused(t, ctx, f, claim, ErrEffectNotAuthorized)
		}
		assertJournalCounts(t, f.db, op.JobID, 0, 0)
	})
	t.Run("future writer", func(t *testing.T) {
		f, op, claim := workerFixture(t, Stop, BaselineRunning)
		later := runningClaim(t, f, op.JobID)
		if _, created, err := beginEffect(t, f, later, op, BoundaryWithdraw, "", EffectCommand); err != nil || !created {
			t.Fatalf("withdraw intent created=%t err=%v", created, err)
		}
		if _, err := f.db.Exec(`UPDATE jobs SET attempt=? WHERE id=?`, claim.Attempt(), op.JobID); err != nil {
			t.Fatal(err)
		}
		requireProgressRefused(t, ctx, f, claim, ErrInvalidEffect)
	})
	t.Run("crossed pin identity", func(t *testing.T) {
		f, op, claim := workerFixture(t, Stop, BaselineRunning)
		if _, err := f.db.Exec(`DROP TRIGGER application_lifecycle_operation_immutable`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(`UPDATE application_lifecycle_operations SET pins_digest=? WHERE job_id=?`, strings.Repeat("0", 64), op.JobID); err != nil {
			t.Fatal(err)
		}
		requireProgressRefused(t, ctx, f, claim, ErrInvalidOperation)
	})
	t.Run("older unresolved operation", func(t *testing.T) {
		f, op, _ := workerFixture(t, Start, BaselineRunning)
		if _, err := f.db.Exec(`UPDATE jobs SET status='succeeded',phase='succeeded' WHERE id=?`, op.JobID); err != nil {
			t.Fatal(err)
		}
		request := f.request(Restart, BaselineRunning, "later", 1)
		accepted, err := f.repo.Accept(ctx, f.jobs, request, f.pins)
		if err != nil {
			t.Fatal(err)
		}
		claim := runningClaim(t, f, accepted.Operation.JobID)
		requireProgressRefused(t, ctx, f, claim, ErrEffectNotAuthorized)
		assertJournalCounts(t, f.db, claim.JobID(), 0, 0)
	})
	t.Run("missing active head", func(t *testing.T) {
		f, _, claim := workerFixture(t, Stop, BaselineRunning)
		if _, err := f.db.Exec(`DELETE FROM generated_runtime_active_heads WHERE app_id=?`, f.appID); err != nil {
			t.Fatal(err)
		}
		requireProgressRefused(t, ctx, f, claim, ErrEffectNotAuthorized)
	})
	t.Run("damaged later sibling", func(t *testing.T) {
		f, op, claim := workerFixture(t, Stop, BaselineRunning)
		writeEffect(t, f, claim, op, BoundaryWithdraw, "", EffectCommand, OutcomeRoutesAbsent)
		request := effectRequest(op, BoundaryStop, op.Pins.Components[1].Name, EffectCommand)
		raw, _, err := canonicalEffectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		if err := insertRawEffectIntent(f.db, op.JobID, claim.Attempt(), request, raw, strings.Repeat("0", 64)); err != nil {
			t.Fatal(err)
		}
		requireProgressRefused(t, ctx, f, claim, ErrInvalidEffect)
		assertJournalCounts(t, f.db, op.JobID, 2, 1)
	})
	t.Run("receipt gap before publish", func(t *testing.T) {
		f, op, claim := workerFixture(t, Start, BaselineRunning)
		runCompleteGraph(t, f, claim, op)
		if _, err := f.db.Exec(`DROP TRIGGER application_lifecycle_effect_receipt_retain`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(`DELETE FROM application_lifecycle_effect_receipts WHERE job_id=? AND boundary='health'`, op.JobID); err != nil {
			t.Fatal(err)
		}
		requireProgressRefused(t, ctx, f, claim, ErrInvalidEffect)
		assertJournalCounts(t, f.db, op.JobID, 3, 2)
	})
}

func TestLifecycleWorkerProgressRepeatedStopsBeforePublication(t *testing.T) {
	ctx := context.Background()
	f, op, claim := workerFixture(t, Stop, BaselineRunning)
	advance := func(action Action, key string) {
		runCompleteGraph(t, f, claim, op)
		if _, err := f.db.Exec("UPDATE jobs SET status='succeeded',phase='succeeded' WHERE id=?", op.JobID); err != nil {
			t.Fatal(err)
		}
		request := f.request(action, BaselineStopped, key, op.DesiredRevision)
		next, err := f.repo.Accept(ctx, f.jobs, request, f.pins)
		if err != nil {
			t.Fatal(err)
		}
		op = next.Operation
		claim = runningClaim(t, f, op.JobID)
	}
	first := op.JobID
	advance(Stop, "repeated-stop")
	advance(Start, "start-again")
	writeEffect(t, f, claim, op, BoundaryWithdraw, "", EffectObservationOnly, OutcomeRoutesAbsent)
	for _, v := range op.Pins.Components {
		writeEffect(t, f, claim, op, BoundaryStart, v.Name, EffectCommand, OutcomeContainerRunning)
	}
	writeEffect(t, f, claim, op, BoundaryHealth, "", EffectObservationOnly, OutcomeHealthy)
	p, err := f.repo.ReadWorkerProgress(ctx, claim)
	if err != nil || p.Boundary != BoundaryPublish || p.PreviousStop == nil || p.PreviousStop.JobID != first ||
		p.PreviousStop.Request.Mode != EffectCommand || p.PreviousPublication != nil || p.CompletedWithdrawal == nil ||
		p.CompletedWithdrawal.Request.Mode != EffectObservationOnly || p.CompletedWithdrawal.JobID != op.JobID {
		t.Fatalf("stopped authority lost: %v", err)
	}
}
