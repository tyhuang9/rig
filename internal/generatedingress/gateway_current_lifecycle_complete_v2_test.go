package generatedingress

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

type completionTestJournal struct {
	progress     applifecycle.WorkerProgress
	blocked      bool
	retains      int
	observations []applifecycle.CompletionObservation
}

func (j *completionTestJournal) ReadCompletionProgress(ctx context.Context, claim applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	if j.blocked || claim.JobID() != j.progress.Operation.JobID || ctx.Err() != nil {
		return applifecycle.WorkerProgress{}, applifecycle.ErrEffectNotAuthorized
	}
	return j.progress, nil
}

func (j *completionTestJournal) RetainCompletion(ctx context.Context, claim applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	j.retains++
	p := &j.progress
	if len(p.Missing) != 1 || len(p.Pending) != 0 {
		return applifecycle.WorkerProgress{}, applifecycle.ErrInvalidEffect
	}
	req := p.Missing[0]
	digest, err := canonicalDigest(req)
	if err != nil {
		return applifecycle.WorkerProgress{}, err
	}
	p.Pending = []applifecycle.Intent{{
		JobID: claim.JobID(), WriterAttempt: claim.Attempt(), Key: applifecycle.EffectKey{Boundary: applifecycle.BoundaryComplete},
		Request: req, RequestDigest: digest,
	}}
	p.Missing = nil
	return j.ReadCompletionProgress(ctx, claim)
}

func (j *completionTestJournal) CommitCompletion(_ context.Context, _ applifecycle.WorkerClaim, obs applifecycle.CompletionObservation) error {
	j.observations = append(j.observations, obs)
	return nil
}

func TestGatewayCurrentLifecycleCompletionStop(t *testing.T) {
	f, ctx, state, _, id := withdrawalGatewayFixture(t)
	p := gatewayWithdrawalProgress(t, state, id, applifecycle.Stop)
	plan, err := gatewayCurrentWithdrawalPlanV2(state, p)
	if err != nil {
		t.Fatal(err)
	}
	store, err := newGatewayCurrentRouteStateV2StoreForOrigin(f.dataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.saveNext(state, plan.Effective); err != nil {
		t.Fatal(err)
	}
	frozen, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(frozen)
	op := p.Operation
	claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: op.JobID, Attempt: 2, Status: string(jobs.Running)})
	if err != nil {
		t.Fatal(err)
	}
	p.Boundary = applifecycle.BoundaryComplete
	p.CompletedWithdrawal = &plan.Intent
	p.Pending = nil
	p.Missing = []applifecycle.EffectRequestV1{{
		Version: 1, OperationID: op.JobID, ApplicationID: op.ApplicationID, DesiredRevision: op.DesiredRevision,
		Boundary: applifecycle.BoundaryComplete, Mode: applifecycle.EffectObservationOnly, PinsDigest: op.PinsDigest,
	}}
	j := &completionTestJournal{progress: p}
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	observer, r := withdrawalTestObserver(t, f, target, plan.Effective)
	d := gatewayWithdrawalDriver{observer}
	digest := strings.Repeat("7", 64)
	count := 0
	mode := ""
	run := func() error {
		count = 0
		return d.complete(ctx, j, claim, func() (string, error) {
			count++
			if count == 2 {
				switch mode {
				case "roster":
					return strings.Repeat("6", 64), nil
				case "authority":
					j.blocked = true
				}
			}
			return digest, nil
		})
	}
	j.progress.CompletedWithdrawal = nil
	if run() == nil || count != 0 || j.retains != 0 {
		t.Fatal("missing withdrawal admitted")
	}
	j.progress = p
	good := r.live
	r.live = gatewayCurrentProjectionV2ConfigBytes(t, state)
	if run() == nil || count != 1 || j.retains != 1 {
		t.Fatal("changed live route accepted")
	}
	r.live = good
	for _, m := range []string{"roster", "authority"} {
		mode = m
		if run() == nil || count != 2 || len(j.observations) != 0 {
			t.Fatalf("%s drift accepted", m)
		}
		j.blocked = false
	}
	mode = ""
	if err := run(); err != nil || count != 2 || j.retains != 1 || len(j.observations) != 1 || len(r.effects) != 0 {
		t.Fatalf("observation-only retry: %v", err)
	}
	want := applifecycle.CompletionObservation{
		Attempt: claim.Attempt(), IntentDigest: j.progress.Pending[0].RequestDigest,
		RouteDigest: plan.Effective.Digest, RuntimeDigest: digest,
	}
	if j.observations[0] != want {
		t.Fatal("lost binding to roster, route or intent")
	}
	data, err := os.ReadFile(store.path)
	defer clear(data)
	if err != nil || !bytes.Equal(frozen, data) {
		t.Fatal("rewrote protected state")
	}
}

func TestGatewayCurrentLifecycleCompletionRepeatedStop(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	_, state, _, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	stop := gatewayWithdrawalProgress(t, state, id, applifecycle.Stop)
	stopped, err := gatewayCurrentWithdrawalPlanV2(state, stop)
	if err != nil {
		t.Fatal(err)
	}
	p := gatewayWithdrawalProgress(t, stopped.Effective, id, applifecycle.Stop)
	p.Operation.JobID = "3e873a0b-31c6-4541-b332-aeb391f75416"
	w := p.Pending[0]
	w.JobID, w.Request.OperationID = p.Operation.JobID, p.Operation.JobID
	w.RequestDigest, err = canonicalDigest(w.Request)
	if err != nil {
		t.Fatal(err)
	}
	p.Boundary, p.Pending, p.CompletedWithdrawal = applifecycle.BoundaryComplete, nil, &w
	if completionRouteMatches(stopped.Effective, p, 2) {
		t.Fatal("missing original stop")
	}
	p.PreviousStop = &stopped.Intent
	if !completionRouteMatches(stopped.Effective, p, 2) || completionRouteMatches(state, p, 2) {
		t.Fatal("repeated stop authority mismatch")
	}
	p.PreviousStop = &w
	if completionRouteMatches(stopped.Effective, p, 2) {
		t.Fatal("used an observation as a command")
	}
}
