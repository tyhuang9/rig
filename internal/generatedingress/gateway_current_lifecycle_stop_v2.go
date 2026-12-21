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
	return domain.withRetainedGateway(ctx, db, claim, applifecycle.BoundaryStop, run)
}

// WithRetainedStartGateway holds the same exclusion through startup and health.
// A stopped baseline may first record absence. A running restart must have
// finished its stops. Neither path may publish or restore traffic here.
func (domain *GeneratedDomain) WithRetainedStartGateway(ctx context.Context, db *sql.DB,
	claim applifecycle.WorkerClaim, run func(recheck func() error) error,
) error {
	return domain.withRetainedGateway(ctx, db, claim, applifecycle.BoundaryStart, run)
}

func (domain *GeneratedDomain) withRetainedGateway(ctx context.Context, db *sql.DB,
	claim applifecycle.WorkerClaim, phase applifecycle.Boundary, run func(func() error) error,
) error {
	if !domain.validRetainedGateway(ctx, db) || run == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	repo := applifecycle.New(db)
	var delivery dormantDelivery
	switch phase {
	case applifecycle.BoundaryStop:
		delivery = stopDelivery(repo)
	case applifecycle.BoundaryStart:
		delivery = startDelivery(repo)
	default:
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	// Prove the worker and matching effects lease before daemon inspection.
	if _, err := delivery.read(ctx, claim); err != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	m := domain.Gateway()
	leave, err := m.enterGeneratedDomainTypedMutation(ctx)
	if err != nil {
		return err
	}
	defer leave()
	driver := gatewayWithdrawalDriver{newGatewayWithdrawalObserver(m)}
	return driver.withDormantGateway(ctx, delivery, claim, run)
}

func (domain *GeneratedDomain) validRetainedGateway(ctx context.Context, db *sql.DB) bool {
	return ctx != nil && ctx.Err() == nil && db != nil && domain != nil &&
		domain.construction != nil && domain.construction.domain == domain &&
		validGeneratedDomainConstructionResult(domain.construction.reservation, domain.construction) &&
		validGeneratedCandidateAuthority(domain.Candidates()) && domain.Candidates().stores.Database() == db
}

type gatewayStopJournal interface {
	gatewayWithdrawalJournal
	ReadStopProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
	ReadStopDeliveryProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
}

type gatewayStartJournal interface {
	gatewayWithdrawalJournal
	ReadStartDeliveryProgress(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)
}

type deliveryReader func(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error)

type dormantDelivery struct {
	gatewayWithdrawalJournal
	read, observe deliveryReader
	withdrawal    func(applifecycle.WorkerProgress) (applifecycle.Intent, error)
}

func stopDelivery(repo gatewayStopJournal) dormantDelivery {
	return dormantDelivery{repo, repo.ReadStopDeliveryProgress, repo.ReadStopProgress, applifecycle.WorkerProgress.StopWithdrawal}
}

func startDelivery(repo gatewayStartJournal) dormantDelivery {
	return dormantDelivery{repo, repo.ReadStartDeliveryProgress, repo.ReadStartDeliveryProgress, applifecycle.WorkerProgress.StartWithdrawal}
}

func (d gatewayWithdrawalDriver) withDormantGateway(ctx context.Context, repo dormantDelivery,
	claim applifecycle.WorkerClaim, run func(func() error) error,
) (result error) {
	if repo.gatewayWithdrawalJournal == nil || run == nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return d.withLifecycleLocks(ctx, claim, func() error {
		return d.dormantGatewayLocked(ctx, repo, claim, run)
	})
}

func (d gatewayWithdrawalDriver) withLifecycleLocks(ctx context.Context, claim applifecycle.WorkerClaim, run func() error) (result error) {
	m := d.manager
	if ctx == nil || m == nil || run == nil || claim.JobID() == "" || claim.Attempt() < 1 {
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

	return run()
}

func (d gatewayWithdrawalDriver) dormantGatewayLocked(ctx context.Context, repo dormantDelivery,
	claim applifecycle.WorkerClaim, run func(func() error) error,
) error {
	m := d.manager
	// Re-read under both gateway locks. Never infer a pending withdrawal
	// from failure to read progress, or fall back to applying it after receipt.
	p, err := repo.read(ctx, claim)
	if err != nil || p.Operation.JobID != claim.JobID() || ctx.Err() != nil || m.gatewayRebindAdmissionBlocked() {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	switch p.Boundary {
	case applifecycle.BoundaryWithdraw:
		if err := d.withdrawLocked(ctx, repo, claim); err != nil {
			return err
		}
	default:
		if _, err := repo.withdrawal(p); err != nil {
			return gatewayCurrentPhysicalDriverError(ctx)
		}
	}

	return runWithGatewayRecheck(ctx, run, func() error {
		return d.checkDormantGatewayLocked(ctx, repo, claim)
	})
}

func runWithGatewayRecheck(ctx context.Context, run func(func() error) error, probe func() error) (result error) {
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
		err := probe()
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
func (d gatewayWithdrawalObserver) checkDormantGatewayLocked(ctx context.Context, repo dormantDelivery,
	claim applifecycle.WorkerClaim,
) error {
	first, err := d.dormantSnapshotLocked(ctx, repo, claim)
	if err != nil || !d.matchesWithdrawal(ctx, first.target, first.state) {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	last, err := d.dormantSnapshotLocked(ctx, repo, claim)
	if err != nil || !reflect.DeepEqual(first, last) || ctx.Err() != nil || d.manager.gatewayRebindAdmissionBlocked() {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	return nil
}

type dormantSnapshot struct {
	target   gatewayCurrentPhysicalTarget
	state    gatewayCurrentRouteStateV2
	progress applifecycle.WorkerProgress
}

func (d gatewayWithdrawalObserver) dormantSnapshotLocked(ctx context.Context, repo dormantDelivery,
	claim applifecycle.WorkerClaim,
) (dormantSnapshot, error) {
	target, state, err := d.selectedWithdrawalLocked(ctx)
	if err != nil {
		return dormantSnapshot{}, err
	}
	progress, err := repo.observe(ctx, claim)
	if err != nil || progress.Operation.JobID != claim.JobID() {
		return dormantSnapshot{}, errGatewayWithdrawalPlan
	}
	intent, err := repo.withdrawal(progress)
	if err != nil || intent.WriterAttempt > claim.Attempt() ||
		state.Apps[progress.Operation.ApplicationID].Traffic != gatewayCurrentTrafficDormantV2 {
		return dormantSnapshot{}, errGatewayWithdrawalPlan
	}
	// Running baselines must reconstruct the overwritten publication. An
	// observation-only baseline must still match its original stopped anchor.
	if intent.Request.Mode == applifecycle.EffectCommand {
		_, err = recoverRecordedWithdrawalV2(state, progress, intent)
	} else {
		_, err = proposeGatewayWithdrawalV2(state, progress, intent)
	}
	if err != nil {
		return dormantSnapshot{}, errGatewayWithdrawalPlan
	}
	return dormantSnapshot{target: target, state: state, progress: progress}, nil
}
