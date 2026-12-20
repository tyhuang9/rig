package generatedlifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedingress"
)

func stopDispatchFixture(t *testing.T, action applifecycle.Action, baseline applifecycle.BaselineDisposition) *retainedAdapterFixture {
	t.Helper()
	anchor := withdrawalTestAnchor()
	anchor.SelectedLineageKind = "gateway_rebind"
	anchor.SelectedLineageGeneration = 1
	anchor.SelectedLineageTerminalDigest, anchor.SelectedLineageJournalDigest = anchor.SelectedLineageJournalDigest, ""
	f := newRetainedAdapterFixtureWithRoute(t, 2, action, baseline, anchor)
	p, err := f.repo.RetainWithdrawal(f.ctx, f.claim, anchor)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := p.PendingWithdrawal()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repo.CommitWithdrawal(f.ctx, f.claim, applifecycle.WithdrawalObservation{
		Attempt: f.claim.Attempt(), IntentDigest: intent.RequestDigest, RouteDigest: strings.Repeat("e", 64),
	}); err != nil {
		t.Fatal(err)
	}
	if baseline == applifecycle.BaselineRunning {
		f.setAll("running")
	} else {
		f.setAll("exited")
	}
	return f
}

func TestWorkerStopDispatchRetry(t *testing.T) {
	f := stopDispatchFixture(t, applifecycle.Restart, applifecycle.BaselineRunning)
	f.runner.loseStopAck = true
	interrupted := errors.New("gateway no longer matches")
	n, err := f.adapter.dispatchStops(f.ctx, f.claim, time.Second, func() error {
		if f.runner.count("container stop") == 1 {
			return interrupted
		}
		return nil
	})
	if n != 0 || !errors.Is(err, interrupted) {
		t.Fatalf("interrupted receipt: n=%d error=%v", n, err)
	}
	requireStopHistory(t, f, 2, 0, 1)
	mustExec(t, f.db, "UPDATE jobs SET attempt=attempt+1 WHERE id=?", f.operation.JobID)
	job, err := f.jobs.Get(f.operation.JobID)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.dispatchStops(f.ctx, f.claim, time.Second, func() error { return nil }); n != 0 || err == nil {
		t.Fatal("expired worker retried stop")
	}
	// Recover the interrupted receipt, then lose gateway authority before
	// sending a command to the remaining sibling.
	n, err = f.adapter.dispatchStops(f.ctx, claim, time.Second, func() error {
		p, err := f.repo.ReadStopProgress(f.ctx, claim)
		if err != nil {
			return err
		}
		if len(p.Pending) == 1 {
			return interrupted
		}
		return nil
	})
	if n != 1 || !errors.Is(err, interrupted) {
		t.Fatalf("partial recovery: n=%d error=%v", n, err)
	}
	requireStopHistory(t, f, 2, 1, 1)
	if n, err := f.adapter.dispatchStops(f.ctx, claim, time.Second, func() error { return nil }); n != 1 || err != nil {
		t.Fatalf("resume: n=%d error=%v", n, err)
	}
	p, err := f.repo.ReadWorkerProgress(f.ctx, claim)
	if err != nil || p.Boundary != applifecycle.BoundaryStart || len(p.Missing) != 2 {
		t.Fatalf("restart crossed start boundary: %v", err)
	}
	if n, err := f.adapter.dispatchStops(f.ctx, claim, time.Second, func() error { return nil }); n != 0 || err == nil {
		t.Fatal("replayed completed stop roster")
	}
	requireStopHistory(t, f, 2, 2, 2)
}

func TestWorkerStopDispatchDrift(t *testing.T) {
	f := stopDispatchFixture(t, applifecycle.Stop, applifecycle.BaselineRunning)
	second := f.operation.Pins.Components[1].Name
	n, err := f.adapter.dispatchStops(f.ctx, f.claim, time.Second, func() error {
		f.runner.set(second, "exited")
		return nil
	})
	if n != 0 || err == nil {
		t.Fatal("command authorized after pending sibling stopped")
	}
	requireStopHistory(t, f, 2, 0, 0)
	n, err = f.adapter.dispatchStops(f.ctx, f.claim, time.Second, func() error {
		f.runner.set(second, "running")
		return nil
	})
	if n != 0 || err == nil {
		t.Fatal("unstable target received a receipt")
	}
	requireStopHistory(t, f, 2, 0, 0)
	n, err = f.adapter.dispatchStops(f.ctx, f.claim, time.Second, func() error {
		mustExec(t, f.db, "UPDATE jobs SET phase='cancelling' WHERE id=?", f.operation.JobID)
		return nil
	})
	if n != 0 || err == nil {
		t.Fatal("cancelled worker issued command")
	}
	requireStopHistory(t, f, 2, 0, 0)
}

func TestWorkerStopDispatchDormant(t *testing.T) {
	f := stopDispatchFixture(t, applifecycle.Stop, applifecycle.BaselineStopped)
	successful := func() error { return nil }
	f.runner.set(f.operation.Pins.Components[0].Name, "running")
	if n, err := f.adapter.dispatchStops(f.ctx, f.claim, time.Second, successful); n != 0 || err == nil {
		t.Fatal("running observation-only target accepted")
	}
	requireStopHistory(t, f, 2, 0, 0)
	f.setAll("exited")
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	if n, err := f.adapter.dispatchStops(ctx, f.claim, time.Second, func() error { cancel(); return nil }); n != 0 || err == nil {
		t.Fatal("cancelled receipt accepted")
	}
	requireStopHistory(t, f, 2, 0, 0)
	if n, err := f.adapter.dispatchStops(f.ctx, f.claim, time.Second, successful); n != 2 || err != nil {
		t.Fatalf("stopped observation: n=%d error=%v", n, err)
	}
	p, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || p.Boundary != applifecycle.BoundaryComplete {
		t.Fatalf("stop crossed completion boundary: %v", err)
	}
	requireStopHistory(t, f, 2, 2, 0)
}

func TestWorkerStopDispatchRequiresSelectedDomain(t *testing.T) {
	f := stopDispatchFixture(t, applifecycle.Stop, applifecycle.BaselineRunning)
	// Even the real domain behind this runtime has no installed rebind route.
	// A synthetic withdrawal receipt is insufficient.
	for _, domain := range []*generatedingress.GeneratedDomain{nil, {}, f.domain} {
		if n, err := f.adapter.DispatchStops(f.ctx, f.claim, domain, time.Second); n != 0 || err == nil {
			t.Fatal("missing route was accepted")
		}
	}
	if n, err := f.adapter.DispatchStops(context.Background(), f.claim, f.domain, time.Second); n != 0 || err == nil {
		t.Fatal("missing scope was accepted")
	}
	if n, err := f.adapter.DispatchStops(f.ctx, f.claim, f.domain, 31*time.Second); n != 0 || err == nil {
		t.Fatal("invalid grace was accepted")
	}
	requireStopHistory(t, f, 0, 0, 0)
}
