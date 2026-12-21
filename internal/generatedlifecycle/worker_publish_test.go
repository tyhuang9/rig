package generatedlifecycle

import (
	"strings"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedingress"
)

func TestWorkerPublicationAuthority(t *testing.T) {
	f := stopDispatchFixture(t, applifecycle.Restart, applifecycle.BaselineRunning)
	repo, ctx, claim := f.repo, f.ctx, f.claim
	check := func() error { return f.adapter.checkPublicationHealth(ctx, claim) }
	if check() == nil {
		t.Fatal("allowed publication before stops and health")
	}
	if n, err := f.adapter.dispatchStops(ctx, claim, time.Second, testGatewayCheck); err != nil || n != 2 {
		t.Fatalf("stops %d: %v", n, err)
	}
	if n, err := f.adapter.dispatchStartup(ctx, claim, testGatewayCheck); err != nil || n != 2 {
		t.Fatalf("starts %d: %v", n, err)
	}
	requireDormantStartup(t, f)
	if err := check(); err != nil {
		t.Fatal(err)
	}
	calls := len(f.runner.kinds())
	if f.adapter.DispatchPublication(ctx, claim, &generatedingress.GeneratedDomain{}) == nil || len(f.runner.kinds()) != calls {
		t.Fatal("unrelated gateway reached runtime")
	}
	anchor := f.operation.Pins.Route
	other := anchor
	other.TargetRecordDigest = strings.Repeat("9", 64)
	if _, err := repo.RetainPublication(ctx, claim, other); err == nil {
		t.Fatal("changed anchor retained")
	}
	requireDormantStartup(t, f)
	p, err := repo.RetainPublication(ctx, claim, anchor)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := p.PendingPublication()
	if err != nil || intent.Request.Mode != applifecycle.EffectCommand {
		t.Fatalf("publish intent: %v", err)
	}
	if _, err := p.StartWithdrawal(); err == nil {
		t.Fatal("publish reused startup permit")
	}
	if _, err := p.PublicationWithdrawal(); err != nil {
		t.Fatal(err)
	}
	f.runner.unhealthy = f.operation.Pins.Components[1].Name
	if check() == nil {
		t.Fatal("historical receipt accepted an unhealthy sibling")
	}
	f.runner.unhealthy = ""
	f.setAll("exited")
	if check() == nil {
		t.Fatal("exited roster accepted")
	}
	f.setAll("running")
	if err := check(); err != nil {
		t.Fatal(err)
	}
	obs := applifecycle.PublicationObservation{Attempt: claim.Attempt(), IntentDigest: intent.RequestDigest, RouteDigest: strings.Repeat("a", 64)}
	wrong := obs
	wrong.Attempt++
	if repo.CommitPublication(ctx, claim, wrong) == nil {
		t.Fatal("wrong attempt")
	}
	wrong = obs
	wrong.IntentDigest = strings.Repeat("b", 64)
	if repo.CommitPublication(ctx, claim, wrong) == nil {
		t.Fatal("wrong intent")
	}
	wrong = obs
	wrong.RouteDigest = ""
	if repo.CommitPublication(ctx, claim, wrong) == nil {
		t.Fatal("empty route")
	}
	mustExec(t, f.db, "UPDATE jobs SET attempt=attempt+1 WHERE id=?", f.operation.JobID)
	if repo.CommitPublication(ctx, claim, obs) == nil || check() == nil {
		t.Fatal("superseded worker")
	}
	job, err := f.jobs.Get(f.operation.JobID)
	if err != nil {
		t.Fatal(err)
	}
	claim, err = applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	p, err = repo.RetainPublication(ctx, claim, anchor)
	if err != nil || len(p.Pending) != 1 || p.Pending[0] != intent || check() != nil {
		t.Fatalf("lost pending publication: %v", err)
	}
	obs.Attempt = claim.Attempt()
	if err := repo.CommitPublication(ctx, claim, obs); err != nil {
		t.Fatal(err)
	}
	if repo.CommitPublication(ctx, claim, obs) == nil || check() == nil {
		t.Fatal("reused publication")
	}
	next, err := repo.ReadWorkerProgress(ctx, claim)
	if err != nil || next.Boundary != applifecycle.BoundaryComplete || next.Complete || len(next.Missing) != 1 || len(next.Pending) != 0 {
		t.Fatalf("advanced past unstarted completion: %v", err)
	}
}
