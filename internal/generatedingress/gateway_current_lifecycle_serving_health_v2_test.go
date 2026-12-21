package generatedingress

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

func TestGatewayCurrentLifecycleServingHealth(t *testing.T) {
	f, ctx, state, neighbor, id := withdrawalGatewayFixture(t)
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	store, err := newGatewayCurrentRouteStateV2StoreForOrigin(f.dataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(frozen)
	base := gatewayWithdrawalProgress(t, state, id, applifecycle.Start)
	base.Boundary, base.Pending = applifecycle.BoundaryHealth, nil
	claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: base.Operation.JobID, Attempt: 2, Status: string(jobs.Running)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"healthy", "live", "restart", "neighbor", "claim", "prior", "anchor", "wrong boundary", "cancel"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			observer, r := withdrawalTestObserver(t, f, target, state)
			d := gatewayWithdrawalDriver{observer}
			p := base
			switch tc {
			case "neighbor":
				d.servingProbe = func(c context.Context, a string, port uint16, host, path string) gatewayV2HostProbeResult {
					if host == neighbor+".rig.localhost" {
						return gatewayV2HostProbeResult{}
					}
					return observer.servingProbe(c, a, port, host, path)
				}
			case "prior":
				p.Operation.ExpectedRevision, p.Operation.DesiredRevision = 1, 2
			case "anchor":
				p.Operation.Pins.Route.TargetRecordDigest = state.Digest
			case "wrong boundary":
				p.Boundary = applifecycle.BoundaryPublish
			}
			reads := 0
			read := func(context.Context, applifecycle.WorkerClaim) (applifecycle.WorkerProgress, error) {
				reads++
				if tc == "claim" && reads == 3 {
					return applifecycle.WorkerProgress{}, applifecycle.ErrEffectNotAuthorized
				}
				return p, nil
			}
			var saved func() error
			err := d.withServingHealth(ctx, read, claim, func(check func() error) error {
				saved = check
				if tc == "healthy" {
					return check()
				}
				name := target.Identity.Rebind.ActiveConfigFilename
				live, restart := r.live, r.files[name]
				switch tc {
				case "live":
					r.live = []byte("{}")
				case "restart":
					r.files[name] = []byte("{}")
				case "cancel":
					cancel()
				default:
					t.Fatal("entered worker without exact serving authority")
				}
				if check() == nil {
					t.Fatal("accepted drift")
				}
				r.live, r.files[name] = live, restart
				if check() == nil {
					t.Fatal("reused a refused check")
				}
				return nil
			})
			wantEntry := tc == "healthy" || tc == "live" || tc == "restart" || tc == "cancel"
			if (saved != nil) != wantEntry || (err == nil) != (tc == "healthy") {
				t.Fatalf("entered=%t err=%v", saved != nil, err)
			}
			before := len(r.requests)
			if saved != nil && (saved() == nil || len(r.requests) != before) {
				t.Fatal("used a health check outside the locks")
			}
			after, err := os.ReadFile(store.path)
			defer clear(after)
			if err != nil || !bytes.Equal(frozen, after) || len(r.effects) != 0 {
				t.Fatal("health changed the serving gateway")
			}
		})
	}
}
