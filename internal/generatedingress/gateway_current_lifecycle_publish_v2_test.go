package generatedingress

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

type publicationTestJournal struct {
	p                  applifecycle.WorkerProgress
	retains            int
	observations       []applifecycle.PublicationObservation
	blocked, interrupt bool
}

func (j *publicationTestJournal) ReadPublicationProgress(_ context.Context, claim applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
	if j.blocked || claim.JobID() != j.p.Operation.JobID || j.p.Boundary != applifecycle.BoundaryPublish {
		return applifecycle.WorkerProgress{}, errGatewayPublicationPlan
	}
	return j.p, nil
}

func (j *publicationTestJournal) RetainPublication(ctx context.Context, claim applifecycle.WorkerClaim, anchor applifecycle.AppRouteAnchor) (applifecycle.WorkerProgress, error) {
	if anchor != j.p.Operation.Pins.Route || len(j.p.Missing) != 1 || len(j.p.Pending) != 0 {
		return applifecycle.WorkerProgress{}, errGatewayPublicationPlan
	}
	request := j.p.Missing[0]
	digest, err := canonicalDigest(request)
	if err != nil {
		return applifecycle.WorkerProgress{}, err
	}
	j.p.Pending = []applifecycle.Intent{{
		JobID: claim.JobID(), WriterAttempt: claim.Attempt(), Key: applifecycle.EffectKey{Boundary: applifecycle.BoundaryPublish},
		Request: request, RequestDigest: digest,
	}}
	j.retains++
	j.p.Missing = nil
	return j.ReadPublicationProgress(ctx, claim)
}

func (j *publicationTestJournal) CommitPublication(_ context.Context, claim applifecycle.WorkerClaim, obs applifecycle.PublicationObservation) error {
	j.observations = append(j.observations, obs)
	if j.interrupt || j.blocked || claim.JobID() != j.p.Operation.JobID {
		return errGatewayPublicationPlan
	}
	j.p.Boundary = applifecycle.BoundaryComplete
	j.p.Pending = nil
	return nil
}

func publicationJournal(t *testing.T, p applifecycle.WorkerProgress) (*publicationTestJournal, applifecycle.WorkerClaim) {
	t.Helper()
	op := p.Operation
	claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: op.JobID, Attempt: 2, Status: string(jobs.Running)})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Pending) > 0 {
		withdraw := p.Pending[0]
		p.CompletedWithdrawal = &withdraw
	}
	p.Pending = nil
	p.Boundary = applifecycle.BoundaryPublish
	p.Missing = []applifecycle.EffectRequestV1{{
		Version: 1, OperationID: op.JobID, ApplicationID: op.ApplicationID, DesiredRevision: op.DesiredRevision,
		Boundary: applifecycle.BoundaryPublish, Mode: applifecycle.EffectCommand, PinsDigest: op.PinsDigest,
	}}
	return &publicationTestJournal{p: p}, claim
}

func TestGatewayCurrentLifecyclePublicationSources(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	_, state, neighbor, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	stop := gatewayWithdrawalProgress(t, state, id, applifecycle.Stop)
	stopped, err := gatewayCurrentWithdrawalPlanV2(state, stop)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []applifecycle.Action{applifecycle.Start, applifecycle.Restart} {
		t.Run(string(action), func(t *testing.T) {
			p := gatewayWithdrawalProgress(t, stopped.Effective, id, action)
			p.Operation.JobID = "7632c7b0-8044-4b54-91a7-21487cbae128"
			// A subsequent observation-only Stop left the first command intact.
			p.Operation.ExpectedRevision++
			p.Operation.DesiredRevision++
			w := &p.Pending[0]
			w.JobID, w.Request.OperationID, w.Request.DesiredRevision = p.Operation.JobID, p.Operation.JobID, p.Operation.DesiredRevision
			w.RequestDigest, err = canonicalDigest(w.Request)
			if err != nil {
				t.Fatal(err)
			}
			p.PreviousStop = &stopped.Intent
			j, claim := publicationJournal(t, p)
			ctx := context.Background()
			p, err = j.RetainPublication(ctx, claim, p.Operation.Pins.Route)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := gatewayCurrentPublicationPlanV2(stopped.Effective, p, 2)
			if err != nil || plan.Recorded || !reflect.DeepEqual(plan.Effective.Apps[neighbor], state.Apps[neighbor]) ||
				!reflect.DeepEqual(plan.Effective.Apps[id].LAN, state.Apps[id].LAN) || plan.Effective.Apps[id].Traffic != gatewayCurrentTrafficServingV2 {
				t.Fatalf("stopped plan: %v", err)
			}
			saved := cloneGatewayCurrentRouteStateV2(plan.Effective)
			recovered, err := gatewayCurrentPublicationPlanV2(saved, p, 3)
			if err != nil || !recovered.Recorded || !reflect.DeepEqual(plan.Before, recovered.Before) || !reflect.DeepEqual(recovered.Effective, saved) {
				t.Fatalf("stopped retry: %v", err)
			}
			if _, err := gatewayCurrentPublicationPlanV2(saved, p, 1); err == nil {
				t.Fatal("future intent")
			}
			complete := p
			complete.Boundary = applifecycle.BoundaryComplete
			complete.CompletedPublication = &p.Pending[0]
			complete.Pending = nil
			if !completionRouteMatches(saved, complete, 3) || completionRouteMatches(stopped.Effective, complete, 3) ||
				completionRouteMatches(saved, complete, 1) {
				t.Fatal("completion did not require recorded publication and the correct attempt")
			}
			if _, err := complete.PendingPublication(); err == nil {
				t.Fatal("completion granted publication")
			}
			complete.PreviousStop = nil
			if completionRouteMatches(saved, complete, 3) {
				t.Fatal("completion lost the previous stop")
			}
			p.PreviousStop = p.CompletedWithdrawal
			if _, err := gatewayCurrentPublicationPlanV2(saved, p, 3); err == nil {
				t.Fatal("replaced stop command with later observation")
			}
			p.PreviousStop = nil
			if _, err := gatewayCurrentPublicationPlanV2(stopped.Effective, p, 3); err == nil {
				t.Fatal("unknown stop authority")
			}
		})
	}
}

func TestGatewayCurrentLifecyclePublicationRecovery(t *testing.T) {
	f, ctx, state, neighbor, id := withdrawalGatewayFixture(t)
	p := gatewayWithdrawalProgress(t, state, id, applifecycle.Restart)
	w, err := gatewayCurrentWithdrawalPlanV2(state, p)
	if err != nil {
		t.Fatal(err)
	}
	store, err := newGatewayCurrentRouteStateV2StoreForOrigin(f.dataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
	if err != nil || store.saveNext(state, w.Effective) != nil {
		t.Fatalf("save withdrawal: %v", err)
	}
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	observer, runner := withdrawalTestObserver(t, f, target, w.Effective)
	r := &withdrawalExecutor{gatewayCurrentPhysicalExecutor: runner, t: t}
	f.manager.runner = r
	d := gatewayWithdrawalDriver{observer}
	j, claim := publicationJournal(t, p)
	j.interrupt = true
	healthy := func() error { return nil }
	run := func() error { return d.publish(ctx, j, claim, healthy) }
	if d.publish(context.Background(), j, claim, healthy) == nil || j.retains != 0 || len(r.requests) > 0 {
		t.Fatal("missing effects lease reached gateway")
	}
	r.loseAck = 3
	if run() == nil || len(r.effects) != 3 || j.retains != 1 || len(j.observations) != 0 {
		t.Fatalf("lost reload acknowledgment: effects=%d retained=%d observations=%d", len(r.effects), j.retains, len(j.observations))
	}
	commands := gatewayCurrentPhysicalConfigCommands(target)
	active := target.Identity.Rebind.ActiveConfigFilename
	before, after := gatewayCurrentProjectionV2ConfigBytes(t, w.Effective), gatewayCurrentProjectionV2ConfigBytes(t, state)
	if !slices.Equal(r.effects[1], commands[0]) || !slices.Equal(r.effects[2], commands[1]) ||
		!bytes.Equal(r.live, after) || !bytes.Equal(r.files[active], before) {
		t.Fatal("live routes must precede persistent config")
	}
	healthy = func() error { return errGatewayPublicationPlan }
	if run() == nil || len(r.effects) != 3 || len(j.observations) != 0 {
		t.Fatal("unhealthy retry changed restart config")
	}
	healthy = func() error { return nil }
	if run() == nil || len(r.effects) != 7 || !slices.Equal(r.effects[5], commands[2]) || !slices.Equal(r.effects[6], commands[3]) ||
		len(j.observations) != 1 || j.retains != 1 || !bytes.Equal(r.files[active], after) {
		t.Fatalf("interrupted SQL receipt: effects=%d observations=%d", len(r.effects), len(j.observations))
	}
	saved, err := store.load()
	if err != nil || saved.Revision != state.Revision+2 || !reflect.DeepEqual(state.Apps[neighbor], saved.Apps[neighbor]) ||
		!reflect.DeepEqual(state.Apps[id].LAN, saved.Apps[id].LAN) || saved.Apps[id].Traffic != gatewayCurrentTrafficServingV2 ||
		j.observations[0].RouteDigest != saved.Digest || j.observations[0].IntentDigest != j.p.Pending[0].RequestDigest {
		t.Fatalf("incorrect protected record: %v", err)
	}
	frozen, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(frozen)
	j.interrupt = false
	r.live = bytes.Clone(before)
	if run() == nil || len(r.effects) != 7 || len(j.observations) != 1 {
		t.Fatal("repaired drift after protected commit")
	}
	r.live = bytes.Clone(after)
	if err := run(); err != nil || len(r.effects) != 7 || len(j.observations) != 2 || j.observations[0] != j.observations[1] || j.retains != 1 {
		t.Fatalf("observation-only recovery: %v", err)
	}
	data, err := os.ReadFile(store.path)
	defer clear(data)
	if err != nil || !bytes.Equal(data, frozen) {
		t.Fatal("rewrote protected record")
	}
}

func TestGatewayCurrentLifecyclePublicationRefusals(t *testing.T) {
	f, ctx, state, neighbor, id := withdrawalGatewayFixture(t)
	p := gatewayWithdrawalProgress(t, state, id, applifecycle.Restart)
	w, err := gatewayCurrentWithdrawalPlanV2(state, p)
	if err != nil {
		t.Fatal(err)
	}
	store, err := newGatewayCurrentRouteStateV2StoreForOrigin(f.dataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
	if err != nil || store.saveNext(state, w.Effective) != nil {
		t.Fatalf("save withdrawal: %v", err)
	}
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	for _, tc := range []struct {
		name    string
		effects int
	}{
		{"missing history", 0}, {"foreign live", 0}, {"restart only", 0}, {"neighbor unavailable", 0},
		{"lost worker", 1}, {"failed health", 2}, {"live route unavailable", 3}, {"replaced next file", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observer, runner := withdrawalTestObserver(t, f, target, w.Effective)
			r := &withdrawalExecutor{gatewayCurrentPhysicalExecutor: runner, t: t}
			f.manager.runner = r
			d := gatewayWithdrawalDriver{observer}
			j, claim := publicationJournal(t, p)
			healthy := true
			switch tc.name {
			case "missing history":
				j.p.CompletedWithdrawal = nil
			case "foreign live":
				r.live = []byte("{}")
			case "restart only":
				r.files[target.Identity.Rebind.ActiveConfigFilename] = gatewayCurrentProjectionV2ConfigBytes(t, state)
			case "neighbor unavailable", "live route unavailable":
				d.servingProbe = func(c context.Context, a string, port uint16, h, path string) gatewayV2HostProbeResult {
					if tc.name == "neighbor unavailable" && h == neighbor+".rig.localhost" || tc.name == "live route unavailable" && h == id+".rig.localhost" {
						return gatewayV2HostProbeResult{}
					}
					return observer.servingProbe(c, a, port, h, path)
				}
			case "lost worker":
				r.after = func(int) { j.blocked = true }
			case "failed health":
				r.after = func(n int) { healthy = n < 2 }
			case "replaced next file":
				r.after = func(n int) {
					if n == 4 {
						r.files["active.next.json"] = []byte("{}")
					}
				}
			}
			err := d.publish(ctx, j, claim, func() error {
				if !healthy {
					return errGatewayPublicationPlan
				}
				return nil
			})
			if err == nil || len(r.effects) != tc.effects || len(j.observations) != 0 || tc.name == "missing history" && j.retains != 0 {
				t.Fatalf("unexpected publication after %d effects, %d observations: %v", len(r.effects), len(j.observations), err)
			}
			saved, err := store.load()
			if err != nil || !reflect.DeepEqual(saved, w.Effective) {
				t.Fatalf("changed protected record: %v", err)
			}
		})
	}
}

func TestGatewayCurrentLifecyclePublicationAlreadyServing(t *testing.T) {
	f, ctx, state, neighbor, id := withdrawalGatewayFixture(t)
	p := gatewayWithdrawalProgress(t, state, id, applifecycle.Start)
	p.Pending = nil
	j, claim := publicationJournal(t, p)
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	observer, r := withdrawalTestObserver(t, f, target, state)
	d := gatewayWithdrawalDriver{observer}
	run := func() error { return d.publish(ctx, j, claim, func() error { return nil }) }
	live := r.live
	r.live = []byte("{}")
	if run() == nil || len(r.effects) != 0 || len(j.observations) != 0 {
		t.Fatal("repaired foreign live config")
	}
	r.live = live
	j.interrupt = true
	if run() == nil || len(r.effects) != 0 || len(j.observations) != 1 {
		t.Fatal("expected observation before interruption")
	}
	j.interrupt = false
	if err := run(); err != nil || len(r.effects) != 0 || len(j.observations) != 2 || j.retains != 1 {
		t.Fatalf("serving retry: %v", err)
	}
	store, err := newGatewayCurrentRouteStateV2StoreForOrigin(f.dataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.load()
	if err != nil || saved.Revision != state.Revision+1 || !reflect.DeepEqual(saved.Apps[neighbor], state.Apps[neighbor]) ||
		saved.Apps[id].Authority.Lifecycle == nil || saved.Apps[id].Authority.Lifecycle.IntentDigest != j.observations[0].IntentDigest {
		t.Fatalf("incorrect serving identity: %v", err)
	}
}
