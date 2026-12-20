//go:build linux || windows

package generatedingress

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/controllerowner"
	"github.com/hostd/hostd/internal/database"
	"github.com/hostd/hostd/internal/jobs"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

// Reopen the exact seeded controller under its owner lease. The generated
// deployment and protected upgrade are real fixture records. Only the
// container runner is simulated. No Docker command is allowed during planning.
func TestGatewayCurrentLifecycleWithdrawalSQLiteRecovery(t *testing.T) {
	f := newGatewayRebindNonterminalPredecessorFixture(t)
	f.seeded.complete(t)
	pins := generatedRoutePredecessorLifecyclePins(t, f.seeded.owner, f.seeded.head)
	appID, actorID := f.migration.guarded.appID, f.migration.guarded.actorID
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	m := f.manager
	ctx := context.Background()
	lease, err := controllerowner.Acquire(ctx, m.options.WorkingDirectory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lease.Close(); err != nil {
			t.Error(err)
		}
	}()
	db, err := database.OpenForGeneratedDomain(ctx, m.options.DataRoot, lease)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo, access, service := applifecycle.New(db), appaccess.New(db), jobs.New(db)
	m.options.RebindCurrentStateRepository = access
	m.options.RebindFenceCheck = access.CheckGatewayRebindFence
	scope, release, err := deploymenteffects.AcquireScoped(ctx, m.options.WorkingDirectory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	}()
	ctx = deploymenteffects.WithScope(ctx, scope)
	unlock, err := m.lockGateway(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unlock(); err != nil {
			t.Error(err)
		}
	}()
	selected, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
	if err != nil || selected.Legacy == nil || selected.V2 != nil {
		t.Fatalf("expected a legacy upgrade: %v", err)
	}
	authority, err := readGatewayCurrentV2PromotionAuthority(ctx,
		gatewayCurrentV2SQLitePromotionRepository{access: access, lifecycle: repo}, *selected.Legacy)
	if err != nil {
		t.Fatal(err)
	}
	state, err := gatewayCurrentV2BaselineFor(*selected.Legacy, authority)
	if err != nil {
		t.Fatal(err)
	}
	gatewayCurrentInstallV2TestState(t, m.options.DataRoot, state)
	commands := len(f.runner.commands)
	pins.Route, err = m.readGatewayLifecycleRouteAnchorLocked(ctx, appID, pins)
	if err != nil {
		t.Fatal(err)
	}
	request := applifecycle.LifecycleRequest{
		ApplicationID: appID, ActorID: actorID, Action: applifecycle.Restart,
		IdempotencyKey: "withdraw-upgrade-retry",
	}
	accepted, err := repo.Accept(ctx, service, request, pins)
	if err != nil || !accepted.Created {
		t.Fatalf("accept withdrawal: %v", err)
	}
	jobID := accepted.Operation.JobID
	advance := func() applifecycle.WorkerClaim {
		t.Helper()
		if _, err := db.Exec("UPDATE jobs SET status='running',phase='running',attempt=attempt+1 WHERE id=?", jobID); err != nil {
			t.Fatal(err)
		}
		job, err := service.Get(jobID)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := applifecycle.WorkerClaimFor(job)
		if err != nil {
			t.Fatal(err)
		}
		return claim
	}
	first := advance()
	plan, err := m.prepareGatewayWithdrawalLocked(ctx, repo, first)
	if err != nil || !reflect.DeepEqual(plan.Before, state) || plan.Effective.Apps[appID].Traffic != gatewayCurrentTrafficDormantV2 {
		t.Fatalf("prepare real operation: %v", err)
	}
	// Lose all database handles before the original attempt can acknowledge
	// its proposal. Recovery must use only the persisted intent and route.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = database.OpenForGeneratedDomain(ctx, m.options.DataRoot, lease)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo, access, service = applifecycle.New(db), appaccess.New(db), jobs.New(db)
	m.options.RebindCurrentStateRepository = access
	m.options.RebindFenceCheck = access.CheckGatewayRebindFence
	second := advance()
	if _, err := m.prepareGatewayWithdrawalLocked(ctx, repo, first); !errors.Is(err, errGatewayWithdrawalPlan) {
		t.Fatalf("stale attempt error: %v", err)
	}
	replayed, err := m.prepareGatewayWithdrawalLocked(ctx, repo, second)
	if err != nil || !reflect.DeepEqual(replayed, plan) || replayed.Intent.WriterAttempt != first.Attempt() {
		t.Fatalf("second attempt failed to recover original proposal: %v", err)
	}
	driver := gatewayWithdrawalDriver{newGatewayWithdrawalObserver(m)}
	if driver.applyLocked(ctx, repo, second, replayed) == nil {
		t.Fatal("native upgrade accepted by rebind withdrawal driver")
	}
	after, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
	if err != nil || after.V2 == nil || !reflect.DeepEqual(after.V2.State, state) || len(f.runner.commands) != commands {
		t.Fatalf("protected baseline or container command count changed: %v", err)
	}
	var intents, receipts int
	if err := db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM application_lifecycle_effect_intents WHERE job_id=?),
		(SELECT COUNT(*) FROM application_lifecycle_effect_receipts WHERE job_id=?)`, jobID, jobID).Scan(&intents, &receipts); err != nil ||
		intents != 1 || receipts != 0 {
		t.Fatalf("unexpected journal after retry: intents=%d receipts=%d error=%v", intents, receipts, err)
	}
}
