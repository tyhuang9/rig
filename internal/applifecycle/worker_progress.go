package applifecycle

import (
	"context"
	"database/sql"
	"errors"

	"github.com/hostd/hostd/internal/deploymentbinding"
)

// WorkerProgress describes the first unfinished boundary in one database
// snapshot. Missing requests have no durable intent yet. Pending intents may
// already have taken effect and must be reconciled, never blindly reissued.
// Neither list grants permission to act. Completed components appear in neither.
type WorkerProgress struct {
	Operation Operation
	Boundary  Boundary
	Missing   []EffectRequestV1
	Pending   []Intent
	Complete  bool
	// PreviousPublication is the validated publish intent of the immediately
	// preceding completed revision. It can identify an overwritten serving
	// route during withdrawal recovery. It never authorizes a new effect.
	PreviousPublication *Intent
	// CompletedWithdrawal is set through completion after validating
	// both the immutable intent and its routes-absent receipt. It identifies
	// the withdrawn projection to recheck, never a new command permit.
	CompletedWithdrawal *Intent
	// PreviousStop is the last receipted stop command behind a stopped
	// baseline. Repeated observation-only stops leave that authority intact.
	PreviousStop *Intent
	// CompletedPublication identifies the receipted serving route to
	// reobserve at completion. It is never a command permit.
	CompletedPublication *Intent
}

// PendingWithdrawal validates the immutable operation and request carried by
// a snapshot. It does not check that the worker still owns the current attempt.
func (p WorkerProgress) PendingWithdrawal() (Intent, error) {
	if p.Complete || p.Boundary != BoundaryWithdraw || len(p.Missing) != 0 || len(p.Pending) != 1 {
		return Intent{}, ErrInvalidEffect
	}
	return p.validateWithdrawal(p.Pending[0])
}

// StopWithdrawal is historical identity for fresh physical observation.
// A completed receipt cannot be presented again as a pending withdrawal.
func (p WorkerProgress) StopWithdrawal() (Intent, error) {
	if p.Complete || p.Boundary != BoundaryStop || p.CompletedWithdrawal == nil || !p.Operation.includesStop() {
		return Intent{}, ErrInvalidEffect
	}
	return p.validateWithdrawal(*p.CompletedWithdrawal)
}

// StartWithdrawal identifies the dormant projection through the last health
// observation. A Start on an already running application has no such proof.
func (p WorkerProgress) StartWithdrawal() (Intent, error) {
	if p.Complete || (p.Boundary != BoundaryStart && p.Boundary != BoundaryHealth) ||
		p.CompletedWithdrawal == nil || !p.Operation.includesStart() {
		return Intent{}, ErrInvalidEffect
	}
	return p.validateWithdrawal(*p.CompletedWithdrawal)
}

func (p WorkerProgress) validateWithdrawal(intent Intent) (Intent, error) {
	return p.validateWorkerIntent(intent, BoundaryWithdraw)
}

// PublicationWithdrawal returns the already receipted withdrawal for a
// dormant start. A Start on a serving baseline has no such effect.
func (p WorkerProgress) PublicationWithdrawal() (Intent, error) {
	if p.Complete || (p.Boundary != BoundaryPublish && p.Boundary != BoundaryComplete) ||
		p.CompletedWithdrawal == nil || !p.Operation.includesStart() {
		return Intent{}, ErrInvalidEffect
	}
	return p.validateWithdrawal(*p.CompletedWithdrawal)
}

// PendingPublication identifies the sole pending command after health.
// It conveys no permission to change the physical gateway.
func (p WorkerProgress) PendingPublication() (Intent, error) {
	if p.Complete || p.Boundary != BoundaryPublish || len(p.Missing) != 0 || len(p.Pending) != 1 ||
		p.Operation.Pins.Route.SelectedLineageKind != "gateway_rebind" {
		return Intent{}, ErrInvalidEffect
	}
	return p.validateWorkerIntent(p.Pending[0], BoundaryPublish)
}

func (p WorkerProgress) validateWorkerIntent(intent Intent, boundary Boundary) (Intent, error) {
	op := p.Operation
	if op.ExpectedRevision < 0 || op.DesiredRevision != op.ExpectedRevision+1 || op.Pins.Route.Version != RouteAnchorVersionV2 {
		return Intent{}, ErrInvalidEffect
	}
	spec, ok := effectSpecFor(op, EffectKey{Boundary: boundary})
	if !ok || intent.WriterAttempt < 1 || validateIntentForOperation(op, intent, spec) != nil {
		return Intent{}, ErrInvalidEffect
	}
	if _, digest, err := canonicalPins(op.Pins); err != nil || digest != op.PinsDigest {
		return Intent{}, ErrInvalidPins
	}
	if _, digest, err := canonicalEffectRequest(intent.Request); err != nil || digest != intent.RequestDigest {
		return Intent{}, ErrInvalidEffect
	}
	return intent, nil
}

// ReadWorkerProgress recovers a running worker's next boundary without
// changing history. Physical observations and fresh authorization under
// effects exclusion are still required before every effect.
func (r *Repository) ReadWorkerProgress(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	if r == nil || r.db == nil || ctx == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WorkerProgress{}, err
	}
	defer tx.Rollback()

	progress, err := r.workerProgressTx(ctx, tx, claim)
	if err != nil {
		return WorkerProgress{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkerProgress{}, err
	}
	return progress, nil
}

func (r *Repository) workerProgressTx(ctx context.Context, tx *sql.Tx, claim WorkerClaim) (WorkerProgress, error) {
	return r.progressForStatusTx(ctx, tx, claim, "running")
}

// Only the private completion writer reads the succeeded state here,
// before committing. No terminal state is exposed as worker authority.
func (r *Repository) progressForStatusTx(ctx context.Context, tx *sql.Tx, claim WorkerClaim, status string) (WorkerProgress, error) {
	var appID string
	var revision int64
	err := tx.QueryRowContext(ctx, `SELECT o.app_id,o.desired_revision
		FROM application_lifecycle_operations o
		JOIN jobs j ON j.id=o.job_id
		JOIN application_desired_lifecycle_heads h ON h.app_id=o.app_id AND h.revision_number=o.desired_revision
		JOIN application_desired_lifecycle_transitions t ON t.job_id=o.job_id AND t.app_id=h.app_id
		  AND t.revision_number=h.revision_number AND t.desired_state=h.desired_state AND t.created_at=h.updated_at
		JOIN generated_runtime_active_heads a ON a.app_id=o.app_id AND a.deployment_id=o.deployment_id
		  AND a.generation=o.active_generation AND a.release_id=o.release_id AND a.slot=o.slot
		WHERE o.job_id=? AND j.status=? AND j.phase<>'cancelling' AND j.attempt=?`, claim.JobID(), status, claim.Attempt()).Scan(&appID, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	if err != nil {
		return WorkerProgress{}, err
	}

	validator := DeploymentBindingValidator{repository: r}
	var progress WorkerProgress
	var publication, stop *Intent
	var seen int64
	err = validator.visitHistoryTx(ctx, tx, appID, func(operation Operation) error {
		seen++
		if operation.DesiredRevision != seen || seen > revision {
			return ErrInvalidOperation
		}
		if seen < revision {
			effects, err := operationJournalQuery(ctx, tx, operation)
			if err != nil {
				return err
			}
			for _, effect := range effects {
				if effect.receipt == nil {
					return ErrEffectNotAuthorized
				}
				switch effect.spec.key.Boundary {
				case BoundaryPublish:
					stop = nil
					if seen == revision-1 {
						publication = effect.intent
					}
				case BoundaryWithdraw:
					if operation.Action == Stop && effect.intent.Request.Mode == EffectCommand {
						stop = effect.intent
					}
				}
			}
			return nil
		}
		if operation.JobID != claim.JobID() {
			return ErrEffectNotAuthorized
		}
		effects, err := operationJournalQuery(ctx, tx, operation)
		if err != nil {
			return err
		}
		progress, err = nextWorkerBoundary(operation, claim.Attempt(), effects)
		return err
	})
	if errors.Is(err, deploymentbinding.ErrInvalidBinding) {
		return WorkerProgress{}, ErrInvalidOperation
	}
	if err != nil {
		return WorkerProgress{}, err
	}
	if seen != revision || progress.Operation.JobID != claim.JobID() {
		return WorkerProgress{}, ErrEffectNotAuthorized
	}
	routeCheck := progress.Boundary == BoundaryPublish || progress.Boundary == BoundaryComplete
	servingHealth := progress.Boundary == BoundaryHealth && progress.Operation.Action == Start
	if (progress.Boundary == BoundaryWithdraw || servingHealth || routeCheck || progress.CompletedWithdrawal != nil) && progress.Operation.Pins.BaselineDisposition == BaselineRunning {
		progress.PreviousPublication = publication
	}
	if routeCheck && progress.Operation.Pins.BaselineDisposition == BaselineStopped {
		progress.PreviousStop = stop
	}
	return progress, nil
}

func nextWorkerBoundary(operation Operation, attempt int, effects []journalEffect) (WorkerProgress, error) {
	result := WorkerProgress{Operation: operation}
	for _, effect := range effects {
		spec := effect.spec
		// Siblings may finish in either order. No later boundary can have
		// begun while an earlier one still lacks a required receipt.
		if result.Boundary != "" && result.Boundary != spec.key.Boundary {
			if effect.intent != nil {
				return WorkerProgress{}, ErrInvalidEffect
			}
			continue
		}
		if effect.intent != nil && effect.intent.WriterAttempt > attempt {
			return WorkerProgress{}, ErrInvalidEffect
		}
		if effect.receipt != nil {
			if effect.receipt.WriterAttempt < effect.intent.WriterAttempt || effect.receipt.WriterAttempt > attempt {
				return WorkerProgress{}, ErrInvalidEffect
			}
			continue
		}
		result.Boundary = spec.key.Boundary
		if effect.intent != nil {
			result.Pending = append(result.Pending, *effect.intent)
			continue
		}
		result.Missing = append(result.Missing, EffectRequestV1{
			Version: 1, OperationID: operation.JobID, ApplicationID: operation.ApplicationID,
			DesiredRevision: operation.DesiredRevision, PinsDigest: operation.PinsDigest,
			Boundary: spec.key.Boundary, ComponentName: spec.key.ComponentName, Mode: spec.mode,
		})
	}
	if result.Boundary == BoundaryComplete && operation.Action != Stop {
		if len(effects) < 2 {
			return WorkerProgress{}, ErrInvalidEffect
		}
		published := effects[len(effects)-2]
		if published.spec.key.Boundary != BoundaryPublish || published.intent == nil || published.receipt == nil || published.receipt.Outcome != OutcomeServing {
			return WorkerProgress{}, ErrInvalidEffect
		}
		result.CompletedPublication = published.intent
	}
	if result.Boundary != "" && result.Boundary != BoundaryWithdraw && (operation.includesStop() || operation.includesStart()) {
		// An already-running Start goes directly to health without withdrawal.
		if len(effects) == 0 || effects[0].spec.key.Boundary != BoundaryWithdraw ||
			effects[0].intent == nil || effects[0].receipt == nil || effects[0].receipt.Outcome != OutcomeRoutesAbsent {
			return WorkerProgress{}, ErrInvalidEffect
		}
		result.CompletedWithdrawal = effects[0].intent
	}
	result.Complete = result.Boundary == ""
	return result, nil
}
