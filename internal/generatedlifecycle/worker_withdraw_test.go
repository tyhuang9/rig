package generatedlifecycle

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
)

func withdrawalTestAnchor() applifecycle.AppRouteAnchor {
	return applifecycle.AppRouteAnchor{
		Version: applifecycle.RouteAnchorVersionV2, ProtectedFormatVersion: 2,
		SelectedLineageKind: "gateway_upgrade", SelectedLineageGeneration: 0,
		SelectedLineageOperationID:   "716471fb-8f35-4679-8890-0cedfc445395",
		SelectedLineageJournalDigest: strings.Repeat("b", 64),
		OriginDigest:                 strings.Repeat("a", 64), TargetRecordDigest: strings.Repeat("d", 64),
	}
}

func requireWithdrawalJournal(t *testing.T, f *retainedAdapterFixture, count int) {
	t.Helper()
	var intents, receipts int
	if err := f.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM application_lifecycle_effect_intents WHERE job_id=?),
		(SELECT COUNT(*) FROM application_lifecycle_effect_receipts WHERE job_id=?)`,
		f.operation.JobID, f.operation.JobID).Scan(&intents, &receipts); err != nil ||
		intents != count || receipts != 0 || len(f.runner.kinds()) != 0 {
		t.Fatalf("intents=%d receipts=%d commands=%v error=%v", intents, receipts, f.runner.kinds(), err)
	}
}

func TestWorkerWithdrawalIntentAndAttemptRecovery(t *testing.T) {
	for _, test := range []struct {
		action   applifecycle.Action
		baseline applifecycle.BaselineDisposition
		mode     applifecycle.EffectMode
	}{
		{applifecycle.Stop, applifecycle.BaselineRunning, applifecycle.EffectCommand},
		{applifecycle.Restart, applifecycle.BaselineRunning, applifecycle.EffectCommand},
		{applifecycle.Stop, applifecycle.BaselineStopped, applifecycle.EffectObservationOnly},
		{applifecycle.Start, applifecycle.BaselineStopped, applifecycle.EffectObservationOnly},
		{applifecycle.Restart, applifecycle.BaselineStopped, applifecycle.EffectObservationOnly},
	} {
		t.Run(string(test.action)+"_"+string(test.baseline), func(t *testing.T) {
			anchor := withdrawalTestAnchor()
			f := newRetainedAdapterFixtureWithRoute(t, 2, test.action, test.baseline, anchor)
			before, err := f.repo.ReadWithdrawalProgress(f.ctx, f.claim)
			if err != nil || len(before.Missing) != 1 || len(before.Pending) != 0 {
				t.Fatalf("preparation snapshot: %v", err)
			}
			first, err := f.repo.RetainWithdrawal(f.ctx, f.claim, anchor)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := first.PendingWithdrawal()
			if err != nil || intent.Request.Mode != test.mode || intent.WriterAttempt != f.claim.Attempt() ||
				intent.Request.PinsDigest != f.operation.PinsDigest || intent.JobID != f.operation.JobID {
				t.Fatalf("withdrawal intent: %v", err)
			}
			mustExec(t, f.db, "UPDATE jobs SET attempt=attempt+1 WHERE id=?", f.operation.JobID)
			if _, err := f.repo.RetainWithdrawal(f.ctx, f.claim, anchor); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
				t.Fatalf("stale worker: %v", err)
			}
			job, err := f.jobs.Get(f.operation.JobID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := applifecycle.WorkerClaimFor(job)
			if err != nil {
				t.Fatal(err)
			}
			retry, err := f.repo.RetainWithdrawal(f.ctx, current, anchor)
			if err != nil || !reflect.DeepEqual(retry, first) {
				t.Fatalf("retry changed retained request: %v", err)
			}
			after, err := f.repo.ReadWithdrawalProgress(f.ctx, current)
			if err != nil || !reflect.DeepEqual(after, retry) {
				t.Fatalf("worker readback: %v", err)
			}
			requireWithdrawalJournal(t, f, 1)
		})
	}
}

func TestWorkerWithdrawalRefusesBeforeCommit(t *testing.T) {
	anchor := withdrawalTestAnchor()
	f := newRetainedAdapterFixtureWithRoute(t, 1, applifecycle.Stop, applifecycle.BaselineRunning, anchor)
	refuse := func(ctx context.Context, a applifecycle.AppRouteAnchor) {
		t.Helper()
		if got, err := f.repo.RetainWithdrawal(ctx, f.claim, a); err == nil || !reflect.DeepEqual(got, applifecycle.WorkerProgress{}) {
			t.Fatal("invalid withdrawal returned progress")
		}
		requireWithdrawalJournal(t, f, 0)
	}
	if _, err := f.repo.ReadWithdrawalProgress(context.Background(), f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("missing read scope: %v", err)
	}
	refuse(context.Background(), anchor)
	drift := anchor
	drift.TargetRecordDigest = strings.Repeat("e", 64)
	refuse(f.ctx, drift)
	refuse(f.ctx, applifecycle.AppRouteAnchor{})
	mustExec(t, f.db, `CREATE TEMP TRIGGER change_worker_during_withdrawal AFTER INSERT ON application_lifecycle_effect_intents
		WHEN NEW.boundary='withdraw' BEGIN UPDATE jobs SET attempt=attempt+1 WHERE id=NEW.job_id; END`)
	refuse(f.ctx, anchor)
	mustExec(t, f.db, "DROP TRIGGER change_worker_during_withdrawal")
	if _, err := f.repo.ReadWorkerProgress(f.ctx, f.claim); err != nil {
		t.Fatalf("attempt change escaped rollback: %v", err)
	}
	if _, err := f.jobs.Cancel(f.operation.JobID); err != nil {
		t.Fatal(err)
	}
	refuse(f.ctx, anchor)
	if _, err := f.repo.ReadWithdrawalProgress(f.ctx, f.claim); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("cancelled worker read: %v", err)
	}
}

func TestWorkerWithdrawalRequiresV2AndCurrentBoundary(t *testing.T) {
	anchor := withdrawalTestAnchor()
	legacy := newRetainedAdapterFixture(t, 1, applifecycle.Restart, applifecycle.BaselineRunning)
	if _, err := legacy.repo.RetainWithdrawal(legacy.ctx, legacy.claim, anchor); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("legacy state was re-anchored: %v", err)
	}
	requireWithdrawalJournal(t, legacy, 0)
	running := newRetainedAdapterFixtureWithRoute(t, 1, applifecycle.Start, applifecycle.BaselineRunning, anchor)
	if _, err := running.repo.RetainWithdrawal(running.ctx, running.claim, anchor); !errors.Is(err, applifecycle.ErrEffectNotAuthorized) {
		t.Fatalf("start from running attempted withdrawal: %v", err)
	}
	requireWithdrawalJournal(t, running, 0)
}
