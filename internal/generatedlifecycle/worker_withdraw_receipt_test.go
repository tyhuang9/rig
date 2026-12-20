package generatedlifecycle

import (
	"context"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
)

func TestWorkerWithdrawalReceipt(t *testing.T) {
	for _, tc := range []struct {
		action   applifecycle.Action
		baseline applifecycle.BaselineDisposition
		next     applifecycle.Boundary
	}{
		{applifecycle.Stop, applifecycle.BaselineRunning, applifecycle.BoundaryStop},
		{applifecycle.Restart, applifecycle.BaselineRunning, applifecycle.BoundaryStop},
		{applifecycle.Stop, applifecycle.BaselineStopped, applifecycle.BoundaryStop},
		{applifecycle.Start, applifecycle.BaselineStopped, applifecycle.BoundaryStart},
		{applifecycle.Restart, applifecycle.BaselineStopped, applifecycle.BoundaryStart},
	} {
		t.Run(string(tc.action)+"_"+string(tc.baseline), func(t *testing.T) {
			anchor := withdrawalTestAnchor()
			f := newRetainedAdapterFixtureWithRoute(t, 2, tc.action, tc.baseline, anchor)
			progress, err := f.repo.RetainWithdrawal(f.ctx, f.claim, anchor)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := progress.PendingWithdrawal()
			if err != nil {
				t.Fatal(err)
			}
			proof := applifecycle.WithdrawalObservation{
				Attempt: f.claim.Attempt(), IntentDigest: intent.RequestDigest, RouteDigest: strings.Repeat("e", 64),
			}
			refuse := func(c context.Context, p applifecycle.WithdrawalObservation) {
				t.Helper()
				if err := f.repo.CommitWithdrawal(c, f.claim, p); err == nil {
					t.Fatal("invalid receipt accepted")
				}
				requireWithdrawalJournal(t, f, 1)
			}
			refuse(context.Background(), proof)
			stale := proof
			stale.IntentDigest = strings.Repeat("9", 64)
			refuse(f.ctx, stale)
			wrong := proof
			wrong.RouteDigest = "invalid"
			refuse(f.ctx, wrong)
			mustExec(t, f.db, `CREATE TEMP TRIGGER change_attempt_after_withdraw_receipt AFTER INSERT ON application_lifecycle_effect_receipts
				WHEN NEW.boundary='withdraw' BEGIN UPDATE jobs SET attempt=attempt+1 WHERE id=NEW.job_id; END`)
			refuse(f.ctx, proof)
			mustExec(t, f.db, "DROP TRIGGER change_attempt_after_withdraw_receipt")
			mustExec(t, f.db, "UPDATE jobs SET attempt=attempt+1 WHERE id=?", f.operation.JobID)
			refuse(f.ctx, proof)
			job, err := f.jobs.Get(f.operation.JobID)
			if err != nil {
				t.Fatal(err)
			}
			claim, err := applifecycle.WorkerClaimFor(job)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.repo.CommitWithdrawal(f.ctx, claim, proof); err == nil {
				t.Fatal("previous attempt observation authorized a receipt")
			}
			requireWithdrawalJournal(t, f, 1)
			proof.Attempt = claim.Attempt()
			if err := f.repo.CommitWithdrawal(f.ctx, claim, proof); err != nil {
				t.Fatal(err)
			}
			// A lost commit acknowledgment is recovered via progress. Replaying
			// the old gateway result cannot authorize a second observation.
			if err := f.repo.CommitWithdrawal(f.ctx, claim, proof); err == nil {
				t.Fatal("stale observation accepted again")
			}
			after, err := f.repo.ReadWorkerProgress(f.ctx, claim)
			if err != nil || after.Boundary != tc.next || len(after.Pending) != 0 || len(after.Missing) != 2 {
				t.Fatalf("wrong next boundary: %v", err)
			}
			var n, writer int
			if err := f.db.QueryRow("SELECT count(*),max(writer_attempt) FROM application_lifecycle_effect_receipts WHERE job_id=?", f.operation.JobID).Scan(&n, &writer); err != nil || n != 1 || writer != claim.Attempt() || len(f.runner.kinds()) != 0 {
				t.Fatalf("unexpected receipt or command: %v", err)
			}
		})
	}
}
