package generatedingress

import (
	"context"
	"database/sql"
	"reflect"
	"sync"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

// WithRetainedStopGateway holds the selected domain and both gateway locks for
// withdrawal and the stop roster. The synchronous worker must check before each
// command and receipt batch. No route projection or reusable permit escapes.
func (domain *GeneratedDomain) WithRetainedStopGateway(ctx context.Context, db *sql.DB,
	claim applifecycle.WorkerClaim, run func(recheck func() error) error,
) error {
	if ctx == nil || ctx.Err() != nil || db == nil || run == nil || domain == nil ||
		domain.construction == nil || domain.construction.domain != domain ||
		!validGeneratedDomainConstructionResult(domain.construction.reservation, domain.construction) ||
		!validGeneratedCandidateAuthority(domain.Candidates()) || domain.Candidates().stores.Database() != db {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	repo := applifecycle.New(db)
	// Prove the worker and matching effects lease before daemon inspection.
	if _, err := repo.ReadStopDeliveryProgress(ctx, claim); err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	m := domain.Gateway()
	leave, err := m.enterGeneratedDomainTypedMutation(ctx)
	if err != nil {
		return err
	}
	defer leave()
	driver := gatewayWithdrawalDriver{newGatewayWithdrawalObserver(m)}
	return driver.withStopGateway(ctx, repo, claim, run)
}

type gatewayStopReader interface {
	ReadStopProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
}

type gatewayStopJournal interface {
	gatewayWithdrawalJournal
	gatewayStopReader
	ReadStopDeliveryProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
}

func (d gatewayWithdrawalDriver) withStopGateway(ctx context.Context, repo gatewayStopJournal,
	claim applifecycle.WorkerClaim, run func(func() error) error,
) (result error) {
	m := d.manager
	if ctx == nil || m == nil || repo == nil || run == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	leave, err := deploymenteffects.EnterScope(ctx, m.options.WorkingDirectory)
	if err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	defer leave()
	unlock, err := m.lockGateway(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if unlock() != nil {
			m.gatewayRebindFailStopLatch().Store(true)
			result = gatewayCurrentPhysicalDriverError(ctx)
		}
	}()

	// Re-read under both gateway locks. Never infer a pending withdrawal
	// from failure to read a stop, or fall back to applying it after receipt.
	p, err := repo.ReadStopDeliveryProgress(ctx, claim)
	if err != nil || p.Operation.JobID != claim.JobID() || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	switch p.Boundary {
	case applifecycle.BoundaryWithdraw:
		if err := d.withdrawLocked(ctx, repo, claim); err != nil {
			return err
		}
	case applifecycle.BoundaryStop:
		// Recovery begins with fresh observation below.
	default:
		return gatewayCurrentPhysicalDriverError(ctx)
	}

	// Quiesce any in-flight check before unlocking and reject saved callbacks.
	var mu sync.Mutex
	closed := false
	defer func() {
		mu.Lock()
		if result == nil && (closed || ctx.Err() != nil) {
			result = gatewayCurrentPhysicalDriverError(ctx)
		}
		closed = true
		mu.Unlock()
	}()
	check := func() error {
		mu.Lock()
		defer mu.Unlock()
		if closed || ctx.Err() != nil {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
		err := d.checkStoppedGatewayLocked(ctx, repo, claim)
		if err != nil {
			closed = true
		}
		return err
	}
	if err := check(); err != nil {
		return err
	}
	return run(check)
}

// The first read identifies exactly the dormant target of the receipted
// withdrawal. The second must still describe the same physical projection
// and worker, even if another attempt has started during a slow probe.
func (d gatewayWithdrawalObserver) checkStoppedGatewayLocked(ctx context.Context, repo gatewayStopReader,
	claim applifecycle.WorkerClaim,
) error {
	first, err := d.stopSnapshotLocked(ctx, repo, claim)
	if err != nil || !d.matchesWithdrawal(ctx, first.target, first.state) {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	last, err := d.stopSnapshotLocked(ctx, repo, claim)
	if err != nil || !reflect.DeepEqual(first, last) || ctx.Err() != nil || d.manager.gatewayRebindAdmissionBlocked() {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return nil
}

type gatewayStopSnapshot struct {
	target   gatewayCurrentPhysicalTarget
	state    gatewayCurrentRouteStateV2
	progress applifecycle.WorkerProgress
}

func (d gatewayWithdrawalObserver) stopSnapshotLocked(ctx context.Context, repo gatewayStopReader,
	claim applifecycle.WorkerClaim,
) (gatewayStopSnapshot, error) {
	target, state, err := d.selectedWithdrawalLocked(ctx)
	if err != nil {
		return gatewayStopSnapshot{}, err
	}
	progress, err := repo.ReadStopProgress(ctx, claim)
	if err != nil || progress.Operation.JobID != claim.JobID() {
		return gatewayStopSnapshot{}, errGatewayWithdrawalPlan
	}
	intent, err := progress.StopWithdrawal()
	if err != nil || intent.WriterAttempt > claim.Attempt() ||
		state.Apps[progress.Operation.ApplicationID].Traffic != gatewayCurrentTrafficDormantV2 {
		return gatewayStopSnapshot{}, errGatewayWithdrawalPlan
	}
	// Running baselines must reconstruct the overwritten publication. An
	// observation-only baseline must still match its original stopped anchor.
	if intent.Request.Mode == applifecycle.EffectCommand {
		_, err = recoverRecordedWithdrawalV2(state, progress, intent)
	} else {
		_, err = proposeGatewayWithdrawalV2(state, progress, intent)
	}
	if err != nil {
		return gatewayStopSnapshot{}, errGatewayWithdrawalPlan
	}
	return gatewayStopSnapshot{target: target, state: state, progress: progress}, nil
}
