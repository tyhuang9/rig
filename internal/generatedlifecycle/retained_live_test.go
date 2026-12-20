//go:build live_docker

package generatedlifecycle

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/generatedimage"
	runtimeprocess "github.com/hostd/hostd/internal/runtime/process"
)

// Only the application network, images and containers use Docker. Gateway
// observations and the host capacity snapshot use the standard domain double.
func TestLiveRetainedRestartRecovery(t *testing.T) {
	if os.Getenv("RIG_RUN_LIVE_GENERATED_RUNTIME") != "1" {
		t.Skip("requires a disposable Linux Docker host")
	}
	if runtime.GOOS != "linux" || (os.Getenv("DOCKER_HOST") != "" && os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock") {
		t.Fatal("requires the local Linux Docker daemon")
	}
	binary, err := exec.LookPath("docker")
	if err != nil || !filepath.IsAbs(binary) {
		t.Fatal("Docker CLI unavailable")
	}
	d := &retainedDocker{t: t, binary: binary, config: t.TempDir()}
	f := newRetainedFixture(t, 2, applifecycle.Restart, applifecycle.BaselineRunning,
		&retainedDockerFixture{executable: binary, runner: d, image: d.image})
	runRetainedRestartRecovery(t, f)
}

func runRetainedRestartRecovery(t *testing.T, f *retainedAdapterFixture) {
	t.Helper()
	writeAdapterEffect(t, f, applifecycle.BoundaryWithdraw, "", applifecycle.EffectCommand, applifecycle.OutcomeRoutesAbsent)
	// The worker must see both stop intents before either target can change.
	for _, component := range f.operation.Pins.Components {
		beginAdapterEffect(t, f, applifecycle.BoundaryStop, component.Name, applifecycle.EffectCommand)
	}
	stops, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || stops.Boundary != applifecycle.BoundaryStop || len(stops.Missing) != 0 || len(stops.Pending) != 2 {
		t.Fatalf("incomplete retained stop roster: %v", err)
	}
	for _, component := range f.operation.Pins.Components {
		proof, err := f.adapter.Stop(f.ctx, f.claim, component.Name, 5*time.Second)
		if err != nil || proof.Outcome != applifecycle.OutcomeContainerStopped {
			t.Fatalf("stop %s: %v", component.Name, err)
		}
		observeAdapterProof(t, f, proof)
	}
	// Force a real SQL rollback after the first physical start. The next
	// attempt must recover it by inspection before starting its sibling.
	mustExec(t, f.db, `CREATE TEMP TRIGGER interrupt_start AFTER INSERT ON application_lifecycle_effect_receipts
		WHEN NEW.boundary='start' BEGIN SELECT RAISE(ABORT,'interrupted receipt'); END`)
	n, err := f.adapter.DispatchStarts(f.ctx, f.claim)
	if n != 0 || err == nil || !strings.Contains(err.Error(), "interrupted receipt") ||
		f.runner.countStart("api") != 1 || f.runner.countStart("web") != 0 {
		t.Fatalf("expected a failed receipt after the API start: committed=%d error=%v", n, err)
	}
	requireStartReceipts(t, f, 0)
	mustExec(t, f.db, `DROP TRIGGER interrupt_start`)
	mustExec(t, f.db, `UPDATE jobs SET attempt=attempt+1 WHERE id=?`, f.operation.JobID)
	job, err := f.jobs.Get(f.operation.JobID)
	if err != nil {
		t.Fatal(err)
	}
	f.claim, err = applifecycle.WorkerClaimFor(job)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.adapter.DispatchStarts(f.ctx, f.claim); n != 2 || err != nil {
		t.Fatalf("resume retained pair: committed=%d error=%v", n, err)
	}
	requireStartReceipts(t, f, 2)
	beginAdapterEffect(t, f, applifecycle.BoundaryHealth, "", applifecycle.EffectObservationOnly)
	health, err := f.adapter.Healthy(f.ctx, f.claim)
	if err != nil || health.Outcome != applifecycle.OutcomeHealthy {
		t.Fatalf("retained pair health: %v", err)
	}
	observeAdapterProof(t, f, health)
	progress, err := f.repo.ReadWorkerProgress(f.ctx, f.claim)
	if err != nil || progress.Boundary != applifecycle.BoundaryPublish || len(progress.Missing) != 1 {
		t.Fatalf("expected publication unstarted: %v", err)
	}
	for _, kind := range f.runner.kinds() {
		switch kind {
		case "container inspect", "network inspect", "container start", "container stop":
		default:
			t.Fatalf("unexpected lifecycle command: %s", kind)
		}
	}
	if f.runner.count("container stop") != 2 || f.runner.count("container start") != 2 ||
		f.runner.countStart("api") != 1 || f.runner.countStart("web") != 1 {
		t.Fatal("retained restart repeated or omitted a command")
	}
	t.Log("two pinned containers stopped, one receipt interrupted, two original IDs healthy after one start each, publication unstarted")
}

type retainedDocker struct {
	t              *testing.T
	binary, config string
}

// The domain double handles gateway calls. Restrict the fallback to the
// application commands required for this journey, with cleanup by returned
// full IDs only. No prune, label wildcard or name-based deletion.
func (d *retainedDocker) Run(ctx context.Context, req runtimeprocess.CommandRequest) (runtimeprocess.CommandResult, error) {
	kind := adapterCommandKind(req.Args)
	switch kind {
	case "image inspect", "network inspect", "network create", "container inspect", "container create", "container start", "container stop":
	default:
		return runtimeprocess.CommandResult{}, errors.New("unexpected retained Docker command")
	}
	result, err := (runtimeprocess.ExecRunner{}).Run(ctx, req)
	if err == nil && (kind == "container create" || kind == "network create") {
		id := strings.TrimSpace(string(result.Stdout))
		if result.StdoutTruncated || !fullRetainedID(id) {
			return result, errors.New("missing full Docker resource ID")
		}
		if kind == "container create" {
			d.cleanup("container", "rm", "--force", id)
		} else {
			d.cleanup("network", "rm", id)
		}
	}
	return result, err
}

func fullRetainedID(value string) bool {
	_, err := hex.DecodeString(value)
	return err == nil && len(value) == 64 && strings.ToLower(value) == value
}

func (d *retainedDocker) cleanup(args ...string) {
	d.t.Cleanup(func() {
		if err := d.command(30*time.Second, args...); err != nil {
			d.t.Errorf("disposable %s cleanup failed: %v", args[0], err)
		}
	})
}

func (d *retainedDocker) command(timeout time.Duration, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.binary, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "DOCKER_CONFIG=" + d.config, "HOME=" + d.config}
	cmd.Dir = d.config
	return cmd.Run()
}

func (d *retainedDocker) image(record adapterContainer) string {
	pin := record.pin
	t := d.t
	t.Helper()
	dir, file := retainedImageContext(t, pin.Name)
	iid := filepath.Join(t.TempDir(), "image.id")
	args := []string{"buildx", "build", "--load", "--network=none", "--iidfile", iid, "-f", file}
	for _, label := range []string{"io.rig.managed=generated-image", "io.rig.application=" + record.appID,
		"io.rig.release=" + record.releaseID, "io.rig.artifact=" + pin.ArtifactID, "io.rig.plan=" + record.planID,
		"io.rig.component=" + pin.Name, "io.rig.role=" + pin.Role, "io.rig.definition=" + pin.BuildDefinitionDigest} {
		args = append(args, "--label", label)
	}
	if err := d.command(3*time.Minute, append(args, dir)...); err != nil {
		t.Fatalf("build disposable %s: %v", pin.Name, err)
	}
	raw, err := os.ReadFile(iid)
	id := strings.TrimSpace(string(raw))
	if err != nil || !strings.HasPrefix(id, "sha256:") || !fullRetainedID(strings.TrimPrefix(id, "sha256:")) {
		t.Fatal("invalid disposable image ID")
	}
	d.cleanup("image", "rm", id)
	return id
}

func retainedImageContext(t *testing.T, component string) (string, string) {
	t.Helper()
	workspace := t.TempDir()
	path, body := "server.js", `require("node:http").createServer((req,res)=>res.end("api")).listen(8080,"0.0.0.0")`
	if component == "web" {
		path, body = "dist/index.html", "<p>Retained web</p>"
	}
	source := filepath.Join(workspace, "apps", component, path)
	if err := os.MkdirAll(filepath.Dir(source), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	dir, file, err := generatedimage.PrepareRetainedFixtureImage(t.Context(), workspace, t.TempDir(), component)
	if err != nil {
		t.Fatal(err)
	}
	return dir, file
}

func TestRetainedRestartRecoveryTranscript(t *testing.T) {
	// Drive the same fixture as live CI. Use distinct daemon-assigned IDs
	// so a stale placeholder in any pin fails ownership verification.
	runner := newRetainedAdapterRunner(nil, "", "", "", "")
	runner.absentError = retainedAdapterExitOne(t)
	f := newRetainedFixture(t, 2, applifecycle.Restart, applifecycle.BaselineRunning, &retainedDockerFixture{
		executable: filepath.Join(t.TempDir(), "docker"),
		runner:     runner,
		image: func(record adapterContainer) string {
			record.pin.ImageContentID = "sha256:" + retainedDigest(record.pin.Name+"-docker-image")
			record.pin.ContainerID = retainedDigest(record.pin.Name + "-docker-container")
			runner.components[record.pin.ContainerID] = &record
			return record.pin.ImageContentID
		},
	})
	runRetainedRestartRecovery(t, f)
}

func TestRetainedRestartImageInputs(t *testing.T) {
	for _, name := range []string{"api", "web"} {
		dir, file := retainedImageContext(t, name)
		recipe, err := os.ReadFile(file)
		if err != nil || !strings.Contains(string(recipe), "FROM node:20-bookworm-slim@sha256:") ||
			!strings.Contains(string(recipe), `ENTRYPOINT ["/usr/local/bin/rig-entrypoint"]`) ||
			strings.Contains(string(recipe), "type=secret") {
			t.Fatal("expected a pinned prebuilt runtime without build secrets")
		}
		path := "apps/api/server.js"
		if name == "web" {
			path = "apps/web/dist/index.html"
		}
		for _, input := range []string{"rig/rig-entrypoint", "rig/rig-static", "rig/rig-static.mjs", "source/" + path} {
			if data, err := os.ReadFile(filepath.Join(dir, input)); err != nil || len(data) == 0 {
				t.Fatalf("missing fixture input %s: %v", input, err)
			}
		}
	}
}

func TestRetainedRestartResourceIDs(t *testing.T) {
	id := strings.Repeat("a", 64)
	if !fullRetainedID(id) {
		t.Fatal("full ID rejected")
	}
	for _, bad := range []string{"", id[:12], id + "0", "sha256:" + id, strings.ToUpper(id), strings.Repeat("g", 64)} {
		if fullRetainedID(bad) {
			t.Fatal("unsafe cleanup identifier accepted")
		}
	}
}
