package generatedlifecycle

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedingress"
)

func withdrawnStartup(t *testing.T, action applifecycle.Action, count int) *retainedAdapterFixture {
	t.Helper()
	anchor := stopDispatchAnchor()
	f := newRetainedAdapterFixtureWithRoute(t, count, action, applifecycle.BaselineStopped, anchor)
	f.setAll("exited")
	if p, err := f.repo.ReadStartDeliveryProgress(f.ctx, f.claim); err != nil || p.Boundary != applifecycle.BoundaryWithdraw {
		t.Fatalf("stopped admission: %v", err)
	}
	p, err := f.repo.RetainWithdrawal(f.ctx, f.claim, anchor)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := p.PendingWithdrawal()
	if err != nil || intent.Request.Mode != applifecycle.EffectObservationOnly {
		t.Fatalf("wanted absence observation: %v", err)
	}
	if err := f.repo.CommitWithdrawal(f.ctx, f.claim, applifecycle.WithdrawalObservation{Attempt: f.claim.Attempt(), IntentDigest: intent.RequestDigest, RouteDigest: strings.Repeat("e", 64)}); err != nil {
		t.Fatal(err)
	}
	return f
}

func requireDormantStartup(t *testing.T, f *retainedAdapterFixture) {
	t.Helper()
	p, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || p.Boundary != applifecycle.BoundaryPublish || len(p.Missing) != 1 || len(p.Pending) != 0 || p.CompletedWithdrawal == nil || p.Complete {
		t.Fatalf("unexpected publication progress: %v", err)
	}
	if _, err := f.repo.ReadStartDeliveryProgress(f.ctx, f.claim); err == nil {
		t.Fatal("publication accepted as startup")
	}
	requireHealthHistory(t, f, 1, 1)
	requireStartReceipts(t, f, len(f.operation.Pins.Components))
	if f.runner.hasDestructive() {
		t.Fatal("startup rebuilt or removed resources")
	}
	for _, pin := range f.operation.Pins.Components {
		if f.runner.countStart(pin.Name) != 1 {
			t.Fatalf("expected one start for %s", pin.Name)
		}
	}
}

func TestWorkerStartupRecoversInterruptedRestart(t *testing.T) {
	f := stopDispatchFixture(t, applifecycle.Restart, applifecycle.BaselineRunning)
	if _, err := f.repo.ReadStartDeliveryProgress(f.ctx, f.claim); err == nil {
		t.Fatal("skipped required stops")
	}
	if n, err := f.adapter.dispatchStops(f.ctx, f.claim, time.Second, testGatewayCheck); err != nil || n != 2 {
		t.Fatalf("stops=%d err=%v", n, err)
	}
	interrupted := errors.New("lost gateway")
	n, err := f.adapter.dispatchStartup(f.ctx, f.claim, func() error {
		if f.runner.count("container start") == 1 {
			return interrupted
		}
		return nil
	})
	if n != 0 || !errors.Is(err, interrupted) {
		t.Fatalf("receipt on changed gateway: %d %v", n, err)
	}
	requireStartReceipts(t, f, 0)
	stale := f.claim
	mustExec(t, f.db, "UPDATE jobs SET attempt=attempt+1 WHERE id=?", f.operation.JobID)
	job, err := f.jobs.Get(f.operation.JobID)
	if err != nil {
		t.Fatal(err)
	}
	f.claim, err = applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	calls := len(f.runner.kinds())
	if _, err := f.adapter.dispatchStartup(f.ctx, stale, testGatewayCheck); err == nil || len(f.runner.kinds()) != calls {
		t.Fatal("stale worker recovered capacity")
	}
	if n, err := f.adapter.dispatchStartup(f.ctx, f.claim, testGatewayCheck); err != nil || n != 2 {
		t.Fatalf("recovered=%d err=%v", n, err)
	}
	requireDormantStartup(t, f)
}

func TestWorkerStartupRefusesGatewayDrift(t *testing.T) {
	f := withdrawnStartup(t, applifecycle.Start, 2)
	checks := 0
	n, err := f.adapter.dispatchStartup(f.ctx, f.claim, func() error {
		checks++
		// The last command guard precedes a fresh complete census.
		if checks == 2 {
			f.runner.set(f.operation.Pins.Components[1].Name, "running")
		}
		return nil
	})
	if err == nil || n != 0 || checks != 2 || f.runner.count("container start") != 0 {
		t.Fatalf("sibling drift authorized a command: %d %v", n, err)
	}
	requireStartReceipts(t, f, 0)
	f.setAll("exited")
	// Invalidate health after its wait, inside the final gateway check.
	pendingChecks := 0
	n, err = f.adapter.dispatchStartup(f.ctx, f.claim, func() error {
		p, err := f.repo.ReadStartDeliveryProgress(f.ctx, f.claim)
		if err != nil {
			return err
		}
		if _, err := p.StartWithdrawal(); err != nil {
			return err
		}
		if p.Boundary == applifecycle.BoundaryHealth && len(p.Pending) == 1 {
			pendingChecks++
			if pendingChecks == 2 {
				f.runner.unhealthy = f.operation.Pins.Components[0].Name
			}
		}
		return nil
	})
	if n != 2 || err == nil || pendingChecks != 2 {
		t.Fatalf("health during drift: n=%d checks=%d err=%v", n, pendingChecks, err)
	}
	requireHealthHistory(t, f, 1, 0)
	f.runner.unhealthy = ""
	if n, err := f.adapter.dispatchStartup(f.ctx, f.claim, testGatewayCheck); err != nil || n != 0 {
		t.Fatalf("health retry: %d %v", n, err)
	}
	requireDormantStartup(t, f)
}

func TestWorkerStartupFinalReleaseRecovery(t *testing.T) {
	f := withdrawnStartup(t, applifecycle.Restart, 1)
	f.runner.armAfterStartObservation(func() {
		f.runner.afterObserve = func() { f.runner.components[f.operation.Pins.Components[0].ContainerID].status = "restarting" }
	})
	if n, err := f.adapter.dispatchStartup(f.ctx, f.claim, testGatewayCheck); n != 1 || err == nil {
		t.Fatalf("expected interrupted release: %d %v", n, err)
	}
	requireHealthHistory(t, f, 0, 0)
	if n, err := f.adapter.dispatchStartup(f.ctx, f.claim, testGatewayCheck); n != 0 || err == nil {
		t.Fatal("accepted unresolved release")
	}
	requireHealthHistory(t, f, 0, 0)
	f.setAll("running")
	if n, err := f.adapter.dispatchStartup(f.ctx, f.claim, testGatewayCheck); n != 0 || err != nil {
		t.Fatalf("recovered final charge: %d %v", n, err)
	}
	requireDormantStartup(t, f)
}

func TestWorkerStartupRejectsWrongPath(t *testing.T) {
	for _, action := range []applifecycle.Action{applifecycle.Start, applifecycle.Restart, applifecycle.Stop} {
		t.Run(string(action), func(t *testing.T) {
			f := newRetainedAdapterFixtureWithRoute(t, 1, action, applifecycle.BaselineRunning, stopDispatchAnchor())
			if _, err := f.repo.ReadStartDeliveryProgress(f.ctx, f.claim); err == nil {
				t.Fatal("accepted wrong baseline or phase")
			}
			for _, domain := range []*generatedingress.GeneratedDomain{nil, {}, f.domain} {
				if n, err := f.adapter.DispatchStartsAndHealth(f.ctx, f.claim, domain); n != 0 || err == nil {
					t.Fatal("worker admitted")
				}
			}
			if len(f.runner.kinds()) != 0 {
				t.Fatal("inspected before authority")
			}
		})
	}
}
