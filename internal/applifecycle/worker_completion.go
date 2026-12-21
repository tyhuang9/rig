package applifecycle

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/hostd/hostd/internal/deploymentbinding"
	"github.com/hostd/hostd/internal/jobs"
)

// CompletionObservation binds the freshly checked protected gateway and
// complete pinned container roster to one running worker. The caller keeps
// both gateway locks and the effects lease through CommitCompletion.
type CompletionObservation struct {
	Attempt                                  int
	IntentDigest, RouteDigest, RuntimeDigest string
}

// PendingCompletion requires the final observation-only intent. A pending
// intent never authorizes changes to the route or retained containers.
func (p WorkerProgress) PendingCompletion() (Intent, error) {
	if p.Complete || p.Boundary != BoundaryComplete || len(p.Pending) != 1 || len(p.Missing) != 0 ||
		p.Operation.Pins.Route.SelectedLineageKind != "gateway_rebind" {
		return Intent{}, ErrInvalidEffect
	}
	if _, err := p.CompletionRoute(); err != nil {
		return Intent{}, err
	}
	return p.validateWorkerIntent(p.Pending[0], BoundaryComplete)
}

// CompletionRoute identifies the already receipted traffic effect. It
// cannot be consumed as a new withdrawal or publication intent.
func (p WorkerProgress) CompletionRoute() (Intent, error) {
	if p.Complete || p.Boundary != BoundaryComplete || p.Operation.Pins.Route.SelectedLineageKind != "gateway_rebind" {
		return Intent{}, ErrInvalidEffect
	}
	if p.Operation.Action == Stop {
		if p.CompletedWithdrawal == nil || p.CompletedPublication != nil {
			return Intent{}, ErrInvalidEffect
		}
		return p.validateWithdrawal(*p.CompletedWithdrawal)
	}
	if p.CompletedPublication == nil {
		return Intent{}, ErrInvalidEffect
	}
	return p.validateWorkerIntent(*p.CompletedPublication, BoundaryPublish)
}

// ReadCompletionProgress admits only a running V2 rebind worker after all
// component and route receipts have been checked.
func (r *Repository) ReadCompletionProgress(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	p, err := r.readGatewayProgress(ctx, claim, BoundaryComplete)
	if err != nil {
		return WorkerProgress{}, err
	}
	if _, err := p.CompletionRoute(); err != nil {
		return WorkerProgress{}, err
	}
	return p, nil
}

// RetainCompletion records the observation-only request before final probes.
func (r *Repository) RetainCompletion(ctx context.Context, claim WorkerClaim) (WorkerProgress, error) {
	return r.retainWorkerBoundary(ctx, claim, BoundaryComplete, AppRouteAnchor{})
}

func (o CompletionObservation) proof(claim WorkerClaim, op Operation, intent Intent) (EffectProofV1, error) {
	if o.Attempt != claim.Attempt() || o.IntentDigest != intent.RequestDigest ||
		!validDigest(o.RuntimeDigest) || !validDigest(o.RouteDigest) {
		return EffectProofV1{}, ErrInvalidEffect
	}
	_, digest, err := canonicalJSON(struct {
		Purpose string `json:"purpose"`
		Intent  string `json:"intent"`
		Route   string `json:"route"`
		Runtime string `json:"runtime"`
		Attempt int    `json:"attempt"`
	}{"hostd/generated-lifecycle/completion/v1", o.IntentDigest, o.RouteDigest, o.RuntimeDigest, o.Attempt})
	if err != nil {
		return EffectProofV1{}, err
	}
	outcome := OutcomeCompleteRunning
	if op.Action == Stop {
		outcome = OutcomeCompleteStopped
	}
	return EffectProofV1{
		Version: 1, OperationID: op.JobID, ApplicationID: op.ApplicationID, DesiredRevision: op.DesiredRevision,
		Boundary: BoundaryComplete, Outcome: outcome, IntentDigest: intent.RequestDigest,
		PinsDigest: op.PinsDigest, EvidenceDigest: digest,
	}, nil
}

// CommitCompletion owns the entire transaction. The receipt must be inserted
// while the attempt is running, then the same attempt and one success event
// must survive readback. A lost acknowledgment is resolved by ReadCompletion.
func (r *Repository) CommitCompletion(ctx context.Context, claim WorkerClaim, observation CompletionObservation) error {
	leave, err := r.enterWorkerScope(ctx, claim)
	if err != nil {
		return err
	}
	defer leave()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE jobs SET id=id WHERE 0"); err != nil {
		return err
	}
	p, err := r.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil {
		return err
	}
	intent, err := p.PendingCompletion()
	if err != nil {
		return errors.Join(ErrEffectNotAuthorized, err)
	}
	proof, err := observation.proof(claim, p.Operation, intent)
	if err != nil {
		return err
	}
	receipt, created, err := r.CompleteTx(ctx, tx, claim, intent, proof)
	if err != nil {
		return err
	}
	if !created || receipt.WriterAttempt != claim.Attempt() || receipt.Proof != proof {
		return ErrEffectConflict
	}

	if err := finishLifecycleJobTx(ctx, tx, claim, receipt); err != nil {
		return err
	}
	// Recheck the head, deployment, full journal and exclusions even after
	// event insertion. Storage hooks may have changed more than one row.
	after, err := r.progressForStatusTx(ctx, tx, claim, string(jobs.Succeeded))
	if err != nil {
		return err
	}
	if !after.Complete || after.Operation.PinsDigest != p.Operation.PinsDigest {
		return ErrInvalidEffect
	}
	if err := checkWorkerExclusionTx(ctx, tx, claim); err != nil {
		return err
	}
	if err := verifyCompletionTx(ctx, tx, claim, receipt); err != nil {
		return err
	}
	return tx.Commit()
}

const completionMessage = "Application lifecycle operation completed"

func finishLifecycleJobTx(ctx context.Context, tx *sql.Tx, claim WorkerClaim, receipt Receipt) error {
	stamp := receipt.ObservedAt.UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET status='succeeded',phase='succeeded',progress_percent=100,
		checkpoint_json='{"phase":"succeeded"}',error_code=NULL,error_detail=NULL,
		updated_at=?,started_at=COALESCE(started_at,?),finished_at=?
		WHERE id=? AND attempt=? AND status='running' AND phase<>'cancelling' AND finished_at IS NULL
		AND NOT EXISTS(SELECT 1 FROM job_events WHERE job_id=jobs.id AND code='job_succeeded')`,
		stamp, stamp, stamp, claim.JobID(), claim.Attempt())
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(jobs.ErrJobTerminal, err)
	}
	// The existing job_event_attempt_valid trigger enforces the per-attempt
	// event budget. Exhaustion rolls back the receipt and job update too.
	result, err = tx.ExecContext(ctx, `INSERT INTO job_events(job_id,sequence,attempt,timestamp,level,phase,code,message)
		SELECT ?,COALESCE(MAX(sequence),0)+1,?,?,'info','succeeded','job_succeeded',?
		FROM job_events WHERE job_id=?`, claim.JobID(), claim.Attempt(), stamp, completionMessage, claim.JobID())
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrEffectConflict, err)
	}
	return nil
}

// ReadCompletion checks history without requiring the same active deployment
// or desired head. This is a read-only acknowledgment, never permission to
// run a command or repair an incomplete or interrupted job.
func (r *Repository) ReadCompletion(ctx context.Context, claim WorkerClaim) (Receipt, error) {
	if r == nil || r.db == nil || ctx == nil || claim.JobID() == "" || claim.Attempt() < 1 {
		return Receipt{}, ErrEffectNotAuthorized
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Receipt{}, err
	}
	defer tx.Rollback()
	receipt, err := receiptByKey(ctx, tx, claim.JobID(), BoundaryComplete, "")
	if err != nil {
		return Receipt{}, err
	}
	v := DeploymentBindingValidator{repository: r}
	ref := deploymentbinding.OperationRef{ApplicationID: receipt.Proof.ApplicationID, OperationID: claim.JobID(), DesiredRevision: receipt.Proof.DesiredRevision}
	op, err := v.validateOperationRefTx(ctx, tx, ref)
	if err != nil {
		return Receipt{}, err
	}
	if op.Pins.Route.Version != RouteAnchorVersionV2 || op.Pins.Route.SelectedLineageKind != "gateway_rebind" {
		return Receipt{}, ErrInvalidPins
	}
	effects, err := operationJournalQuery(ctx, tx, op)
	if err != nil {
		return Receipt{}, err
	}
	p, err := nextWorkerBoundary(op, claim.Attempt(), effects)
	if err != nil || !p.Complete {
		return Receipt{}, errors.Join(ErrInvalidEffect, err)
	}
	if err := verifyCompletionTx(ctx, tx, claim, receipt); err != nil {
		return Receipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

func verifyCompletionTx(ctx context.Context, tx *sql.Tx, claim WorkerClaim, receipt Receipt) error {
	if receipt.WriterAttempt != claim.Attempt() || receipt.ObservedAt.IsZero() {
		return ErrEffectConflict
	}
	stamp := receipt.ObservedAt.UTC().Format(time.RFC3339Nano)
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j
		JOIN job_events e ON e.job_id=j.id AND e.attempt=j.attempt
		JOIN application_lifecycle_effect_receipts r ON r.job_id=j.id AND r.writer_attempt=j.attempt
		WHERE j.id=? AND j.attempt=? AND j.status='succeeded' AND j.phase='succeeded' AND j.progress_percent=100
		AND j.checkpoint_json='{"phase":"succeeded"}' AND j.pause_disposition IS NULL AND j.error_code IS NULL AND j.error_detail IS NULL
		AND j.started_at IS NOT NULL AND j.updated_at=? AND j.finished_at=j.updated_at
		AND r.boundary='complete' AND r.component_name='' AND r.observed_at=j.finished_at AND r.proof_digest=?
		AND e.level='info' AND e.phase='succeeded' AND e.code='job_succeeded' AND e.message=?
		AND e.timestamp=j.finished_at AND e.metadata_json='{}'
		AND e.sequence=(SELECT COALESCE(MAX(sequence),0)+1 FROM job_events WHERE job_id=j.id AND id<>e.id)
		AND (SELECT COUNT(*) FROM job_events WHERE job_id=j.id AND code='job_succeeded')=1)`,
		claim.JobID(), claim.Attempt(), stamp, receipt.ProofDigest, completionMessage).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrEffectConflict
	}
	return nil
}
