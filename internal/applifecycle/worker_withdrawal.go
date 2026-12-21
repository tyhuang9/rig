package applifecycle

import (
	"context"
	"errors"
)

// WithdrawalObservation binds a physical observation to its worker attempt.
// The gateway submits it under both gateway locks. It is not a command permit.
type WithdrawalObservation struct {
	Attempt      int
	IntentDigest string
	RouteDigest  string
}

// CommitWithdrawal records a freshly observed gateway result while the
// worker still holds the gateway locks and the effects lease. The caller
// must have verified the protected and physical state. A retry after a lost
// commit acknowledgment must resume from worker progress, never a cached proof.
func (r *Repository) CommitWithdrawal(ctx context.Context, claim WorkerClaim, observation WithdrawalObservation) error {
	return r.commitRouteObservation(ctx, claim, observation, BoundaryWithdraw)
}

// PublicationObservation binds serving evidence to the current worker.
type PublicationObservation WithdrawalObservation

// CommitPublication records a freshly observed serving route. It leaves
// completion and the terminal job transition to a separate transaction.
func (r *Repository) CommitPublication(ctx context.Context, claim WorkerClaim, observation PublicationObservation) error {
	return r.commitRouteObservation(ctx, claim, WithdrawalObservation(observation), BoundaryPublish)
}

func (r *Repository) commitRouteObservation(ctx context.Context, claim WorkerClaim, observation WithdrawalObservation, boundary Boundary) error {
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
	// Reserve the writer before validating the worker, as for start receipts.
	if _, err := tx.ExecContext(ctx, "UPDATE jobs SET id=id WHERE 0"); err != nil {
		return err
	}
	current, err := r.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil {
		return err
	}
	var intent Intent
	var purpose string
	var outcome Outcome
	switch boundary {
	case BoundaryWithdraw:
		intent, err = current.PendingWithdrawal()
		purpose, outcome = "hostd/generated-ingress/routes/current/v2/withdrawal/v1", OutcomeRoutesAbsent
	case BoundaryPublish:
		intent, err = current.PendingPublication()
		purpose, outcome = "hostd/generated-ingress/routes/current/v2/publication/v1", OutcomeServing
	default:
		return ErrInvalidEffect
	}
	if err != nil {
		return errors.Join(ErrEffectNotAuthorized, err)
	}
	op := current.Operation
	if observation.Attempt != claim.Attempt() || observation.IntentDigest != intent.RequestDigest ||
		!validDigest(observation.RouteDigest) {
		return ErrInvalidEffect
	}
	_, evidence, err := canonicalJSON(struct {
		Purpose string `json:"purpose"`
		Intent  string `json:"intent"`
		Route   string `json:"route"`
		Attempt int    `json:"attempt"`
	}{purpose, intent.RequestDigest, observation.RouteDigest, claim.Attempt()})
	if err != nil {
		return err
	}
	proof := EffectProofV1{
		Version: 1, OperationID: op.JobID, ApplicationID: op.ApplicationID,
		DesiredRevision: op.DesiredRevision, Boundary: boundary, Outcome: outcome,
		IntentDigest: intent.RequestDigest, PinsDigest: op.PinsDigest, EvidenceDigest: evidence,
	}
	receipt, created, err := r.ObserveBoundaryTx(ctx, tx, claim, intent, proof)
	if err != nil {
		return err
	}
	if !created || receipt.Proof != proof || receipt.WriterAttempt != claim.Attempt() {
		return ErrEffectConflict
	}
	after, err := r.GuardedWorkerProgressTx(ctx, tx, claim)
	if err != nil {
		return err
	}
	want, missing := BoundaryStop, len(op.Pins.Components)
	if boundary == BoundaryPublish {
		want, missing = BoundaryComplete, 1
	} else if op.Action != Stop && op.Pins.BaselineDisposition == BaselineStopped {
		want = BoundaryStart
	}
	if after.Operation.JobID != op.JobID || after.Operation.PinsDigest != op.PinsDigest ||
		after.Boundary != want || len(after.Pending) != 0 || len(after.Missing) != missing {
		return ErrInvalidEffect
	}
	return tx.Commit()
}
