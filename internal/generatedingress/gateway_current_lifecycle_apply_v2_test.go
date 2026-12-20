package generatedingress

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/jobs"
	runtimeprocess "github.com/hostd/hostd/internal/runtime/process"
)

type withdrawalExecutor struct {
	*gatewayCurrentPhysicalExecutor
	t       *testing.T
	after   func(int)
	loseAck int
}

func (r *withdrawalExecutor) Run(ctx context.Context, req runtimeprocess.CommandRequest) (runtimeprocess.CommandResult, error) {
	id := r.target.Resources.FinalContainer.ID
	if slices.Equal(req.Args, []string{"container", "cp", id + ":/config/.", "-"}) {
		var files []gatewayRebindCompositionArchiveFile
		for name, body := range r.files {
			files = append(files, gatewayRebindCompositionArchiveFile{name: name, body: body, mode: 0o644})
		}
		return runtimeprocess.CommandResult{Stdout: gatewayRebindCompositionArchive(r.t, files)}, nil
	}
	n := len(r.effects)
	result, err := r.gatewayCurrentPhysicalExecutor.Run(ctx, req)
	if err == nil && len(r.effects) == n+1 {
		if r.after != nil {
			r.after(n + 1)
		}
		if r.loseAck == n+1 {
			return runtimeprocess.CommandResult{}, errors.New("lost effect acknowledgment")
		}
	}
	return result, err
}

func withdrawalGatewayFixture(t *testing.T) (gatewayCurrentStateFixture, context.Context, gatewayCurrentRouteStateV2, string, string) {
	t.Helper()
	f := newGatewayCurrentStateFixture(t)
	m := f.manager
	prepareGatewayCurrentPublicManagerTest(m)
	legacy, state, neighbor, id := gatewayCurrentProjectionV2TwoAppFixture(t, f.baseline, gatewayCurrentRouteStateV2ForTest(t, f))
	legacy.Apps[id].Route.Endpoints[1].ContainerID = strings.Repeat("a", 64)
	state.Apps[id].Route.Endpoints[1].ContainerID = legacy.Apps[id].Route.Endpoints[1].ContainerID
	gatewayCurrentProjectionV2RefreshV1(t, &legacy)
	state.SourceV1.Digest = legacy.Digest
	gatewayCurrentProjectionV2Refresh(t, &state)
	f.baseline = legacy
	if err := f.store.installBaseline(f.baseline); err != nil {
		t.Fatal(err)
	}
	snapshot := gatewayCurrentRebindSnapshotForV2Test(f)
	m.options.RebindCurrentStateRepository = gatewayCurrentSelectionRepositoryFunc(
		func(context.Context) (appaccess.GatewayRebindRecoverySnapshot, error) { return snapshot, nil })
	ctx := gatewayCurrentV2TestScope(t, m)
	var err error
	m.workingDirectoryIdentity, err = os.Lstat(m.options.WorkingDirectory)
	if err != nil {
		t.Fatal(err)
	}
	gatewayCurrentInstallV2TestState(t, f.dataRoot, state)
	return f, ctx, state, neighbor, id
}

func TestGatewayCurrentLifecycleWithdrawalApply(t *testing.T) {
	f, ctx, state, neighbor, id := withdrawalGatewayFixture(t)
	m := f.manager
	repo := &gatewayWithdrawalTestRepository{progress: gatewayWithdrawalProgress(t, state, id, applifecycle.Restart)}
	claim, err := applifecycle.WorkerClaimFor(jobs.Job{ID: repo.progress.Operation.JobID, Attempt: 2, Status: string(jobs.Running)})
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := m.lockGateway(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unlock(); err != nil {
			t.Error(err)
		}
	}()
	plan, err := m.prepareGatewayWithdrawalLocked(ctx, repo, claim)
	if err != nil {
		t.Fatal(err)
	}
	target := gatewayCurrentPhysicalRuntimeTestTarget(t, f)
	active := target.Identity.Rebind.ActiveConfigFilename
	before := gatewayCurrentProjectionV2ConfigBytes(t, state)
	after := gatewayCurrentProjectionV2ConfigBytes(t, plan.Effective)
	start := func(t *testing.T) (gatewayWithdrawalDriver, *withdrawalExecutor) {
		t.Helper()
		repo.blocked = false
		m.options.RebindFenceCheck = func(context.Context) error { return nil }
		observer, runner := withdrawalTestObserver(t, f, target, state)
		r := &withdrawalExecutor{gatewayCurrentPhysicalExecutor: runner, t: t}
		m.runner = r
		return gatewayWithdrawalDriver{observer}, r
	}
	commands := gatewayCurrentPhysicalConfigCommands(target)
	check := func(t *testing.T, r *withdrawalExecutor, want ...int) {
		t.Helper()
		if !bytes.Equal(after, r.live) || !bytes.Equal(after, r.files[active]) || repo.retains != 1 {
			t.Fatal("missing physical withdrawal or repeated journal write")
		}
		if len(want) == 0 {
			if len(r.effects) != 0 {
				t.Fatal("repeated command on exact retry")
			}
			return
		}
		if len(r.effects) != len(want)+1 || len(r.effects[0]) != 4 || r.effects[0][1] != "cp" ||
			r.effects[0][3] != target.Resources.FinalContainer.ID+":/config/reconcile.json" {
			t.Fatalf("wrong effect count or staging target (%d)", len(r.effects))
		}
		for i, c := range want {
			if !slices.Equal(r.effects[i+1], commands[c]) {
				t.Fatalf("wrong command at %d", i+1)
			}
		}
	}
	t.Run("withdraw and repeat", func(t *testing.T) {
		d, r := start(t)
		if err := d.applyLocked(ctx, repo, claim, plan); err != nil {
			t.Fatalf("apply after %d effects: %v", len(r.effects), err)
		}
		check(t, r, 0, 2, 3, 1)
		r.effects = nil
		if err := d.applyLocked(ctx, repo, claim, plan); err != nil {
			t.Fatal(err)
		}
		check(t, r)
	})
	t.Run("only restart file stale", func(t *testing.T) {
		d, r := start(t)
		r.live = bytes.Clone(after)
		if err := d.applyLocked(ctx, repo, claim, plan); err != nil {
			t.Fatal(err)
		}
		check(t, r, 0, 2, 3)
	})
	for i, name := range []string{"copy", "validate", "stage", "move", "reload"} {
		t.Run("lost "+name, func(t *testing.T) {
			d, r := start(t)
			r.loseAck = i + 1
			if d.applyLocked(ctx, repo, claim, plan) == nil || len(r.effects) != i+1 {
				t.Fatalf("uncertain command advanced or never reached after %d effects", len(r.effects))
			}
			if !bytes.Equal(r.files[active], after) && !bytes.Equal(r.live, before) {
				t.Fatal("live switch preceded restart config")
			}
			r.loseAck = 0
			r.effects = nil
			if err := d.applyLocked(ctx, repo, claim, plan); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "move":
				check(t, r, 0, 1)
			case "reload":
				check(t, r)
			default:
				check(t, r, 0, 2, 3, 1)
			}
		})
	}
	t.Run("foreign plan and scope", func(t *testing.T) {
		d, r := start(t)
		forged := plan
		forged.Intent.WriterAttempt++
		if d.applyLocked(ctx, repo, claim, forged) == nil || d.applyLocked(context.Background(), repo, claim, plan) == nil || len(r.requests) != 0 {
			t.Fatal("invalid authority reached Docker")
		}
	})
	t.Run("neighbor failure", func(t *testing.T) {
		d, r := start(t)
		original := d.servingProbe
		d.servingProbe = func(c context.Context, a string, p uint16, h, path string) gatewayV2HostProbeResult {
			if h == neighbor+".rig.localhost" {
				return gatewayV2HostProbeResult{}
			}
			return original(c, a, p, h, path)
		}
		if d.applyLocked(ctx, repo, claim, plan) == nil || len(r.effects) != 0 {
			t.Fatal("unhealthy neighbor allowed commands")
		}
	})
	for _, tc := range []struct {
		name   string
		step   int
		change func(*withdrawalExecutor)
	}{
		{"stale after copy", 1, func(r *withdrawalExecutor) { repo.blocked = true }},
		{"lost fence after validation", 2, func(r *withdrawalExecutor) {
			m.options.RebindFenceCheck = func(context.Context) error { return errGatewayWithdrawalPlan }
		}},
		{"candidate replaced", 2, func(r *withdrawalExecutor) {
			r.files[gatewayCurrentPhysicalConfigFilename] = append(bytes.Clone(after), ' ')
		}},
		{"next replaced", 3, func(r *withdrawalExecutor) { r.files["active.next.json"] = bytes.Clone(before) }},
		{"restart write disappeared", 4, func(r *withdrawalExecutor) { r.files[active] = bytes.Clone(before) }},
		{"stale before reload", 4, func(r *withdrawalExecutor) { repo.blocked = true }},
		{"foreign live after move", 4, func(r *withdrawalExecutor) { r.live = []byte("{}") }},
		{"foreign gateway", 2, func(r *withdrawalExecutor) { r.container.ID = strings.Repeat("b", 64) }},
		{"neighbor drift", 3, func(r *withdrawalExecutor) {
			delete(r.endpoints, normalizeID(state.Apps[neighbor].Route.Endpoints[0].ContainerID))
		}},
		{"stale after reload", 5, func(r *withdrawalExecutor) { repo.blocked = true }},
		{"reload did not apply", 5, func(r *withdrawalExecutor) { r.live = bytes.Clone(before) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, r := start(t)
			r.after = func(step int) {
				if step == tc.step {
					tc.change(r)
				}
			}
			if d.applyLocked(ctx, repo, claim, plan) == nil || len(r.effects) != tc.step {
				t.Fatalf("unexpected progress after step %d, got %d effects", tc.step, len(r.effects))
			}
		})
	}
	t.Run("gateway restarted after move", func(t *testing.T) {
		d, r := start(t)
		r.after = func(n int) {
			if n == 4 {
				r.live = bytes.Clone(r.files[active])
			}
		}
		if d.applyLocked(ctx, repo, claim, plan) == nil || len(r.effects) != 4 {
			t.Fatal("unexpected live change was ignored")
		}
		r.effects = nil
		if err := d.applyLocked(ctx, repo, claim, plan); err != nil {
			t.Fatal(err)
		}
		check(t, r)
	})
	t.Run("stale before staging", func(t *testing.T) {
		d, r := start(t)
		probe := d.hostProbe
		d.hostProbe = func(c context.Context, a string, p uint16, h, path string) gatewayV2HostProbeResult {
			repo.blocked = true
			return probe(c, a, p, h, path)
		}
		if d.applyLocked(ctx, repo, claim, plan) == nil || len(r.effects) != 0 || !repo.blocked {
			t.Fatal("late stale worker staged a file")
		}
		matches, err := filepath.Glob(filepath.Join(m.options.WorkingDirectory, ".rig-caddy-v2-*.json"))
		if err != nil || len(matches) != 0 {
			t.Fatal("staging leaked a config")
		}
	})
	t.Run("unknown configurations", func(t *testing.T) {
		d, r := start(t)
		for _, bad := range [][]byte{[]byte("{}"), append([]byte(`{"apps":{},`), before[1:]...)} {
			r.live = bad
			r.files[active] = bytes.Clone(before)
			if d.applyLocked(ctx, repo, claim, plan) == nil || len(r.effects) != 0 {
				t.Fatal("foreign live configuration accepted")
			}
			r.live = bytes.Clone(after)
			r.files[active] = bad
			if d.applyLocked(ctx, repo, claim, plan) == nil || len(r.effects) != 0 {
				t.Fatal("foreign restart configuration accepted")
			}
		}
	})
	selection, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
	if err != nil || selection.V2 == nil || !reflect.DeepEqual(selection.V2.State, state) || repo.retains != 1 {
		t.Fatal("driver changed protected route or intent")
	}
}
