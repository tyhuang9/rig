package generatedingress

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

func TestGatewayCurrentLifecycleStopHandoffLock(t *testing.T) {
	f, ctx, state, _, id := withdrawalGatewayFixture(t)
	m := f.manager
	m.gatewayRebindFailStop = &atomic.Bool{}
	progress := gatewayWithdrawalProgress(t, state, id, applifecycle.Restart)
	journal := &withdrawalRecordingJournal{gatewayWithdrawalTestRepository: &gatewayWithdrawalTestRepository{progress: progress}}
	claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: progress.Operation.JobID, Attempt: 1, Status: string(jobs.Running)})
	if err != nil {
		t.Fatal(err)
	}
	observer, runner := withdrawalTestObserver(t, f, gatewayCurrentPhysicalRuntimeTestTarget(t, f), state)
	driver := gatewayWithdrawalDriver{observer}
	acquire := managerAcquireGatewayOSLock
	defer func() { managerAcquireGatewayOSLock = acquire }()
	acquired, released := 0, 0
	managerAcquireGatewayOSLock = func(ctx context.Context, store *stateStore) (func() error, error) {
		unlock, err := acquire(ctx, store)
		if err != nil {
			return nil, err
		}
		acquired++
		return func() error {
			released++
			if err := unlock(); err != nil {
				t.Error(err)
				return err
			}
			return errors.New("lost gateway unlock acknowledgement")
		}, nil
	}
	requireLocked := func() {
		t.Helper()
		if acquired != 1 || released != 0 {
			t.Fatalf("acquisitions=%d releases=%d", acquired, released)
		}
		if m.mu.TryLock() {
			m.mu.Unlock()
			t.Fatal("manager lock released during handoff")
		}
	}
	effects := 0
	m.runner = &withdrawalExecutor{gatewayCurrentPhysicalExecutor: runner, t: t, after: func(int) {
		requireLocked()
		effects++
	}}
	calls := 0
	run := func(check func() error) error {
		requireLocked()
		if len(journal.observations) != 1 || effects != 5 {
			t.Fatal("stop reached before exact withdrawal receipt")
		}
		if err := check(); err != nil {
			return err
		}
		requireLocked()
		calls++
		return nil
	}
	if err := driver.withStopGateway(ctx, journal, claim, run); err == nil || calls != 1 || released != 1 || !m.gatewayRebindAdmissionBlocked() {
		t.Fatalf("uncertain unlock: error=%v callbacks=%d releases=%d", err, calls, released)
	}
	if !m.mu.TryLock() {
		t.Fatal("manager lock leaked after failed release")
	}
	m.mu.Unlock()
	before := len(runner.requests)
	if err := driver.withStopGateway(ctx, journal, claim, run); err == nil || calls != 1 || acquired != 1 || len(runner.requests) != before {
		t.Fatal("admission continued after uncertain unlock")
	}
}
