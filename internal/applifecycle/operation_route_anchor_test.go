package applifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/hostd/hostd/internal/database"
)

func lifecycleRouteAnchorForTest(kind string, generation int64) AppRouteAnchor {
	a := AppRouteAnchor{
		Version: RouteAnchorVersionV2, ProtectedFormatVersion: 2,
		SelectedLineageKind: kind, SelectedLineageGeneration: generation,
		SelectedLineageOperationID: "886e6ac0-eee1-4cff-b7a1-a45d030a9182",
		OriginDigest:               strings.Repeat("a", 64), TargetRecordDigest: strings.Repeat("b", 64),
	}
	if kind == "gateway_upgrade" {
		a.SelectedLineageJournalDigest = strings.Repeat("c", 64)
	} else {
		a.SelectedLineageTerminalDigest = strings.Repeat("d", 64)
	}
	return a
}

func TestApplicationLifecycleRouteAnchorHistoricalUpgrade(t *testing.T) {
	ctx := context.Background()
	f := newHistoricalOperationFixture(t, 2)
	f.pins.Route.SelectedLineageKind = "gateway_upgrade"
	req := f.request(Restart, BaselineRunning, "historical-route", 0)
	accepted, err := f.repo.Accept(ctx, f.jobs, req, f.pins)
	if err != nil || !accepted.Created {
		t.Fatalf("schema 041 acceptance: %v", err)
	}
	read := func() string {
		t.Helper()
		var raw, digest string
		if err := f.db.QueryRow("SELECT pins_json,pins_digest FROM application_lifecycle_operations WHERE job_id=?",
			accepted.Operation.JobID).Scan(&raw, &digest); err != nil {
			t.Fatal(err)
		}
		if digest != accepted.Operation.PinsDigest || digest != fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) {
			t.Fatal("historical pins digest changed")
		}
		return raw
	}
	before := read()
	a := f.pins.Route
	want := fmt.Sprintf(`"route":{"selectedLineageKind":"gateway_upgrade","selectedLineageGeneration":1,"selectedLineageOperationId":%q,"selectedLineageTerminalDigest":%q,"protectedFormatVersion":2,"targetRecordDigest":%q}}`,
		a.SelectedLineageOperationID, a.SelectedLineageTerminalDigest, a.TargetRecordDigest)
	if !strings.HasSuffix(before, want) {
		t.Fatal("legacy route encoding changed")
	}
	for range 2 {
		if err := database.Migrate(f.db); err != nil {
			t.Fatal(err)
		}
		if read() != before {
			t.Fatal("migration rewrote historical operation pins")
		}
		replayed, err := f.repo.Accept(ctx, f.jobs, req, GeneratedLifecyclePinsV1{})
		if err != nil || replayed.Created || replayed.Operation.JobID != accepted.Operation.JobID ||
			replayed.Operation.Pins.Route != a || replayed.Operation.PinsDigest != accepted.Operation.PinsDigest {
			t.Fatalf("historical replay: %v", err)
		}
	}
}

func TestApplicationLifecycleRouteAnchorAcceptance(t *testing.T) {
	for _, a := range []AppRouteAnchor{
		lifecycleRouteAnchorForTest("gateway_upgrade", 0),
		lifecycleRouteAnchorForTest("gateway_upgrade", 42),
		lifecycleRouteAnchorForTest("gateway_rebind", math.MaxInt64),
	} {
		t.Run(fmt.Sprintf("%s_%d", a.SelectedLineageKind, a.SelectedLineageGeneration), func(t *testing.T) {
			ctx := context.Background()
			f := newOperationFixture(t, 2)
			f.pins.Route = a
			req := f.request(Restart, BaselineRunning, "current-route", 0)
			accepted, err := f.repo.Accept(ctx, f.jobs, req, f.pins)
			if err != nil || !accepted.Created || accepted.Operation.Pins.Route != a {
				t.Fatalf("accept route: %v", err)
			}
			replayed, err := f.repo.Accept(ctx, f.jobs, req, GeneratedLifecyclePinsV1{})
			if err != nil || replayed.Created || replayed.Operation.Pins.Route != a ||
				replayed.Operation.PinsDigest != accepted.Operation.PinsDigest || replayed.Operation.JobID != accepted.Operation.JobID {
				t.Fatalf("replay route: %v", err)
			}
		})
	}
}

func TestApplicationLifecycleRouteAnchorRefusal(t *testing.T) {
	ctx := context.Background()
	f := newOperationFixture(t, 1)
	req := f.request(Restart, BaselineRunning, "invalid-route", 0)
	job := insertOperationJob(t, f, req)
	tx, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	p := f.pins
	if _, err := tx.Exec("INSERT INTO application_lifecycle_operation_components(job_id,ordinal,component_name) VALUES(?,0,?)",
		job.ID, p.Components[0].Name); err != nil {
		t.Fatal(err)
	}
	if _, created, err := f.repo.AuthorTransition(ctx, tx, AuthorRequest{
		ApplicationID: f.appID, JobID: job.ID, Action: req.Action, ActorID: f.actorID, ExpectedRevision: 0,
	}); err != nil || !created {
		t.Fatalf("author transition: %v", err)
	}
	// Supply a matching digest even for malformed input. Exercise SQLite
	// independently of canonicalPins, with a valid insert as a positive control.
	insert := func(raw string) error {
		_, err := tx.Exec(`INSERT INTO application_lifecycle_operations(
			job_id,app_id,desired_revision,expected_revision,action,actor_id,idempotency_key,
			version,runtime_strategy,baseline_disposition,deployment_id,active_generation,release_id,slot,
			plan_revision_id,plan_revision_number,configuration_revision_id,configuration_revision_number,
			configuration_format,pins_json,pins_digest,created_at
		) VALUES(?,?,1,0,?,?,?,1,'generated_node',?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			job.ID, f.appID, req.Action, req.ActorID, req.IdempotencyKey, p.BaselineDisposition,
			p.DeploymentID, p.ActiveGeneration, p.ReleaseID, p.Slot, p.PlanRevision.ID, p.PlanRevision.Number,
			p.Configuration.RevisionID, p.Configuration.RevisionNumber, p.Configuration.FormatVersion,
			raw, fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), operationStamp())
		return err
	}
	refuse := func(t *testing.T, raw string) {
		t.Helper()
		var decoded GeneratedLifecyclePinsV1
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
		if err := decodeCanonical([]byte(raw), &decoded, func() ([]byte, string, error) {
			return canonicalPins(decoded)
		}, digest); err == nil {
			t.Fatal("invalid route accepted on canonical read")
		}
		if err := insert(raw); err == nil || !strings.Contains(err.Error(), "invalid application lifecycle operation") {
			t.Fatalf("expected SQL route refusal, got %v", err)
		}
	}
	upgrade := lifecycleRouteAnchorForTest("gateway_upgrade", 0)
	rebind := lifecycleRouteAnchorForTest("gateway_rebind", 1)
	for name, change := range map[string]func(*AppRouteAnchor){
		"unknown version":    func(a *AppRouteAnchor) { a.Version = 3 },
		"legacy with origin": func(a *AppRouteAnchor) { *a = rebind; a.Version = 0 },
		"legacy with journal": func(a *AppRouteAnchor) {
			*a = f.pins.Route
			a.SelectedLineageJournalDigest = upgrade.SelectedLineageJournalDigest
		},
		"negative upgrade": func(a *AppRouteAnchor) { a.SelectedLineageGeneration = -1 },
		"zero rebind":      func(a *AppRouteAnchor) { *a = rebind; a.SelectedLineageGeneration = 0 },
		"foreign kind":     func(a *AppRouteAnchor) { a.SelectedLineageKind = "local" },
		"legacy format":    func(a *AppRouteAnchor) { a.ProtectedFormatVersion = 1 },
		"absent origin":    func(a *AppRouteAnchor) { a.OriginDigest = "" },
		"invalid origin":   func(a *AppRouteAnchor) { a.OriginDigest = strings.Repeat("F", 64) },
		"invalid target":   func(a *AppRouteAnchor) { a.TargetRecordDigest = "short" },
		"operation":        func(a *AppRouteAnchor) { a.SelectedLineageOperationID = strings.ToUpper(a.SelectedLineageOperationID) },
		"mixed upgrade":    func(a *AppRouteAnchor) { a.SelectedLineageTerminalDigest = rebind.SelectedLineageTerminalDigest },
		"mixed rebind": func(a *AppRouteAnchor) {
			*a = rebind
			a.SelectedLineageJournalDigest = upgrade.SelectedLineageJournalDigest
		},
		"wrong proof":     func(a *AppRouteAnchor) { *a = rebind; a.SelectedLineageKind = "gateway_upgrade" },
		"missing proof":   func(a *AppRouteAnchor) { a.SelectedLineageJournalDigest = "" },
		"invalid journal": func(a *AppRouteAnchor) { a.SelectedLineageJournalDigest = strings.Repeat("g", 64) },
		"invalid receipt": func(a *AppRouteAnchor) { *a = rebind; a.SelectedLineageTerminalDigest = "short" },
	} {
		t.Run(name, func(t *testing.T) {
			pins := p
			pins.Route = upgrade
			change(&pins.Route)
			if _, _, err := canonicalPins(pins); !errors.Is(err, ErrInvalidPins) {
				t.Fatalf("canonical pins error=%v", err)
			}
			raw, err := json.Marshal(pins)
			if err != nil {
				t.Fatal(err)
			}
			refuse(t, string(raw))
		})
	}
	p.Route = upgrade
	body, _, err := canonicalPins(p)
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]string{
		"duplicate":     {`"originDigest":`, `"version":2,"originDigest":`},
		"foreign field": {`"originDigest":`, `"otherDigest":`},
		"null evidence": {`"originDigest":`, `"selectedLineageTerminalDigest":null,"originDigest":`},
		"overflow":      {`"selectedLineageGeneration":0`, `"selectedLineageGeneration":9223372036854775808`},
		"boolean":       {`"selectedLineageGeneration":0`, `"selectedLineageGeneration":false`},
		"embedded NUL":  {upgrade.OriginDigest, upgrade.OriginDigest + `\u0000suffix`},
	} {
		t.Run(name, func(t *testing.T) {
			raw := strings.Replace(string(body), pair[0], pair[1], 1)
			if raw == string(body) {
				t.Fatal("mutation missed route")
			}
			refuse(t, raw)
		})
	}
	if err := insert(string(body)); err != nil {
		t.Fatalf("valid SQL control: %v", err)
	}
}
