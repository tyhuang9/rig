package generatedingress

import (
	"context"
	"errors"
	"net"
	"os"
	"reflect"
	"strconv"
	"time"

	"github.com/hostd/hostd/internal/generatedroute"
)

type gatewayV2PendingLiveTopology string

const (
	gatewayV2PendingUnknown         gatewayV2PendingLiveTopology = "unknown_or_identity_drift"
	gatewayV2PendingCommittedExact  gatewayV2PendingLiveTopology = "committed_live_and_restart_exact"
	gatewayV2PendingProposedExact   gatewayV2PendingLiveTopology = "proposed_live_and_restart_exact"
	gatewayV2PendingReloadOnlyMixed gatewayV2PendingLiveTopology = "proposed_live_committed_restart_exact"
)

// committedV2Locked selects the state owner while the gateway lock is held.
// A partial, corrupt, or non-committed pair is an unresolved migration and can
// never fall through to legacy Docker mutation.
func (m *Manager) committedV2Locked(ctx context.Context) (*gatewayUpgradeStateStore, gatewayV2RouteState, gatewayMigrationJournal, bool, error) {
	history, err := m.scanGatewayUpgradeHistoryLocked()
	if err == nil {
		return history.store, history.state, history.journal, history.committed, nil
	}
	store, state, journal, committed, err := m.committedV2AfterNativeRebindAbortLocked(ctx)
	if err != nil {
		return nil, gatewayV2RouteState{}, gatewayMigrationJournal{}, false, &Error{Code: DiagnosticRouteUnresolved}
	}
	return store, state, journal, committed, nil
}

func (m *Manager) observeV2Topology(ctx context.Context, source routeState, state gatewayV2RouteState, journal gatewayMigrationJournal) gatewayObservedTopology {
	if m.gatewayTopologyObserver != nil {
		return m.gatewayTopologyObserver(ctx, source, state, journal)
	}
	return m.observeGatewayMigrationTopology(ctx, source, state, journal)
}

func (m *Manager) attestCommittedV2Locked(ctx context.Context, state gatewayV2RouteState, journal gatewayMigrationJournal) error {
	if state.Pending != nil || state.LANRecovery != nil {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	source, err := m.store.load()
	if err != nil {
		return &Error{Code: DiagnosticRouteStateFailed}
	}
	if m.observeV2Topology(ctx, source, state, journal) != gatewayTopologyExactFinalV2 {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	return nil
}

func (m *Manager) switchCommittedV2Locked(ctx context.Context, store *gatewayUpgradeStateStore, state gatewayV2RouteState, journal gatewayMigrationJournal, request generatedroute.RouteSwitchRequest) error {
	if state.Pending != nil {
		var err error
		state, err = m.rollbackCommittedV2PendingLocked(ctx, store, state, journal)
		if err != nil {
			return markCandidateMayBeLive(err)
		}
	}
	if err := m.attestCommittedV2Locked(ctx, state, journal); err != nil {
		return markCandidateMayBeLive(err)
	}

	previous, hadPrevious := state.Apps[request.AppID]
	proposed := gatewayV2AppRoute{Route: routeRecord{Slot: request.ToSlot, Endpoints: append([]generatedroute.RouteEndpoint(nil), request.Endpoints...)}}
	if hadPrevious {
		proposed.LAN = cloneGatewayV2AppRoute(previous).LAN
	}
	if hadPrevious && reflect.DeepEqual(previous, proposed) {
		return nil
	}
	if request.FromSlot == "" {
		if hadPrevious {
			return &Error{Code: DiagnosticRouteInvalid}
		}
	} else if !hadPrevious || previous.Route.Slot != request.FromSlot {
		return &Error{Code: DiagnosticRouteInvalid}
	}
	if err := m.preflightCommittedV2Candidate(ctx, state, journal, request.AppID, proposed); err != nil {
		return err
	}

	pendingState := cloneGatewayV2RouteState(state)
	pendingState.Pending = &gatewayV2PendingRoute{Kind: gatewayV2PendingRouteSwitch, AppID: request.AppID, Proposed: cloneGatewayV2AppRoute(proposed)}
	if hadPrevious {
		copy := cloneGatewayV2AppRoute(previous)
		pendingState.Pending.Previous = &copy
	}
	if err := store.saveCommittedV2State(pendingState, journal); err != nil {
		return markCandidateMayBeLive(&Error{Code: DiagnosticRouteStateFailed})
	}
	// Re-attest immediately before reload so an endpoint or network change
	// cannot hide in the protected-state write window.
	if err := m.preflightCommittedV2Candidate(ctx, state, journal, request.AppID, proposed); err != nil {
		if clearErr := store.saveCommittedV2State(state, journal); clearErr != nil {
			return &Error{Code: DiagnosticRouteStateFailed}
		}
		return err
	}

	proposedState := cloneGatewayV2RouteState(state)
	proposedState.Apps[request.AppID] = cloneGatewayV2AppRoute(proposed)
	if err := m.applyCommittedV2Routes(ctx, proposedState, journal.Resources.FinalContainerID, "proposed.json"); err != nil {
		return m.rollbackCommittedV2AfterFailure(store, state, journal, err)
	}
	if err := m.attestCommittedV2Locked(ctx, proposedState, journal); err != nil {
		return m.rollbackCommittedV2AfterFailure(store, state, journal, err)
	}
	if err := store.saveCommittedV2State(proposedState, journal); err != nil {
		// The protected install may have completed even when its directory sync
		// failed. Stop all mutation and let a fresh locked recovery decide.
		return candidateMayBeLiveError()
	}
	return nil
}

func (m *Manager) beginCommittedV2RouteActivationLocked(ctx context.Context,
	store *gatewayUpgradeStateStore, state gatewayV2RouteState, journal gatewayMigrationJournal,
	request generatedroute.RouteSwitchRequest, expected *generatedRouteActivationGatewayTransition,
) (*generatedRouteActivationGatewayTransition, error) {
	if store == nil {
		return nil, &Error{Code: DiagnosticRouteUnresolved}
	}
	if expected != nil {
		value := expected.nativeV2
		if expected.kind != generatedDomainGatewayNativeV2 || value == nil ||
			value.operationID != state.OperationID || !reflect.DeepEqual(state, value.pending) ||
			!reflect.DeepEqual(journal, value.journal) || state.Pending == nil ||
			state.Pending.Kind != gatewayV2PendingRouteSwitch {
			return nil, &Error{Code: DiagnosticRouteUnresolved}
		}
		source, err := m.store.load()
		if err != nil {
			return nil, markCandidateMayBeLive(errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err))
		}
		if m.observeCommittedV2PendingTopology(ctx, source, value.before, value.effective,
			value.journal) != gatewayV2PendingProposedExact {
			return nil, markCandidateMayBeLive(&Error{Code: DiagnosticRouteUnresolved})
		}
		copy := *expected
		return &copy, nil
	}
	if state.Pending != nil || state.LANRecovery != nil {
		return nil, &Error{Code: DiagnosticRouteUnresolved}
	}
	if err := m.attestCommittedV2Locked(ctx, state, journal); err != nil {
		return nil, markCandidateMayBeLive(err)
	}
	previous, hadPrevious := state.Apps[request.AppID]
	proposed := gatewayV2AppRoute{Route: routeRecord{Slot: request.ToSlot,
		Endpoints: append([]generatedroute.RouteEndpoint(nil), request.Endpoints...)}}
	if hadPrevious {
		proposed.LAN = cloneGatewayV2AppRoute(previous).LAN
	}
	if request.FromSlot == "" {
		if hadPrevious {
			return nil, &Error{Code: DiagnosticRouteInvalid}
		}
	} else if !hadPrevious || previous.Route.Slot != request.FromSlot || reflect.DeepEqual(previous, proposed) {
		return nil, &Error{Code: DiagnosticRouteInvalid}
	}
	if err := m.preflightCommittedV2Candidate(ctx, state, journal, request.AppID, proposed); err != nil {
		return nil, err
	}
	pending := cloneGatewayV2RouteState(state)
	pending.Pending = &gatewayV2PendingRoute{Kind: gatewayV2PendingRouteSwitch,
		AppID: request.AppID, Proposed: cloneGatewayV2AppRoute(proposed)}
	if hadPrevious {
		copy := cloneGatewayV2AppRoute(previous)
		pending.Pending.Previous = &copy
	}
	if err := store.saveCommittedV2State(pending, journal); err != nil {
		return nil, markCandidateMayBeLive(&Error{Code: DiagnosticRouteStateFailed})
	}
	if err := m.preflightCommittedV2Candidate(ctx, state, journal, request.AppID, proposed); err != nil {
		if clearErr := store.saveCommittedV2State(state, journal); clearErr != nil {
			return nil, candidateMayBeLiveError()
		}
		return nil, err
	}
	effective := cloneGatewayV2RouteState(state)
	effective.Apps[request.AppID] = cloneGatewayV2AppRoute(proposed)
	if err := m.applyCommittedV2Routes(ctx, effective, journal.Resources.FinalContainerID, "proposed.json"); err != nil {
		return nil, m.rollbackCommittedV2AfterFailure(store, state, journal, err)
	}
	source, err := m.store.load()
	if err != nil || m.observeCommittedV2PendingTopology(ctx, source, state, effective,
		journal) != gatewayV2PendingProposedExact {
		return nil, markCandidateMayBeLive(errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err))
	}
	return &generatedRouteActivationGatewayTransition{kind: generatedDomainGatewayNativeV2,
		request: canonicalGeneratedRouteRequest(request),
		nativeV2: &generatedRouteActivationNativeV2Transition{before: cloneGatewayV2RouteState(state),
			pending: cloneGatewayV2RouteState(pending), effective: cloneGatewayV2RouteState(effective),
			journal: journal, operationID: state.OperationID}}, nil
}

func (m *Manager) finishCommittedV2RouteActivationLocked(ctx context.Context,
	transition *generatedRouteActivationNativeV2Transition,
) error {
	if transition == nil || transition.operationID == "" || transition.pending.Pending == nil {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	store, state, journal, err := m.committedV2StoreLocked(ctx, transition.operationID)
	if err != nil || store == nil || !reflect.DeepEqual(journal, transition.journal) {
		return errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err)
	}
	if reflect.DeepEqual(state, transition.effective) {
		return m.attestCommittedV2Locked(ctx, transition.effective, transition.journal)
	}
	if !reflect.DeepEqual(state, transition.pending) {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	source, err := m.store.load()
	if err != nil || m.observeCommittedV2PendingTopology(ctx, source, transition.before,
		transition.effective, transition.journal) != gatewayV2PendingProposedExact {
		return markCandidateMayBeLive(errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err))
	}
	if err := store.saveCommittedV2State(transition.effective, transition.journal); err != nil {
		return candidateMayBeLiveError()
	}
	return m.attestCommittedV2Locked(ctx, transition.effective, transition.journal)
}

func (m *Manager) rollbackCommittedV2RouteActivationLocked(ctx context.Context,
	transition *generatedRouteActivationNativeV2Transition,
) error {
	if transition == nil || transition.operationID == "" || transition.pending.Pending == nil {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	store, state, journal, err := m.committedV2StoreLocked(ctx, transition.operationID)
	if err != nil || store == nil || !reflect.DeepEqual(journal, transition.journal) {
		return errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err)
	}
	if reflect.DeepEqual(state, transition.before) {
		return m.attestCommittedV2Locked(ctx, transition.before, transition.journal)
	}
	if !reflect.DeepEqual(state, transition.pending) {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	source, err := m.store.load()
	if err != nil {
		return markCandidateMayBeLive(errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err))
	}
	switch m.observeCommittedV2PendingTopology(ctx, source, transition.before, transition.effective, transition.journal) {
	case gatewayV2PendingCommittedExact:
		if err := store.saveCommittedV2State(transition.before, transition.journal); err != nil {
			return candidateMayBeLiveError()
		}
		return m.attestCommittedV2Locked(ctx, transition.before, transition.journal)
	case gatewayV2PendingProposedExact:
	default:
		return markCandidateMayBeLive(errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err))
	}
	if err := m.applyCommittedV2Routes(ctx, transition.before,
		transition.journal.Resources.FinalContainerID, "rollback.json"); err != nil {
		return candidateMayBeLiveError()
	}
	if err := store.saveCommittedV2State(transition.before, transition.journal); err != nil {
		return candidateMayBeLiveError()
	}
	return m.attestCommittedV2Locked(ctx, transition.before, transition.journal)
}

func (m *Manager) clearPreviousCommittedV2RouteActivationLocked(ctx context.Context,
	transition *generatedRouteActivationNativeV2Transition,
) error {
	if transition == nil || transition.operationID == "" || transition.pending.Pending == nil {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	store, state, journal, err := m.committedV2StoreLocked(ctx, transition.operationID)
	if err != nil || store == nil || !reflect.DeepEqual(journal, transition.journal) {
		return errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err)
	}
	if reflect.DeepEqual(state, transition.before) {
		return m.attestCommittedV2Locked(ctx, transition.before, transition.journal)
	}
	if !reflect.DeepEqual(state, transition.pending) {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	source, err := m.store.load()
	if err != nil || m.observeCommittedV2PendingTopology(ctx, source, transition.before,
		transition.effective, transition.journal) != gatewayV2PendingCommittedExact {
		return markCandidateMayBeLive(errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err))
	}
	if err := store.saveCommittedV2State(transition.before, transition.journal); err != nil {
		return candidateMayBeLiveError()
	}
	_, confirmed, confirmedJournal, err := m.committedV2StoreLocked(ctx, transition.operationID)
	if err != nil || !reflect.DeepEqual(confirmed, transition.before) ||
		!reflect.DeepEqual(confirmedJournal, transition.journal) {
		return markCandidateMayBeLive(errors.Join(&Error{Code: DiagnosticRouteStateFailed}, err))
	}
	return m.attestCommittedV2Locked(ctx, transition.before, transition.journal)
}

func (m *Manager) committedV2StoreLocked(ctx context.Context,
	operationID string,
) (*gatewayUpgradeStateStore, gatewayV2RouteState, gatewayMigrationJournal, error) {
	store, state, journal, committed, err := m.committedV2Locked(ctx)
	if err != nil || !committed || store == nil || state.OperationID != operationID ||
		journal.OperationID != operationID {
		return nil, gatewayV2RouteState{}, gatewayMigrationJournal{},
			errors.Join(&Error{Code: DiagnosticRouteUnresolved}, err)
	}
	return store, state, journal, nil
}

func (m *Manager) preflightCommittedV2Candidate(ctx context.Context, state gatewayV2RouteState, journal gatewayMigrationJournal, appID string, proposed gatewayV2AppRoute) error {
	if state.Pending != nil || !validAppID(appID) || validateRoute(proposed.Route) != nil {
		return &Error{Code: DiagnosticRouteInvalid}
	}
	proposedState := cloneGatewayV2RouteState(state)
	proposedState.Apps[appID] = cloneGatewayV2AppRoute(proposed)
	currentOwners, currentValid := gatewayV2ApplicationNetworkOwners(state)
	proposedOwners, proposedValid := gatewayV2ApplicationNetworkOwners(proposedState)
	// This increment does not mutate final-container network attachments. A new
	// application network therefore requires the separate locked reconcile
	// transaction before its route can be switched.
	if !currentValid || !proposedValid || !reflect.DeepEqual(currentOwners, proposedOwners) {
		return &Error{Code: DiagnosticRouteUnresolved}
	}
	if m.gatewayCandidateObserver != nil {
		return m.gatewayCandidateObserver(ctx, state, journal, appID, proposed)
	}

	networks := make(map[string]caddyNetworkInspection, len(proposedOwners))
	ids := make(map[string]string, len(proposedOwners))
	for name, owner := range proposedOwners {
		network, id, found, err := m.inspectNamedGatewayNetwork(ctx, name)
		if err != nil || !found || !validContainerID(id) || !validApplicationNetwork(network.identity(), owner) {
			return &Error{Code: DiagnosticIngressDrift}
		}
		networks[name] = network
		ids[name] = id
	}
	before, err := m.inspectGatewayEndpointIdentitySnapshot(ctx, gatewayV2RouteRecords(proposedState), networks)
	if err != nil {
		return &Error{Code: DiagnosticIngressDrift}
	}
	image, imageFound, err := m.inspectImage(ctx)
	if err != nil || !validGatewayPinnedImage(image, imageFound) {
		return &Error{Code: DiagnosticIngressDrift}
	}
	final, runtime, found, err := m.inspectNamedGatewayContainer(ctx, state.Identity.FinalContainer)
	if err != nil || !validCommittedV2FinalContainer(state, journal, final, runtime, found, image.ID) {
		return &Error{Code: DiagnosticIngressDrift}
	}
	for _, endpoint := range proposed.Route.Endpoints {
		if err := m.probeGatewayEndpoint(ctx, final.ID, endpoint); err != nil {
			return err
		}
	}
	confirmed, err := m.reinspectGatewayApplicationNetworks(ctx, networks, ids)
	if err != nil {
		return &Error{Code: DiagnosticIngressDrift}
	}
	after, err := m.inspectGatewayEndpointIdentitySnapshot(ctx, gatewayV2RouteRecords(proposedState), confirmed)
	if err != nil || before != after {
		return &Error{Code: DiagnosticIngressDrift}
	}
	confirmedFinal, confirmedRuntime, confirmedFound, err := m.inspectNamedGatewayContainer(ctx, state.Identity.FinalContainer)
	if err != nil || !validCommittedV2FinalContainer(state, journal, confirmedFinal, confirmedRuntime, confirmedFound, image.ID) ||
		!stableGatewayV2ContainerMounts(final, confirmedFinal, runtime, confirmedRuntime, state.Identity) {
		return &Error{Code: DiagnosticIngressDrift}
	}
	return nil
}

func validCommittedV2FinalContainer(state gatewayV2RouteState, journal gatewayMigrationJournal, value caddyInspection,
	runtime gatewayContainerRuntime, found bool, imageID string,
) bool {
	return validSHA256(journal.Resources.FinalContainerID) && normalizeID(value.ID) == journal.Resources.FinalContainerID &&
		validGatewayV2Container(state, journal, value, runtime, found, gatewayV2FinalContainerRole, imageID) &&
		value.Running && !value.Restarting
}

func (m *Manager) recoverCommittedV2Locked(ctx context.Context, store *gatewayUpgradeStateStore, state gatewayV2RouteState, journal gatewayMigrationJournal) error {
	if state.Pending != nil {
		var err error
		state, err = m.rollbackCommittedV2PendingLocked(ctx, store, state, journal)
		if err != nil {
			return err
		}
	}
	return m.attestCommittedV2Locked(ctx, state, journal)
}

func (m *Manager) rollbackCommittedV2PendingLocked(ctx context.Context, store *gatewayUpgradeStateStore, state gatewayV2RouteState, journal gatewayMigrationJournal) (gatewayV2RouteState, error) {
	if state.Pending == nil {
		return state, nil
	}
	if state.Pending.Kind == gatewayV2PendingLANDisable {
		if state.Pending.Disable == nil {
			return gatewayV2RouteState{}, &Error{Code: DiagnosticRouteUnresolved}
		}
		request := *state.Pending.Disable
		original, withdrawn, err := gatewayV2LANDisablePendingStates(state, request)
		if err != nil {
			return gatewayV2RouteState{}, &Error{Code: DiagnosticRouteUnresolved}
		}
		driver := m.gatewayV2LANDisableDriver()
		proofCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), v2ObservationTimeout)
		defer cancel()
		switch driver.observePending(proofCtx, original, withdrawn, journal) {
		case gatewayV2PendingCommittedExact, gatewayV2PendingReloadOnlyMixed:
			if driver.apply(proofCtx, withdrawn, "lan-disable-startup.json") != nil {
				return gatewayV2RouteState{}, candidateMayBeLiveError()
			}
		case gatewayV2PendingProposedExact:
		default:
			return gatewayV2RouteState{}, candidateMayBeLiveError()
		}
		if !proveGatewayV2LANDisabled(proofCtx, driver, withdrawn, journal, request) {
			return gatewayV2RouteState{}, candidateMayBeLiveError()
		}
		return state, &Error{Code: DiagnosticRouteUnresolved}
	}
	source, err := m.store.load()
	if err != nil {
		return gatewayV2RouteState{}, &Error{Code: DiagnosticRouteStateFailed}
	}
	committed := cloneGatewayV2RouteState(state)
	committed.Pending = nil
	proposed := cloneGatewayV2RouteState(committed)
	proposed.Apps[state.Pending.AppID] = cloneGatewayV2AppRoute(state.Pending.Proposed)
	if state.Pending.Kind == gatewayV2PendingLANWithdrawal {
		request, requestErr := gatewayV2LANPendingRequest(*state.Pending)
		var pending bool
		committed, proposed, pending, err = gatewayV2LANGrantStatesForRequest(state, request)
		if requestErr != nil || err != nil || !pending {
			return gatewayV2RouteState{}, &Error{Code: DiagnosticRouteUnresolved}
		}
	}

	topology := m.observeCommittedV2PendingTopology(ctx, source, committed, proposed, journal)
	if topology == gatewayV2PendingUnknown {
		return gatewayV2RouteState{}, &Error{Code: DiagnosticRouteUnresolved}
	}
	if topology == gatewayV2PendingProposedExact || topology == gatewayV2PendingReloadOnlyMixed {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.options.CommandTimeout*3)
		defer cancel()
		if err := m.applyCommittedV2Routes(rollbackCtx, committed, journal.Resources.FinalContainerID, "rollback.json"); err != nil {
			return gatewayV2RouteState{}, candidateMayBeLiveError()
		}
		if m.observeV2Topology(rollbackCtx, source, committed, journal) != gatewayTopologyExactFinalV2 {
			return gatewayV2RouteState{}, candidateMayBeLiveError()
		}
	}
	// An activation-uncertain LAN grant was durably armed before the external
	// allocation transition. Recovery can make Caddy fail closed, but only a
	// future controller/DB reconciliation can decide whether that allocation
	// committed. Preserve the marker and block ordinary startup until then.
	if (state.Pending.Kind == gatewayV2PendingLANGrant && state.Pending.ActivationUncertain) ||
		state.Pending.Kind == gatewayV2PendingLANWithdrawal {
		return state, &Error{Code: DiagnosticRouteUnresolved}
	}
	if err := store.saveCommittedV2State(committed, journal); err != nil {
		return gatewayV2RouteState{}, candidateMayBeLiveError()
	}
	return committed, nil
}

func (m *Manager) observeCommittedV2PendingTopology(ctx context.Context, source routeState, committed, proposed gatewayV2RouteState, journal gatewayMigrationJournal) gatewayV2PendingLiveTopology {
	if m.observeV2Topology(ctx, source, committed, journal) == gatewayTopologyExactFinalV2 {
		return gatewayV2PendingCommittedExact
	}
	if m.observeV2Topology(ctx, source, proposed, journal) == gatewayTopologyExactFinalV2 {
		return gatewayV2PendingProposedExact
	}
	mixed := false
	if m.gatewayMixedRestartObserver != nil {
		mixed = m.gatewayMixedRestartObserver(ctx, source, committed, proposed, journal)
	} else {
		mixed = m.observeGatewayV2MixedRestart(ctx, source, committed, proposed, journal)
	}
	if mixed {
		return gatewayV2PendingReloadOnlyMixed
	}
	return gatewayV2PendingUnknown
}

func (m *Manager) rollbackCommittedV2AfterFailure(store *gatewayUpgradeStateStore, committed gatewayV2RouteState, journal gatewayMigrationJournal, original error) error {
	rollbackCtx, cancel := context.WithTimeout(context.Background(), m.options.CommandTimeout*3)
	defer cancel()
	if err := m.applyCommittedV2Routes(rollbackCtx, committed, journal.Resources.FinalContainerID, "rollback.json"); err != nil {
		return candidateMayBeLiveError()
	}
	if err := m.attestCommittedV2Locked(rollbackCtx, committed, journal); err != nil {
		return candidateMayBeLiveError()
	}
	if err := store.saveCommittedV2State(committed, journal); err != nil {
		return candidateMayBeLiveError()
	}
	return original
}

func (m *Manager) observeCommittedV2Locked(ctx context.Context, state gatewayV2RouteState, journal gatewayMigrationJournal, appID string) (Observation, error) {
	if err := m.attestCommittedV2Locked(ctx, state, journal); err != nil {
		return Observation{}, err
	}
	app, exists := state.Apps[appID]
	if !exists {
		return Observation{}, &Error{Code: DiagnosticRouteInvalid}
	}
	url := "http://" + appID + ".rig.localhost:" + strconv.FormatUint(uint64(m.options.HostPort), 10)
	return Observation{URL: url, Slot: app.Route.Slot, Endpoints: append([]generatedroute.RouteEndpoint(nil), app.Route.Endpoints...), ObservedAt: time.Now().UTC()}, nil
}

func (m *Manager) applyCommittedV2Routes(ctx context.Context, state gatewayV2RouteState, finalContainerID, filename string) error {
	return m.applyCommittedV2RoutesGuarded(ctx, state, finalContainerID, filename, nil)
}

// applyCommittedV2RoutesGuarded revalidates an invocation-local authority
// immediately before every Docker mutation. The final check also closes the
// window between the active-config rename and the caller's publication proof.
func (m *Manager) applyCommittedV2RoutesGuarded(ctx context.Context, state gatewayV2RouteState,
	finalContainerID, filename string, guard func(context.Context) error,
) error {
	if !validGatewayV2RouteState(state) || state.Pending != nil || state.LANRecovery != nil ||
		!validSHA256(finalContainerID) || !validGatewayV2ConfigFilename(filename) {
		return &Error{Code: DiagnosticRouteInvalid}
	}
	check := func() error {
		if guard == nil {
			return nil
		}
		return guard(ctx)
	}
	probeToken, err := gatewayV2HostChallenge(state)
	if err != nil {
		return &Error{Code: DiagnosticRouteInvalid}
	}
	routes, assignments := gatewayV2ConfigInputs(state)
	config, err := buildCaddyConfigV2(routes, net.JoinHostPort(state.Network.ContainerIPv4, strconv.FormatUint(uint64(gatewayV2ContainerPort), 10)), caddyV2Profile{
		SelectedIPv4: state.Profile.SelectedIPv4, PortStart: state.Profile.PortStart, PortEnd: state.Profile.PortEnd, ProbeToken: probeToken,
	}, assignments)
	if err != nil {
		return &Error{Code: DiagnosticRouteInvalid}
	}
	if err := check(); err != nil {
		return err
	}
	if err := m.copyGatewayV2Config(ctx, finalContainerID, config, filename); err != nil {
		return err
	}
	containerPath := "/config/" + filename
	if err := check(); err != nil {
		return err
	}
	if err := m.runDiscard(ctx, m.options.CommandTimeout, "container", "exec", finalContainerID, "caddy", "validate", "--config", containerPath); err != nil {
		return &Error{Code: DiagnosticRouteValidateFailed}
	}
	if err := check(); err != nil {
		return err
	}
	if err := m.runDiscard(ctx, m.options.CommandTimeout, "container", "exec", finalContainerID, "caddy", "reload", "--config", containerPath); err != nil {
		return &Error{Code: DiagnosticRouteReloadFailed}
	}
	if err := check(); err != nil {
		return err
	}
	if err := m.runDiscard(ctx, m.options.CommandTimeout, "container", "exec", "--user", "0:0", finalContainerID, "cp", containerPath, "/config/active.next.json"); err != nil {
		return &Error{Code: DiagnosticRouteReloadFailed}
	}
	if err := check(); err != nil {
		return err
	}
	if err := m.runDiscard(ctx, m.options.CommandTimeout, "container", "exec", "--user", "0:0", finalContainerID, "mv", "/config/active.next.json", "/config/"+state.Identity.ActiveConfigFilename); err != nil {
		return &Error{Code: DiagnosticRouteReloadFailed}
	}
	return check()
}

func (m *Manager) copyGatewayV2Config(ctx context.Context, containerID string, contents []byte, filename string) error {
	return m.copyGatewayV2ConfigGuarded(ctx, containerID, contents, filename, nil)
}

func (m *Manager) copyGatewayV2ConfigGuarded(ctx context.Context, containerID string, contents []byte, filename string,
	guard func() error,
) error {
	defer clear(contents)
	if !validSHA256(containerID) {
		return &Error{Code: DiagnosticIngressDrift}
	}
	if len(contents) == 0 || len(contents) > gatewayV2MaxConfigBytes || !validGatewayV2ConfigFilename(filename) {
		return &Error{Code: DiagnosticRouteInvalid}
	}
	workingDirectoryGuard, ok := m.acquireWorkingDirectoryGuard()
	if !ok {
		return &Error{Code: DiagnosticRouteInvalid}
	}
	defer workingDirectoryGuard.Close()
	file, err := os.CreateTemp(m.options.WorkingDirectory, ".rig-caddy-v2-*.json")
	if err != nil {
		return &Error{Code: DiagnosticIngressUnavailable}
	}
	path := file.Name()
	defer os.Remove(path)
	if err := file.Chmod(0o644); err != nil {
		file.Close()
		return &Error{Code: DiagnosticIngressUnavailable}
	}
	if _, err := file.Write(contents); err != nil || file.Sync() != nil {
		file.Close()
		return &Error{Code: DiagnosticIngressUnavailable}
	}
	created, err := file.Stat()
	if err != nil || !created.Mode().IsRegular() || file.Close() != nil {
		file.Close()
		return &Error{Code: DiagnosticIngressUnavailable}
	}
	if guard != nil && guard() != nil {
		return gatewayCurrentPhysicalDriverError(ctx)
	}
	installed, err := os.Lstat(path)
	if err != nil || !installed.Mode().IsRegular() || installed.Mode()&os.ModeSymlink != 0 || generatedIngressPathIsReparsePoint(path) || !os.SameFile(created, installed) || !m.validWorkingDirectory() {
		return &Error{Code: DiagnosticIngressDrift}
	}
	if err := m.runDiscard(ctx, m.options.CommandTimeout, "container", "cp", path, containerID+":/config/"+filename); err != nil {
		return &Error{Code: DiagnosticIngressUnavailable}
	}
	return nil
}

// LAN grant, disable, and recovery operations use distinct fixed names so a
// copied candidate cannot be confused with the active or another operation's
// config. Keep the older config-copy allowlist unchanged for v1 callers.
func validGatewayV2ConfigFilename(filename string) bool {
	if validConfigFilename(filename) {
		return true
	}
	switch filename {
	case gatewayV2StageConfigFilename,
		"lan-grant.json", "lan-grant-rollback.json", "lan-grant-recovery.json",
		"lan-grant-commit-recovery.json", "lan-grant-quarantine.json",
		"lan-disable.json", "lan-disable-recovery.json", "lan-disable-startup.json",
		"lan-recovery-batch.json":
		return true
	default:
		return false
	}
}
