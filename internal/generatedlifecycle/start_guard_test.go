package generatedlifecycle

import (
	"errors"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
)

func newGuardedStart(t *testing.T, state string) (*retainedAdapterFixture, *StartSet, string) {
	t.Helper()
	f := newRetainedAdapterFixture(t, 1, applifecycle.Start, applifecycle.BaselineStopped)
	f.setAll(state)
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	if err := f.repo.RetainStartRoster(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	set, err := f.adapter.PrepareStarts(f.ctx, f.claim)
	if err != nil {
		t.Fatal(err)
	}
	return f, set, f.operation.Pins.Components[0].Name
}

func TestRetainedStartRefusesTargetThatBecameRunningAtCommand(t *testing.T) {
	f, set, name := newGuardedStart(t, "exited")
	// Start first inspects the roster. When StartRetained has just inspected
	// the stopped target, change it before the guard's last roster check.
	changed := false
	f.runner.armAfterNextObservation(func() {
		f.runner.afterObserve = func() {
			changed = true
			f.runner.components[f.operation.Pins.Components[0].ContainerID].status = "running"
		}
	})
	proof, err := f.adapter.Start(f.ctx, f.claim, set, name)
	if !changed || !errors.Is(err, ErrRetainedAuthority) || proof != (applifecycle.EffectProofV1{}) || f.runner.countStart(name) != 0 {
		t.Fatalf("changed=%t starts=%d proof=%t error=%v", changed, f.runner.countStart(name), proof != (applifecycle.EffectProofV1{}), err)
	}
	requireStartReceipts(t, f, 0)
	if err := f.adapter.ReleaseStarts(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err != nil || n != 1 || f.runner.countStart(name) != 0 {
		t.Fatalf("fresh reconciliation: count=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 1)
}

func TestRetainedStartRequiresCurrentDeployment(t *testing.T) {
	for _, stage := range []string{"before inspection", "in final guard", "after command", "already running"} {
		t.Run(stage, func(t *testing.T) {
			state := "exited"
			if stage == "already running" {
				state = "running"
			}
			f, set, name := newGuardedStart(t, state)
			changed := false
			loseHead := func() {
				changed = true
				mustExec(t, f.db, `DELETE FROM generated_runtime_active_heads WHERE app_id=?`, f.operation.ApplicationID)
			}
			wantStarts := 0
			before := len(f.runner.kinds())
			switch stage {
			case "before inspection":
				loseHead()
			case "in final guard":
				f.runner.armAfterNextObservation(func() {
					f.runner.afterObserve = func() { f.runner.afterObserve = loseHead }
				})
			case "after command":
				wantStarts = 1
				f.runner.armAfterStartObservation(loseHead)
			case "already running":
				f.runner.armAfterNextObservation(func() { f.runner.afterObserve = loseHead })
			}
			proof, err := f.adapter.Start(f.ctx, f.claim, set, name)
			if !changed || !errors.Is(err, ErrRetainedAuthority) || proof != (applifecycle.EffectProofV1{}) || f.runner.countStart(name) != wantStarts {
				t.Fatalf("changed=%t starts=%d proof=%t error=%v", changed, f.runner.countStart(name), proof != (applifecycle.EffectProofV1{}), err)
			}
			if stage == "before inspection" && len(f.runner.kinds()) != before {
				t.Fatal("stale deployment reached inspection")
			}
			requireStartReceipts(t, f, 0)
			if err := f.adapter.ReleaseStarts(f.ctx, set); err != nil {
				t.Fatal(err)
			}
			if f.runner.hasDestructive() {
				t.Fatal("drift caused destructive cleanup")
			}
		})
	}
}

func TestRetainedStartStableRunningTargetIsObservationOnly(t *testing.T) {
	f, set, name := newGuardedStart(t, "running")
	proof, err := f.adapter.Start(f.ctx, f.claim, set, name)
	if err != nil || proof.Outcome != applifecycle.OutcomeContainerRunning || proof.ComponentName != name || f.runner.countStart(name) != 0 {
		t.Fatalf("already running: starts=%d err=%v", f.runner.countStart(name), err)
	}
	observeAdapterProof(t, f, proof)
	if err := f.adapter.ReleaseStarts(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	requireStartReceipts(t, f, 1)
}

func TestRetainedStartRefusesChangedSiblingReceiptAfterCommand(t *testing.T) {
	f := newRetainedAdapterFixture(t, 2, applifecycle.Start, applifecycle.BaselineStopped)
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectObservationOnly, applifecycle.OutcomeRoutesAbsent)
	if err := f.repo.RetainStartRoster(f.ctx, f.claim); err != nil {
		t.Fatal(err)
	}
	first, second := f.operation.Pins.Components[0].Name, f.operation.Pins.Components[1].Name
	f.runner.set(first, "running")
	f.runner.set(second, "exited")
	set, err := f.adapter.PrepareStarts(f.ctx, f.claim)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := f.adapter.Start(f.ctx, f.claim, set, first)
	if err != nil {
		t.Fatal(err)
	}
	f.runner.armAfterStartObservation(func() { observeAdapterProof(t, f, sibling) })
	proof, err := f.adapter.Start(f.ctx, f.claim, set, second)
	if !errors.Is(err, ErrRetainedAuthority) || proof != (applifecycle.EffectProofV1{}) || f.runner.countStart(second) != 1 {
		t.Fatalf("changed sibling returned proof=%t starts=%d error=%v", proof != (applifecycle.EffectProofV1{}), f.runner.countStart(second), err)
	}
	requireStartReceipts(t, f, 1)
	if err := f.adapter.ReleaseStarts(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.ReconcileRunningStarts(f.ctx, f.claim); err != nil || n != 1 || f.runner.countStart(first) != 0 || f.runner.countStart(second) != 1 {
		t.Fatalf("fresh observation: receipts=%d err=%v", n, err)
	}
	requireStartReceipts(t, f, 2)
}

func TestRetainedStartPreparationRejectsForeignDatabaseBeforeInspection(t *testing.T) {
	f, set, _ := newGuardedStart(t, "exited")
	if err := f.adapter.ReleaseStarts(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	other := newStartRecovery(t, 1)
	// Supply the runtime's valid context but the other controller's database
	// and claim. A runtime-only check would let foreign pins reach Docker.
	mismatch, err := NewRetained(other.db, f.adapter.runtime)
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.runner.kinds())
	prepared, err := mismatch.PrepareStarts(f.ctx, other.claim)
	if !errors.Is(err, ErrRetainedAuthority) || prepared != nil || len(f.runner.kinds()) != before || len(other.runner.kinds()) != 0 {
		t.Fatalf("foreign database reached runtime: inspections=%d error=%v", len(f.runner.kinds())-before, err)
	}
	requireStartReceipts(t, other, 0)
}

func TestRetainedStartPreparationRefusesDeploymentLossDuringInspection(t *testing.T) {
	f := newStartRecovery(t, 1)
	f.setAll("exited")
	f.runner.armAfterNextObservation(func() {
		mustExec(t, f.db, `DELETE FROM generated_runtime_active_heads WHERE app_id=?`, f.operation.ApplicationID)
	})
	prepared, err := f.adapter.PrepareStarts(f.ctx, f.claim)
	if !errors.Is(err, ErrRetainedAuthority) || prepared != nil || f.runner.count("container inspect") != 1 {
		t.Fatalf("stale reservation returned=%t error=%v", prepared != nil, err)
	}
	requireStartReceipts(t, f, 0)
}
