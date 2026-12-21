//go:build linux || windows

package generatedingress

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/hostd/hostd/internal/appaccess"
	"github.com/hostd/hostd/internal/applifecycle"
	"github.com/hostd/hostd/internal/controllerowner"
	"github.com/hostd/hostd/internal/database"
	"github.com/hostd/hostd/internal/generatedroute"
	"github.com/hostd/hostd/internal/jobs"
	"github.com/hostd/hostd/internal/runtime/deploymenteffects"
)

type interruptedWithdrawalJournal struct {
	*applifecycle.Repository
	interrupted bool
}

func (j *interruptedWithdrawalJournal) CommitWithdrawal(ctx context.Context, claim applifecycle.WorkerClaim, observation applifecycle.WithdrawalObservation) error {
	err := j.Repository.CommitWithdrawal(ctx, claim, observation)
	j.interrupted = err != nil && strings.Contains(err.Error(), "interrupt receipt")
	return err
}

func (j *interruptedWithdrawalJournal) CommitPublication(ctx context.Context, claim applifecycle.WorkerClaim, observation applifecycle.PublicationObservation) error {
	err := j.Repository.CommitPublication(ctx, claim, observation)
	j.interrupted = err != nil && strings.Contains(err.Error(), "interrupt publish")
	return err
}

// Keep only the simulated Docker engine alive across attempts. Reopen the
// database and reacquire both owner and effects leases. A connection-local
// trigger aborts the first receipt after the protected route has changed.
func TestGatewayCurrentLifecycleWithdrawalRecordSQLiteReopen(t *testing.T) {
	predecessor := newGatewayRebindPredecessorFixtureWithEndpointLANApproverAndCompletion(t, false, '3', uuid.NewString(), false, false)
	predecessor.seeded.complete(t)
	pins := generatedRoutePredecessorLifecyclePins(t, predecessor.seeded.owner, predecessor.seeded.head)
	f, input, driver := newGatewayRebindCompositionFromPredecessor(t, predecessor)
	result, err := f.manager.commitGatewayRebindWithDriver(context.Background(), f.repository, input, driver)
	if err != nil || result.FinalPhase != appaccess.GatewayRebindCommitted || !result.FenceReleased {
		t.Fatalf("commit rebind: %v", err)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	r := driver.runner
	effects := len(r.effects)
	appID := f.migration.guarded.appID
	var jobID, path string
	var frozen []byte
	var stop, start applifecycle.Intent
	var finished applifecycle.WorkerClaim
	defer func() { clear(frozen) }()
	for attempt := 1; attempt <= 11; attempt++ {
		func() {
			m := freshGatewayRebindRecoveryManager(f.manager)
			ctx := context.Background()
			lease, err := controllerowner.Acquire(ctx, m.options.WorkingDirectory)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := lease.Close(); err != nil {
					t.Error(err)
				}
			}()
			db, err := database.OpenForGeneratedDomain(ctx, m.options.DataRoot, lease)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			}()
			repo, access, service := applifecycle.New(db), appaccess.New(db), jobs.New(db)
			m.options.RebindCurrentStateRepository = access
			m.options.RebindFenceCheck = access.CheckGatewayRebindFence
			scope, release, err := deploymenteffects.AcquireScoped(ctx, m.options.WorkingDirectory)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := release(); err != nil {
					t.Error(err)
				}
			}()
			ctx = deploymenteffects.WithScope(ctx, scope)
			if attempt == 1 {
				func() {
					unlock, err := m.lockGateway(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := unlock(); err != nil {
							t.Error(err)
						}
					}()
					selected, _, err := m.readGatewayCurrentProtectedSelectionLocked(ctx)
					if err != nil || selected.Legacy == nil || selected.Legacy.Kind != gatewayCurrentSelectionRebind {
						t.Fatalf("rebind selection: %v", err)
					}
					authority, err := readGatewayCurrentV2PromotionAuthority(ctx, gatewayCurrentV2SQLitePromotionRepository{access: access, lifecycle: repo}, *selected.Legacy)
					if err != nil {
						t.Fatal(err)
					}
					state, err := gatewayCurrentV2BaselineFor(*selected.Legacy, authority)
					if err != nil {
						t.Fatal(err)
					}
					gatewayCurrentInstallV2TestState(t, m.options.DataRoot, state)
					store, err := newGatewayCurrentRouteStateV2StoreForOrigin(m.options.DataRoot, state.Lineage, gatewayCurrentRouteOriginForStateV2(state))
					if err != nil {
						t.Fatal(err)
					}
					path = store.path
					pins.Route, err = m.readGatewayLifecycleRouteAnchorLocked(ctx, appID, pins)
					if err != nil {
						t.Fatal(err)
					}
				}()
				accepted, err := repo.Accept(ctx, service, applifecycle.LifecycleRequest{
					ApplicationID: appID, ActorID: f.migration.guarded.actorID, Action: applifecycle.Restart, IdempotencyKey: "withdraw-rebind-resume",
				}, pins)
				if err != nil || !accepted.Created {
					t.Fatalf("accept: %v", err)
				}
				jobID = accepted.Operation.JobID
				if _, err := db.Exec(`CREATE TEMP TRIGGER interrupt_withdraw BEFORE INSERT ON application_lifecycle_effect_receipts
					WHEN NEW.boundary='withdraw' BEGIN SELECT RAISE(ABORT, 'interrupt receipt'); END`); err != nil {
					t.Fatal(err)
				}
			}
			d := gatewayWithdrawalDriver{newGatewayWithdrawalObserver(m)}
			d.preflight = func(gatewayProfileBinding) error { return nil }
			d.hostProbe, d.containerProbe, d.servingProbe = r.hostProbe, r.containerProbe, r.hostProbe
			if attempt == 11 {
				// Lose the terminal acknowledgment and reacquire the controller.
				// Historical verification must not require a new worker attempt.
				receipt, err := repo.ReadCompletion(ctx, finished)
				if err != nil || receipt.WriterAttempt != 10 || receipt.Outcome != applifecycle.OutcomeCompleteRunning {
					t.Fatalf("completion readback: %v", err)
				}
				job, err := service.Get(jobID)
				if err != nil || job.Status != string(jobs.Succeeded) || job.Attempt != 10 || job.Progress != 100 {
					t.Fatalf("job readback: %v", err)
				}
				data, err := os.ReadFile(path)
				defer clear(data)
				if err != nil || !bytes.Equal(data, frozen) || len(r.effects) != effects+10 {
					t.Fatal("completion changed gateway")
				}
				testStartOnServingRoute(t, ctx, m, db, d, applifecycle.LifecycleRequest{
					ApplicationID: appID, ActorID: f.migration.guarded.actorID, Action: applifecycle.Start,
					IdempotencyKey: "already-serving-start", ExpectedDesiredRevision: 1,
				}, pins, finished, path, frozen)
				if len(r.effects) != effects+10 {
					t.Fatal("already serving Start issued gateway commands")
				}
				return
			}
			if _, err := db.Exec("UPDATE jobs SET status='running',phase='running',attempt=attempt+1 WHERE id=?", jobID); err != nil {
				t.Fatal(err)
			}
			job, err := service.Get(jobID)
			if err != nil {
				t.Fatal(err)
			}
			claim, err := applifecycle.WorkerClaimFor(job)
			if err != nil || claim.Attempt() != attempt {
				t.Fatalf("worker attempt: %v", err)
			}
			if attempt < 3 {
				journal := &interruptedWithdrawalJournal{Repository: repo}
				interrupted := errors.New("lost worker at stop handoff")
				entered := false
				withdrawErr := d.withStopGateway(ctx, journal, claim, func(check func() error) error {
					entered = true
					if err := check(); err != nil {
						return err
					}
					return interrupted
				})
				progress, err := repo.ReadWorkerProgress(ctx, claim)
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				defer clear(data)
				if len(r.effects) != effects+5 {
					t.Fatalf("attempt %d issued cumulative %d effects, boundary %s, withdrawal error %v", attempt, len(r.effects)-effects, progress.Boundary, withdrawErr)
				}
				if attempt == 1 {
					if entered || !journal.interrupted || withdrawErr == nil || progress.Boundary != applifecycle.BoundaryWithdraw || len(progress.Pending) != 1 {
						t.Fatalf("receipt interruption=%t did not leave one intent", journal.interrupted)
					}
					frozen = bytes.Clone(data)
				} else if !entered || !errors.Is(withdrawErr, interrupted) || progress.Boundary != applifecycle.BoundaryStop || len(progress.Missing) != 1 || !bytes.Equal(frozen, data) {
					t.Fatalf("read-only recovery did not advance to stop: %v", withdrawErr)
				}
				var intents, receipts int
				if err := db.QueryRow(`SELECT
				(SELECT count(*) FROM application_lifecycle_effect_intents WHERE job_id=? AND writer_attempt=1),
				(SELECT count(*) FROM application_lifecycle_effect_receipts WHERE job_id=? AND writer_attempt=2)`, jobID, jobID).Scan(&intents, &receipts); err != nil || intents != 1 || receipts != attempt-1 {
					t.Fatalf("unexpected journal: %v", err)
				}

				return
			}
			// Reopen with a new owner after the cancelled attempt. The gateway
			// fixture simulates the two component receipts, leaving Docker
			// dispatch and its census checks to the worker suite.
			if attempt == 10 {
				// Keep physical roster observation in the worker suite. The real
				// gateway driver and SQL writer must only observe and commit.
				observations := 0
				err := d.complete(ctx, repo, claim, func() (string, error) {
					observations++
					return strings.Repeat("a", 64), nil
				})
				if err != nil || observations != 2 || len(r.effects) != effects+10 {
					t.Fatalf("complete observations=%d gateway effects=%d err=%v", observations, len(r.effects)-effects, err)
				}
				finished = claim
				return
			}
			if attempt >= 8 {
				if attempt == 8 {
					p, err := repo.ReadStartDeliveryProgress(ctx, claim)
					if err != nil || p.Boundary != applifecycle.BoundaryHealth || len(p.Missing) != 1 {
						t.Fatalf("health recovery: %v", err)
					}
					tx, err := db.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					health, created, err := repo.BeginBoundaryTx(ctx, tx, claim, p.Operation, p.Missing[0])
					if err != nil || !created {
						t.Fatalf("retain health: %v", err)
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
					recordGatewayTestComponent(t, ctx, db, repo, claim, health, applifecycle.OutcomeHealthy)
					r.publicationEndpoints = make(map[generatedroute.RouteEndpoint]bool)
					for _, endpoint := range r.predecessorState.Apps[appID].Route.Endpoints {
						r.publicationEndpoints[endpoint] = true
					}
					if _, err := db.Exec(`CREATE TEMP TRIGGER interrupt_publish BEFORE INSERT ON application_lifecycle_effect_receipts
						WHEN NEW.boundary='publish' BEGIN SELECT RAISE(ABORT, 'interrupt publish'); END`); err != nil {
						t.Fatal(err)
					}
				}
				journal := &interruptedWithdrawalJournal{Repository: repo}
				publishErr := d.publish(ctx, journal, claim, func() error { return nil })
				p, err := repo.ReadWorkerProgress(ctx, claim)
				if err != nil || len(r.effects) != effects+10 {
					t.Fatalf("publish attempt %d: %d total effects, err=%v read=%v", attempt, len(r.effects)-effects, publishErr, err)
				}
				data, err := os.ReadFile(path)
				defer clear(data)
				if err != nil {
					t.Fatal(err)
				}
				if attempt == 8 {
					intent, err := p.PendingPublication()
					if !journal.interrupted || publishErr == nil || err != nil || intent.WriterAttempt != 8 || bytes.Equal(frozen, data) {
						t.Fatalf("publish interruption missing: %v / %v", err, publishErr)
					}
					clear(frozen)
					frozen = bytes.Clone(data)
				} else {
					if publishErr != nil || p.Boundary != applifecycle.BoundaryComplete || len(p.Missing) != 1 || p.Complete || !bytes.Equal(frozen, data) {
						t.Fatalf("publish observation-only retry: %v", publishErr)
					}
					var writer, observer int
					if err := db.QueryRow(`SELECT i.writer_attempt,r.writer_attempt FROM application_lifecycle_effect_intents i
						JOIN application_lifecycle_effect_receipts r ON r.job_id=i.job_id AND r.boundary=i.boundary
						WHERE i.job_id=? AND i.boundary='publish'`, jobID).Scan(&writer, &observer); err != nil || writer != 8 || observer != 9 {
						t.Fatalf("publish journal: %d %d %v", writer, observer, err)
					}
				}
				return
			}
			if attempt >= 5 {
				if attempt == 5 {
					if _, err := repo.ReadStartDeliveryProgress(ctx, claim); err == nil {
						t.Fatal("accepted missing stop receipt")
					}
					recordGatewayTestComponent(t, ctx, db, repo, claim, stop, applifecycle.OutcomeContainerStopped)
				}
				entered := false
				err := d.withDormantGateway(ctx, startDelivery(repo), claim, func(check func() error) error {
					entered = true
					if attempt == 5 {
						if err := repo.RetainStartRoster(ctx, claim); err != nil {
							return err
						}
					}
					p, err := repo.ReadStartDeliveryProgress(ctx, claim)
					if err != nil {
						return err
					}
					withdrawal, err := p.StartWithdrawal()
					if err != nil || withdrawal.WriterAttempt != 1 {
						t.Fatalf("lost withdrawal: %v", err)
					}
					if attempt == 7 {
						if p.Boundary != applifecycle.BoundaryHealth || len(p.Missing) != 1 || len(p.Pending) != 0 {
							t.Fatal("expected unstarted health")
						}
						if _, err := db.Exec("UPDATE jobs SET phase='cancelling' WHERE id=?", jobID); err != nil {
							t.Fatal(err)
						}
						return check()
					}
					if p.Boundary != applifecycle.BoundaryStart || len(p.Pending) != 1 || p.Pending[0].WriterAttempt != 5 {
						t.Fatal("missing original start intent")
					}
					if attempt == 5 {
						start = p.Pending[0]
					} else {
						if p.Pending[0] != start {
							t.Fatal("start intent changed across retry")
						}
						recordGatewayTestComponent(t, ctx, db, repo, claim, start, applifecycle.OutcomeContainerRunning)
					}
					return check()
				})
				if !entered || (err != nil) != (attempt == 7) {
					t.Fatalf("startup handoff attempt %d: %v", attempt, err)
				}
				data, err := os.ReadFile(path)
				defer clear(data)
				if err != nil || !bytes.Equal(frozen, data) || len(r.effects) != effects+5 {
					t.Fatal("startup changed gateway")
				}
				return
			}
			// Attempt three resumes after withdrawal but before retaining stops.
			// Attempt four must see that roster under a new worker and owner.
			if _, err := repo.ReadWithdrawalProgress(ctx, claim); err == nil {
				t.Fatal("receipt allowed withdrawal again")
			}
			cancelled := false
			checkErr := d.withStopGateway(ctx, repo, claim, func(recheck func() error) error {
				if err := repo.RetainStopRoster(ctx, claim); err != nil {
					return err
				}
				if err := recheck(); err != nil {
					return err
				}
				p, err := repo.ReadStopProgress(ctx, claim)
				if err != nil || len(p.Missing) != 0 || len(p.Pending) != 1 {
					t.Fatalf("stop roster: %v", err)
				}
				intent, err := p.StopWithdrawal()
				if err != nil || intent.WriterAttempt != 1 || p.Pending[0].WriterAttempt != 3 {
					t.Fatalf("withdrawal identity: %v", err)
				}
				if attempt == 3 {
					stop = p.Pending[0]
					return nil
				}
				if p.Pending[0] != stop {
					t.Fatal("replaced pending stop")
				}
				if _, err := db.Exec("UPDATE jobs SET phase='cancelling' WHERE id=?", jobID); err != nil {
					t.Fatal(err)
				}
				cancelled = true
				return recheck()
			})
			if (attempt == 3 && checkErr != nil) || (attempt == 4 && (!cancelled || checkErr == nil)) || stop.WriterAttempt != 3 {
				t.Fatalf("stop check attempt %d: %v", attempt, checkErr)
			}
			var receipts int
			if err := db.QueryRow("SELECT count(*) FROM application_lifecycle_effect_receipts WHERE job_id=? AND boundary='stop'", jobID).Scan(&receipts); err != nil || receipts != 0 {
				t.Fatalf("unexpected stop receipt: %v", err)
			}
			data, err := os.ReadFile(path)
			defer clear(data)
			if err != nil || !bytes.Equal(frozen, data) || len(r.effects) != effects+5 {
				t.Fatal("stop gate changed gateway")
			}
		}()
	}
}

func recordGatewayTestComponent(t *testing.T, ctx context.Context, db *sql.DB, repo *applifecycle.Repository,
	claim applifecycle.WorkerClaim, intent applifecycle.Intent, outcome applifecycle.Outcome,
) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	request := intent.Request
	receipt, created, err := repo.ObserveBoundaryTx(ctx, tx, claim, intent, applifecycle.EffectProofV1{
		Version: 1, OperationID: intent.JobID, ApplicationID: request.ApplicationID, DesiredRevision: request.DesiredRevision,
		Boundary: request.Boundary, ComponentName: request.ComponentName, Outcome: outcome,
		IntentDigest: intent.RequestDigest, EvidenceDigest: strings.Repeat("e", 64), PinsDigest: request.PinsDigest,
	})
	if err != nil || !created || receipt.WriterAttempt != claim.Attempt() {
		t.Fatalf("component receipt: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Admit a new revision against the preceding Restart's recorded publication.
// The gateway runner and component probes are simulated. SQL and files are real.
func testStartOnServingRoute(t *testing.T, ctx context.Context, m *Manager, db *sql.DB,
	d gatewayWithdrawalDriver, request applifecycle.LifecycleRequest, pins applifecycle.GeneratedLifecyclePinsV1,
	finished applifecycle.WorkerClaim, path string, frozen []byte,
) {
	t.Helper()
	repo, service := applifecycle.New(db), jobs.New(db)
	var jobID string
	err := func() error {
		unlock, err := m.lockGateway(ctx)
		if err != nil {
			return err
		}
		defer func() {
			if err := unlock(); err != nil {
				t.Error(err)
			}
		}()
		pins.Route = applifecycle.AppRouteAnchor{}
		anchor, err := m.readGatewayLifecycleRouteAnchorLocked(ctx, request.ApplicationID, pins)
		if err != nil {
			return err
		}
		pins.Route = anchor
		accepted, err := repo.Accept(ctx, service, request, pins)
		if err != nil || !accepted.Created {
			t.Fatalf("accept new serving start: %v", err)
		}
		jobID = accepted.Operation.JobID
		return nil
	}()
	if err != nil {
		t.Fatal(err)
	}
	next := func() applifecycle.WorkerClaim {
		if _, err := db.Exec("UPDATE jobs SET status='running',phase='running',attempt=attempt+1 WHERE id=?", jobID); err != nil {
			t.Fatal(err)
		}
		job, err := service.Get(jobID)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := applifecycle.WorkerClaimFor(job)
		if err != nil {
			t.Fatal(err)
		}
		return claim
	}
	first := next()
	var health applifecycle.Intent
	interrupted := errors.New("health worker lost")
	err = d.withServingHealth(ctx, repo.ReadServingHealthProgress, first, func(check func() error) error {
		p, err := repo.ReadServingHealthProgress(ctx, first)
		if err != nil || len(p.Missing) != 1 || p.PreviousPublication == nil || p.PreviousPublication.JobID != finished.JobID() {
			t.Fatalf("lost prior serving authority: %v", err)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		intent, created, err := repo.BeginBoundaryTx(ctx, tx, first, p.Operation, p.Missing[0])
		if err != nil || !created {
			t.Fatalf("serving health intent: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		health = intent
		if err := check(); err != nil {
			return err
		}
		return interrupted
	})
	if !errors.Is(err, interrupted) {
		t.Fatalf("initial serving check: %v", err)
	}
	current := next()
	if d.withServingHealth(ctx, repo.ReadServingHealthProgress, first, func(func() error) error {
		t.Fatal("stale health worker entered")
		return nil
	}) == nil {
		t.Fatal("accepted stale serving worker")
	}
	err = d.withServingHealth(ctx, repo.ReadServingHealthProgress, current, func(check func() error) error {
		p, err := repo.ReadServingHealthProgress(ctx, current)
		if err != nil || len(p.Pending) != 1 || p.Pending[0] != health || p.PreviousPublication == nil ||
			p.PreviousPublication.JobID != finished.JobID() || health.WriterAttempt != first.Attempt() {
			t.Fatalf("lost serving health history: %v", err)
		}
		if err := check(); err != nil {
			return err
		}
		recordGatewayTestComponent(t, ctx, db, repo, current, health, applifecycle.OutcomeHealthy)
		return nil
	})
	if err != nil {
		t.Fatalf("serving retry: %v", err)
	}
	data, err := os.ReadFile(path)
	defer clear(data)
	if err != nil || !bytes.Equal(data, frozen) {
		t.Fatal("health changed protected state")
	}
	if err := d.publish(ctx, repo, current, func() error { return nil }); err != nil {
		t.Fatalf("publish serving start: %v", err)
	}
	if err := d.complete(ctx, repo, current, func() (string, error) { return strings.Repeat("b", 64), nil }); err != nil {
		t.Fatalf("complete serving start: %v", err)
	}
	for _, claim := range []applifecycle.WorkerClaim{finished, current} {
		receipt, err := repo.ReadCompletion(ctx, claim)
		if err != nil || receipt.Outcome != applifecycle.OutcomeCompleteRunning || receipt.WriterAttempt != claim.Attempt() {
			t.Fatalf("lost completion after serving start: %v", err)
		}
	}
}
