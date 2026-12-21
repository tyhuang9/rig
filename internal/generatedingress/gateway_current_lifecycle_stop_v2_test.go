package generatedingress

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

func (d gatewayWithdrawalDriver) withStopGateway(ctx context.Context, repo gatewayStopJournal,
	claim applifecycle.WorkerClaim, run func(func() error) error,
) error {
	return d.withDormantGateway(ctx, stopDelivery(repo), claim, run)
}

type stopProgressReader struct {
	*withdrawalRecordingJournal
	reads    int
	refuseAt int
}

func (r *stopProgressReader) ReadStopProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	r.reads++
	if r.reads == r.refuseAt {
		return applifecycle.WorkerProgress{}, applifecycle.ErrEffectNotAuthorized
	}
	return r.progress, nil
}

func TestGatewayCurrentLifecycleStopGateway(t *testing.T) {
	f, ctx, state, _, id := withdrawalGatewayFixture(t)
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	progress := gatewayWithdrawalProgress(t, state, id, applifecycle.Stop)
	plan, err := gatewayCurrentWithdrawalPlanV2(state, progress)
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
	stopReader := func(p applifecycle.WorkerProgress) *stopProgressReader {
		p.CompletedWithdrawal = &p.Pending[0]
		p.Pending = nil
		p.Boundary = applifecycle.BoundaryStop
		return &stopProgressReader{withdrawalRecordingJournal: &withdrawalRecordingJournal{gatewayWithdrawalTestRepository: &gatewayWithdrawalTestRepository{progress: p}}}
	}
	claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: progress.Operation.JobID, Attempt: 2, Status: string(jobs.Running)})
	if err != nil {
		t.Fatal(err)
	}
	observer, r := withdrawalTestObserver(t, f, target, plan.Effective)
	d := gatewayWithdrawalDriver{observer}
	repo := stopReader(progress)
	var saved func() error
	if err := d.withStopGateway(ctx, repo, claim, func(check func() error) error { saved = check; return check() }); err != nil || saved == nil {
		t.Fatalf("withdrawn admission: %v", err)
	}
	before := len(r.requests)
	if saved() == nil || len(r.requests) != before {
		t.Fatal("reused check outside locks")
	}
	// A later Stop of the already stopped application preserves its authority.
	dormant := stopReader(gatewayWithdrawalProgress(t, plan.Effective, id, applifecycle.Stop))
	if err := d.withStopGateway(ctx, dormant, claim, func(check func() error) error { return check() }); err != nil {
		t.Fatalf("observation-only admission: %v", err)
	}
	refuse := func(contextToUse context.Context, reader *stopProgressReader) {
		t.Helper()
		if err := d.withStopGateway(contextToUse, reader, claim, func(func() error) error { t.Fatal("invalid worker admitted"); return nil }); err == nil {
			t.Fatal("invalid worker accepted")
		}
	}
	beforeRefusal := len(r.requests)
	refuse(context.Background(), repo)
	blocked := stopReader(progress)
	blocked.blocked = true
	refuse(ctx, blocked)
	later := stopReader(progress)
	later.progress.Boundary = applifecycle.BoundaryStart
	refuse(ctx, later)
	if len(r.requests) != beforeRefusal {
		t.Fatal("invalid boundary reached Docker")
	}
	stale := stopReader(progress)
	stale.refuseAt = 2
	refuse(ctx, stale)
	if stale.reads != 2 {
		t.Fatal("missing post-probe worker read")
	}
	invalid := stopReader(progress)
	invalid.progress.CompletedWithdrawal = nil
	refuse(ctx, invalid)
	future := stopReader(progress)
	intent := *future.progress.CompletedWithdrawal
	intent.WriterAttempt = 3
	future.progress.CompletedWithdrawal = &intent
	refuse(ctx, future)

	for _, field := range []string{"live", "restart"} {
		t.Run(field, func(t *testing.T) {
			name := target.Identity.Rebind.ActiveConfigFilename
			admitted := false
			err := d.withStopGateway(ctx, repo, claim, func(check func() error) error {
				admitted = true
				live, restart := r.live, r.files[name]
				serving := gatewayCurrentProjectionV2ConfigBytes(t, state)
				defer clear(serving)
				if field == "live" {
					r.live = serving
				} else {
					r.files[name] = serving
				}
				if check() == nil {
					t.Fatal("restored traffic accepted")
				}
				r.live, r.files[name] = live, restart
				count := len(r.requests)
				if check() == nil || len(r.requests) != count {
					t.Fatal("failed check could be reused")
				}
				return nil // ignoring a refusal must still fail the enclosing call
			})
			if !admitted || err == nil {
				t.Fatalf("expected refusal after admission: %v", err)
			}
		})
	}
	after, err := os.ReadFile(store.path)
	defer clear(after)
	if err != nil || !bytes.Equal(frozen, after) || len(r.effects) != 0 {
		t.Fatal("stop admission repaired or rewrote gateway state")
	}
}
