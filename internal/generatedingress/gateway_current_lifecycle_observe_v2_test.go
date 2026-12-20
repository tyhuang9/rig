package generatedingress

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
)

func TestGatewayCurrentLifecycleWithdrawalHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		truncated, empty bool
	}{
		{"root", "/", "", false, true}, {"api", "/api", "", false, true},
		{"api subtree", "/api/", "", false, true}, {"own error page", "/", "x", false, false},
		{"incomplete", "/api", "", true, false}, {"invalid path", "/other", "", false, false},
		{"incomplete challenge", gatewayV2ChallengePathPrefix + strings.Repeat("a", 64), "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path || r.Host != "test.rig.localhost" {
					t.Error("wrong path or host")
				}
				if tc.truncated {
					w.Header().Set("Content-Length", "20")
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			address := server.Listener.Addr().(*net.TCPAddr)
			got := probeGatewayV2HostResponse(context.Background(), address.IP.String(), uint16(address.Port), "test.rig.localhost", tc.path, true)
			if got.Responded != tc.empty || got.Body != "" || (tc.empty && (!got.Connected || got.Status != 404)) ||
				(tc.path == "/other" && got.Connected) {
				t.Fatal("incorrect empty fallback classification")
			}
			if tc.path == "/api" && probeGatewayV2HostStatus(context.Background(), address.IP.String(), uint16(address.Port), "test.rig.localhost", tc.path).Connected {
				t.Fatal("ordinary status probe accepted extra path")
			}
		})
	}
}

func withdrawalTestObserver(t *testing.T, f gatewayCurrentStateFixture, target gatewayCurrentPhysicalTarget,
	effective gatewayCurrentRouteStateV2,
) (gatewayWithdrawalObserver, *gatewayCurrentPhysicalExecutor) {
	t.Helper()
	port := f.history.Predecessor.Journal.Source.LocalHostPort
	r := newGatewayCurrentPhysicalExecutor(t, target, target.State, target.State, port)
	r.live = gatewayCurrentProjectionV2ConfigBytes(t, effective)
	r.files[target.Identity.Rebind.ActiveConfigFilename] = append([]byte(nil), r.live...)
	f.manager.options.HostPort, f.manager.runner = port, r
	d := newGatewayWithdrawalObserver(f.manager)
	d.preflight = func(profile gatewayProfileBinding) error {
		if profile != effective.Profile {
			return errGatewayWithdrawalPlan
		}
		return nil
	}
	d.hostProbe = func(_ context.Context, address string, p uint16, host, path string) gatewayV2HostProbeResult {
		if address == "127.0.0.1" && p == port {
			p = gatewayV2ContainerPort
		} else if address != effective.Profile.SelectedIPv4 {
			return gatewayV2HostProbeResult{}
		}
		listen := net.JoinHostPort(effective.Network.ContainerIPv4, strconv.Itoa(int(p)))
		return gatewayRebindCompositionConfigProbe(r.live, listen, host, path)
	}
	d.servingProbe = d.hostProbe
	d.containerProbe = func(ctx context.Context, id, address string, p uint16, host, challenge string) bool {
		return id == r.container.ID && address == effective.Network.ContainerIPv4 && host == effective.Profile.SelectedIPv4 &&
			exactGatewayV2HostChallenge(ctx, d.hostProbe, host, p, host, challenge)
	}
	return d, r
}

func TestGatewayCurrentLifecycleWithdrawalObserver(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	prepareGatewayCurrentPublicManagerTest(f.manager)
	legacy, state, neighbor, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	// The projection fixture uses the same synthetic ID as the terminal
	// gateway for its frontend. Real network members must be distinct.
	legacy.Apps[id].Route.Endpoints[1].ContainerID = strings.Repeat("a", 64)
	state.Apps[id].Route.Endpoints[1].ContainerID = legacy.Apps[id].Route.Endpoints[1].ContainerID
	gatewayCurrentProjectionV2RefreshV1(t, &legacy)
	state.SourceV1.Digest = legacy.Digest
	gatewayCurrentProjectionV2Refresh(t, &state)
	f.baseline = legacy
	f.manager.options.HostPort = f.history.Predecessor.Journal.Source.LocalHostPort
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	plan, err := gatewayCurrentWithdrawalPlanV2(state, gatewayWithdrawalProgress(t, state, id, applifecycle.Restart))
	if err != nil {
		t.Fatal(err)
	}
	after := plan.Effective
	token, err := gatewayCurrentPhysicalProbeTokenV2(after)
	if err != nil {
		t.Fatal(err)
	}
	dormant, err := gatewayCurrentDormantExpectationsV2(after)
	if err != nil || len(dormant) != 1 || dormant[0].LAN == nil {
		t.Fatal("missing LAN expectation")
	}
	local, lan := dormant[0], dormant[0].LAN
	neighborPort := after.Apps[neighbor].LAN.Raw.Port
	assignment := gatewayCurrentLANAssignmentV2(neighbor, *after.Apps[neighbor].LAN)
	neighborChallenge := gatewayV2LANAppChallenge(token, neighborPort, assignment)
	ctx := context.Background()
	t.Run("preserves serving neighbor", func(t *testing.T) {
		d, r := withdrawalTestObserver(t, f, target, after)
		if !d.matchesWithdrawal(ctx, target, after) || len(r.effects) != 0 {
			t.Fatal("exact withdrawal with running endpoints refused or issued effects")
		}
	})
	for _, tc := range []struct {
		name    string
		address string
		status  int
		want    bool
	}{
		{"neighbor returns own 404", "127.0.0.1", 404, true},
		{"neighbor local unavailable", "127.0.0.1", 502, false},
		{"neighbor LAN unavailable", state.Profile.SelectedIPv4, 503, false},
		{"neighbor LAN timeout", state.Profile.SelectedIPv4, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, r := withdrawalTestObserver(t, f, target, after)
			probe := d.servingProbe
			hit := false
			d.servingProbe = func(ctx context.Context, addr string, p uint16, host, path string) gatewayV2HostProbeResult {
				if addr == tc.address {
					hit = (addr == "127.0.0.1" && host == neighbor+".rig.localhost" && p == f.manager.options.HostPort) ||
						(addr == state.Profile.SelectedIPv4 && host == addr && p == neighborPort)
					return gatewayV2HostProbeResult{Connected: true, Responded: tc.status != 0, Status: tc.status}
				}
				return probe(ctx, addr, p, host, path)
			}
			if d.matchesWithdrawal(ctx, target, after) != tc.want || !hit || len(r.effects) != 0 {
				t.Fatal("ordinary serving route proof failed")
			}
		})
	}
	t.Run("all dormant with stopped endpoints", func(t *testing.T) {
		all := gatewayCurrentProjectionV2Dormant(t, after, neighbor, gatewayCurrentDesiredStoppedV2)
		d, r := withdrawalTestObserver(t, f, target, all)
		clear(r.endpoints)
		for _, network := range r.networks {
			for member := range network.Containers {
				if member != r.container.ID {
					delete(network.Containers, member)
				}
			}
		}
		if !d.matchesWithdrawal(ctx, target, all) || len(r.effects) != 0 {
			t.Fatal("dormant endpoints were required or an effect was issued")
		}
	})
	t.Run("retained endpoint cannot be gateway", func(t *testing.T) {
		invalid := cloneGatewayCurrentRouteStateV2(after)
		invalid.Apps[id].Route.Endpoints[1].ContainerID = target.Resources.FinalContainer.ID
		gatewayCurrentProjectionV2Refresh(t, &invalid)
		d, r := withdrawalTestObserver(t, f, target, invalid)
		if d.matchesWithdrawal(ctx, target, invalid) || len(r.requests) != 0 {
			t.Fatal("gateway identity reused by dormant target reached Docker")
		}
	})
	for name, change := range map[string]func(*gatewayCurrentPhysicalExecutor){
		"network member replaced": func(r *gatewayCurrentPhysicalExecutor) {
			network := r.networks[after.Apps[id].Route.Endpoints[1].NetworkName]
			network.Containers[r.container.ID] = network.Containers[after.Apps[id].Route.Endpoints[1].ContainerID]
		},
		"live still serving": func(r *gatewayCurrentPhysicalExecutor) { r.live = gatewayCurrentProjectionV2ConfigBytes(t, state) },
		"restart still serving": func(r *gatewayCurrentPhysicalExecutor) {
			r.files[target.Identity.Rebind.ActiveConfigFilename] = gatewayCurrentProjectionV2ConfigBytes(t, state)
		},
		"ambiguous restart": func(r *gatewayCurrentPhysicalExecutor) {
			r.files[target.Identity.Rebind.ActiveConfigFilename] = append([]byte(`{"apps":{},`), r.live[1:]...)
		},
		"ambiguous live":      func(r *gatewayCurrentPhysicalExecutor) { r.live = append([]byte(`{"apps":{},`), r.live[1:]...) },
		"lost target network": func(r *gatewayCurrentPhysicalExecutor) { r.detach(after.Apps[id].Route.Endpoints[0].NetworkName) },
		"lost neighbor":       func(r *gatewayCurrentPhysicalExecutor) { clear(r.endpoints) },
		"foreign publication": func(r *gatewayCurrentPhysicalExecutor) {
			r.containerRuntime.EffectivePortBindings["8080/tcp"][0]["HostIp"] = "0.0.0.0"
		},
		"other container": func(r *gatewayCurrentPhysicalExecutor) { r.container.ID = strings.Repeat("8", 64) },
		"paused gateway":  func(r *gatewayCurrentPhysicalExecutor) { r.containerRuntime.Paused = true },
	} {
		t.Run(name, func(t *testing.T) {
			d, r := withdrawalTestObserver(t, f, target, after)
			change(r)
			if d.matchesWithdrawal(ctx, target, after) || len(r.effects) != 0 {
				t.Fatal("invalid inventory accepted or issued effects")
			}
		})
	}
	for _, tc := range []struct {
		name, host, path string
		port             uint16
	}{
		{"local app challenge", local.LocalHost, gatewayV2ChallengePathPrefix + local.LocalAppChallenge, f.manager.options.HostPort},
		{"local root", local.LocalHost, "/", f.manager.options.HostPort},
		{"local API", local.LocalHost, "/api", f.manager.options.HostPort},
		{"LAN API subtree", state.Profile.SelectedIPv4, "/api/", lan.Port},
		{"LAN root", state.Profile.SelectedIPv4, "/", lan.Port},
		{"LAN app challenge", state.Profile.SelectedIPv4, gatewayV2ChallengePathPrefix + lan.LANAppChallenge, lan.Port},
		{"lost generic port", state.Profile.SelectedIPv4, gatewayV2ChallengePathPrefix + lan.GenericPortChallenge, lan.Port},
		{"lost neighbor local", neighbor + ".rig.localhost", gatewayV2ChallengePathPrefix + gatewayV2AppChallenge(token, neighbor), f.manager.options.HostPort},
		{"lost neighbor LAN", state.Profile.SelectedIPv4, gatewayV2ChallengePathPrefix + neighborChallenge, neighborPort},
		{"wrong host", "wrong.invalid", "/", lan.Port},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, r := withdrawalTestObserver(t, f, target, after)
			probe := d.hostProbe
			hit := false
			d.hostProbe = func(ctx context.Context, addr string, port uint16, host, path string) gatewayV2HostProbeResult {
				got := probe(ctx, addr, port, host, path)
				if port == tc.port && host == tc.host && path == tc.path && got.Connected {
					hit = true
					if got.Body == "" {
						got.Body = "unexpected"
					} else {
						got.Body = ""
					}
				}
				return got
			}
			if d.matchesWithdrawal(ctx, target, after) || !hit || len(r.effects) != 0 {
				t.Fatal("listener was not checked exactly")
			}
		})
	}
	for _, name := range []string{"loopback published", "lost container probe", "late drift", "cancelled", "listener down", "wrong status"} {
		t.Run(name, func(t *testing.T) {
			d, r := withdrawalTestObserver(t, f, target, after)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			probe := d.hostProbe
			hit := false
			d.hostProbe = func(ctx context.Context, addr string, port uint16, host, path string) gatewayV2HostProbeResult {
				got := probe(ctx, addr, port, host, path)
				if name == "loopback published" && addr == "127.0.0.1" && port == lan.Port {
					hit, got.Connected = true, true
				}
				if host == local.LocalHost && path == "/" {
					hit = true
					switch name {
					case "late drift":
						r.containerRuntime.RestartCount++
					case "cancelled":
						cancel()
					case "listener down":
						return gatewayV2HostProbeResult{}
					case "wrong status":
						got.Status = 200
					}
				}
				return got
			}
			if name == "lost container probe" {
				d.containerProbe = func(context.Context, string, string, uint16, string, string) bool { hit = true; return false }
			}
			if d.matchesWithdrawal(ctx, target, after) || !hit || len(r.effects) != 0 {
				t.Fatal("unverified withdrawal accepted or issued effects")
			}
		})
	}
}

func TestGatewayCurrentLifecycleWithdrawalObserverLocked(t *testing.T) {
	f := newGatewayCurrentStateFixture(t)
	m := f.manager
	prepareGatewayCurrentPublicManagerTest(m)
	if err := f.store.installBaseline(f.baseline); err != nil {
		t.Fatal(err)
	}
	snapshot := gatewayCurrentRebindSnapshotForV2Test(f)
	m.options.RebindCurrentStateRepository = gatewayCurrentSelectionRepositoryFunc(
		func(context.Context) (appaccess.GatewayRebindRecoverySnapshot, error) { return snapshot, nil })
	ctx := gatewayCurrentV2TestScope(t, m)
	state := gatewayCurrentRouteStateV2ForTest(t, f)
	id := gatewayCurrentRouteStateV2FirstApp(t, state)
	state = gatewayCurrentProjectionV2Dormant(t, state, id, gatewayCurrentDesiredStoppedV2)
	gatewayCurrentInstallV2TestState(t, f.dataRoot, state)
	repo := &gatewayWithdrawalTestRepository{retains: 1, progress: gatewayWithdrawalProgress(t, state, id, applifecycle.Start)}
	claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: repo.progress.Operation.JobID, Attempt: 2, Status: string(jobs.Running)})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := gatewayCurrentWithdrawalPlanV2(state, repo.progress)
	if err != nil {
		t.Fatal(err)
	}
	d, r := withdrawalTestObserver(t, f, gatewayCurrentPhysicalRuntimeTestTarget(t, f), plan.Effective)
	unlock, err := m.lockGateway(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unlock(); err != nil {
			t.Error(err)
		}
	}()
	forged := plan
	forged.Intent.WriterAttempt++
	if d.observeLocked(context.Background(), repo, claim, plan) == nil || d.observeLocked(ctx, repo, claim, forged) == nil || len(r.requests) != 0 {
		t.Fatal("missing scope or forged withdrawal reached Docker")
	}
	preflight := d.preflight
	d.preflight = func(gatewayProfileBinding) error { return errGatewayWithdrawalPlan }
	if d.observeLocked(ctx, repo, claim, plan) == nil || len(r.requests) != 0 {
		t.Fatal("changed interface reached Docker")
	}
	d.preflight = preflight
	if err := d.observeLocked(ctx, repo, claim, plan); err != nil {
		t.Fatalf("stopped baseline failed observation: %v", err)
	}
	driver := gatewayWithdrawalDriver{d}
	if err := driver.applyLocked(ctx, repo, claim, plan); err != nil || len(r.effects) != 0 {
		t.Fatalf("stopped observation issued commands or failed: %v", err)
	}
	old := r.live
	r.live = []byte("{}")
	if driver.applyLocked(ctx, repo, claim, plan) == nil || len(r.effects) != 0 {
		t.Fatal("observation-only drift was accepted or repaired")
	}
	r.live = old
	original := d.hostProbe
	d.hostProbe = func(ctx context.Context, addr string, port uint16, host, path string) gatewayV2HostProbeResult {
		m.options.RebindFenceCheck = func(context.Context) error { return errGatewayWithdrawalPlan }
		return original(ctx, addr, port, host, path)
	}
	if d.observeLocked(ctx, repo, claim, plan) == nil || m.options.RebindFenceCheck(ctx) == nil {
		t.Fatal("late exclusion failed to invalidate observation")
	}
	m.options.RebindFenceCheck = func(context.Context) error { return nil }
	d.hostProbe = func(ctx context.Context, addr string, port uint16, host, path string) gatewayV2HostProbeResult {
		repo.blocked = true
		return original(ctx, addr, port, host, path)
	}
	if d.observeLocked(ctx, repo, claim, plan) == nil || !repo.blocked || len(r.effects) != 0 || repo.retains != 1 {
		t.Fatal("lost claim accepted, issued effect or rewrote intent")
	}
}
