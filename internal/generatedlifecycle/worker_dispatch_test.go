package generatedlifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedruntime"
)

func newStartDispatch(t *testing.T, count int) *retainedAdapterFixture {
	t.Helper()
	f := newRetainedAdapterFixture(t, count, applifecycle.Start, applifecycle.BaselineStopped)
	f.setAll("exited")
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	return f
}

func requireDispatch(t *testing.T, f *retainedAdapterFixture, n, starts int) {
	t.Helper()
	if got, err := f.adapter.DispatchStarts(f.ctx, f.claim); got != n || err != nil {
		t.Fatalf("committed=%d want=%d error=%v", got, n, err)
	}
	requireStartReceipts(t, f, len(f.operation.Pins.Components))
	after, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || after.Boundary != applifecycle.BoundaryHealth || len(after.Missing) != 1 || after.Complete {
		t.Fatalf("expected unstarted health: %v", err)
	}
	calls := f.runner.kinds()
	if got, err := f.adapter.DispatchStarts(f.ctx, f.claim); got != 0 || err == nil || len(f.runner.kinds()) != len(calls) {
		t.Fatal("completed starts were delivered again")
	}
	for _, kind := range calls {
		if kind != "container inspect" && kind != "network inspect" && kind != "container start" {
			t.Fatalf("unexpected command %s", kind)
		}
	}
	if f.runner.count("container start") != starts || f.runner.countStart("api") > 1 || f.runner.countStart("web") > 1 {
		t.Fatalf("unexpected start inventory: %v", calls)
	}
}

func TestWorkerDispatchStartAndRestart(t *testing.T) {
	t.Run("single stopped", func(t *testing.T) {
		requireDispatch(t, newStartDispatch(t, 1), 1, 1)
	})
	t.Run("two running", func(t *testing.T) {
		f := newStartDispatch(t, 2)
		f.setAll("running")
		requireDispatch(t, f, 2, 0)
	})
	t.Run("restart requires all stops", func(t *testing.T) {
		f := newRetainedAdapterFixture(t, 2, applifecycle.Restart, applifecycle.BaselineRunning)
		f.setAll("exited")
		writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectCommand, applifecycle.OutcomeRoutesAbsent)
		writeAdapterEffect(t, f, applifecycle.BoundaryStop, "api", applifecycle.EffectCommand, applifecycle.OutcomeContainerStopped)
		if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil {
			t.Fatal("start preceded final stop")
		}
		requireStartIntentCount(t, f, 0)
		writeAdapterEffect(t, f, applifecycle.BoundaryStop, "web", applifecycle.EffectCommand, applifecycle.OutcomeContainerStopped)
		requireDispatch(t, f, 2, 2)
	})
}

func TestWorkerDispatchRunningReceiptPrecedesStoppedCommand(t *testing.T) {
	f := newStartDispatch(t, 2)
	f.runner.set("web", "running")
	mustExec(t, f.db, `CREATE TEMP TRIGGER refuse_running AFTER INSERT ON application_lifecycle_effect_receipts
		WHEN NEW.boundary='start' AND NEW.component_name='web' BEGIN SELECT RAISE(ABORT,'receipt failure'); END`)
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || f.runner.count("container start") != 0 {
		t.Fatal("command preceded durable running observation")
	}
	requireStartReceipts(t, f, 0)
	mustExec(t, f.db, `DROP TRIGGER refuse_running`)
	requireDispatch(t, f, 2, 1)
}

func TestWorkerDispatchUncertainAttemptSurvivesAdapterAndClaim(t *testing.T) {
	f := newStartDispatch(t, 2)
	f.runner.uncertainStart = "api"
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || f.runner.countStart("api") != 1 {
		t.Fatalf("lost acknowledgement: n=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 0)
	calls := len(f.runner.kinds())
	if err := f.adapter.runtime.WithRetainedStartDispatch(f.ctx, "foreign", func() (generatedruntime.RetainedReservation, error) {
		t.Fatal("foreign operation entered while a charge was pending")
		return nil, nil
	}); err == nil || len(f.runner.kinds()) != calls {
		t.Fatal("foreign operation inspected or released a pending reservation")
	}
	mustExec(t, f.db, `UPDATE jobs SET attempt=attempt+1 WHERE id=?`, f.operation.JobID)
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || len(f.runner.kinds()) != calls {
		t.Fatal("stale claim reached accounting recovery")
	}
	job, err := f.jobs.Get(f.operation.JobID)
	if err != nil {
		t.Fatal(err)
	}
	f.claim, err = applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	f.adapter, err = NewRetained(f.db, f.adapter.runtime)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"restarting", "exited"} {
		f.runner.set("api", state)
		if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || f.runner.count("container start") != 1 {
			t.Fatalf("unresolved %s permitted another start", state)
		}
		requireStartReceipts(t, f, 0)
	}
	f.runner.set("api", "running")
	requireDispatch(t, f, 2, 2)
}

func TestWorkerDispatchPartialCommitAndRecovery(t *testing.T) {
	f := newStartDispatch(t, 2)
	mustExec(t, f.db, `CREATE TEMP TRIGGER refuse_second AFTER INSERT ON application_lifecycle_effect_receipts
		WHEN NEW.boundary='start' AND NEW.component_name='web' BEGIN SELECT RAISE(ABORT,'receipt failure'); END`)
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 1 || err == nil || f.runner.count("container start") != 2 {
		t.Fatalf("second receipt fault: n=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 1)
	mustExec(t, f.db, `DROP TRIGGER refuse_second`)
	f.runner.set("api", "exited")
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || f.runner.count("container start") != 2 {
		t.Fatal("receipted target drift was repaired or ignored")
	}
	f.runner.set("api", "running")
	requireDispatch(t, f, 1, 2)
}

func TestWorkerDispatchExcludesConcurrentDelivery(t *testing.T) {
	f := newStartDispatch(t, 1)
	entered, resume := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	defer cancel()
	f.runner.armAfterStartObservation(func() {
		close(entered)
		select {
		case <-resume:
		case <-ctx.Done():
		}
	})
	done := make(chan bool, 1)
	go func() {
		n, err := f.adapter.DispatchStarts(ctx, f.claim)
		done <- n == 1 && err == nil
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("start observation did not begin")
	}
	n, err := f.adapter.DispatchStarts(ctx, f.claim)
	close(resume)
	if !<-done || n != 0 || err == nil || ctx.Err() != nil || f.runner.countStart("api") != 1 {
		t.Fatal("concurrent delivery raced or waited for an in-flight start")
	}
	requireStartReceipts(t, f, 1)
}

func TestWorkerDispatchRechecksRosterAfterCommand(t *testing.T) {
	f := newStartDispatch(t, 2)
	f.runner.armAfterStartObservation(func() {
		f.runner.components[f.operation.Pins.Components[1].ContainerID].status = "restarting"
	})
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || f.runner.count("container start") != 1 {
		t.Fatalf("unknown sibling after command: committed=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 0)
	f.runner.set("web", "exited")
	requireDispatch(t, f, 2, 2)
}

func TestWorkerDispatchCancellationAfterCommand(t *testing.T) {
	f := newStartDispatch(t, 2)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.runner.armAfterStartObservation(cancel)
	if n, err := f.adapter.DispatchStarts(ctx, f.claim); n != 0 || err == nil || f.runner.count("container start") != 1 {
		t.Fatalf("cancelled after command: n=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 0)
	requireDispatch(t, f, 2, 2)
}

func TestWorkerDispatchRequiresMatchingScopeBeforeIntents(t *testing.T) {
	f, other := newStartDispatch(t, 1), newStartDispatch(t, 1)
	mismatch, err := NewRetained(f.db, other.adapter.runtime)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := mismatch.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil {
		t.Fatal("foreign engine admitted")
	}
	for _, ctx := range []context.Context{context.Background(), other.ctx} {
		if n, err := f.adapter.DispatchStarts(ctx, f.claim); n != 0 || err == nil {
			t.Fatal("foreign or missing scope admitted")
		}
	}
	requireStartIntentCount(t, f, 0)
	requireStartIntentCount(t, other, 0)
}

func TestWorkerDispatchAggregateCapacity(t *testing.T) {
	f := newStartDispatch(t, 2)
	// The original deployment holds two of 16 memory shares. Leave just
	// one available. The first command must wait for both shares.
	for range 6 {
		pair, err := f.domain.Candidates().ReserveRetainedCapacity(f.ctx, "other", 2)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := f.domain.Candidates().ReleaseRetainedCapacity("other", pair); err != nil {
				t.Error(err)
			}
		}()
	}
	last, err := f.domain.Candidates().ReserveRetainedCapacity(f.ctx, "other", 1)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || !generatedruntime.IsCode(err, generatedruntime.DiagnosticInsufficientReplacementSpace) || f.runner.count("container start") != 0 {
		t.Fatalf("expected refusal for partial capacity: n=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 0)
	if err := f.domain.Candidates().ReleaseRetainedCapacity("other", last); err != nil {
		t.Fatal(err)
	}
	f.runner.uncertainStart = "api"
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || f.runner.countStart("api") != 1 {
		t.Fatalf("uncertain start: n=%d err=%v", n, err)
	}
	if _, err := f.domain.Candidates().ReserveRetainedCapacity(f.ctx, "other", 1); err == nil {
		t.Fatal("uncertain start did not hold the full charge")
	}
	f.runner.set("api", "running")
	requireDispatch(t, f, 2, 2)
	both, err := f.domain.Candidates().ReserveRetainedCapacity(f.ctx, "other", 2)
	if err != nil {
		t.Fatalf("capacity leaked after accounting recovery: %v", err)
	}
	if err := f.domain.Candidates().ReleaseRetainedCapacity("other", both); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerDispatchReleaseFaultAfterReceipt(t *testing.T) {
	f := newStartDispatch(t, 1)
	// Lose visibility only during the release inspection, after both the
	// command observation and the confirmation census succeeded.
	f.runner.armAfterStartObservation(func() {
		f.runner.afterObserve = func() {
			f.runner.components[f.operation.Pins.Components[0].ContainerID].status = "restarting"
		}
	})
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 1 || err == nil {
		t.Fatalf("committed receipt and failed release: n=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 1)
	f.setAll("running")
	calls := len(f.runner.kinds())
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || len(f.runner.kinds()) == calls {
		t.Fatal("redelivery should recover accounting only and refuse completed starts")
	}
	calls = len(f.runner.kinds())
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 0 || err == nil || len(f.runner.kinds()) != calls || f.runner.countStart("api") != 1 {
		t.Fatal("completed start retained accounting or repeated a command")
	}
}
