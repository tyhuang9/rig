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
	intent, err := current.PendingWithdrawal()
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
	}{"hostd/generated-ingress/routes/current/v2/withdrawal/v1", intent.RequestDigest, observation.RouteDigest, claim.Attempt()})
	if err != nil {
		return err
	}
	proof := EffectProofV1{
		Version: 1, OperationID: op.JobID, ApplicationID: op.ApplicationID,
		DesiredRevision: op.DesiredRevision, Boundary: BoundaryWithdraw, Outcome: OutcomeRoutesAbsent,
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
	want := BoundaryStop
	if op.Action != Stop && op.Pins.BaselineDisposition == BaselineStopped {
		want = BoundaryStart
	}
	if after.Operation.JobID != op.JobID || after.Operation.PinsDigest != op.PinsDigest ||
		after.Boundary != want || len(after.Pending) != 0 || len(after.Missing) != len(op.Pins.Components) {
		return ErrInvalidEffect
	}
	return tx.Commit()
}
