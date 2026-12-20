package generatedruntime

import "context"

// WithRetainedStartDispatch serializes worker delivery on the controller's
// engine, including the journal write. On failure the worker returns any
// reservation it could not safely release. A new adapter or claim must not
// forget that charge or issue another start while its outcome is unknown.
func (e *Engine) WithRetainedStartDispatch(ctx context.Context, operationID string, run func() (RetainedReservation, error)) error {
	leave, err := e.enterRetained(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if !validText(operationID, 256) || run == nil || !e.dispatchMu.TryLock() {
		return &Error{Code: DiagnosticValidationFailed}
	}
	defer e.dispatchMu.Unlock()

	if pending := e.pendingStart; pending != nil {
		if pending.operation != operationID {
			return &Error{Code: DiagnosticValidationFailed}
		}
		// Accounting recovery cannot authorize a command. Even a definitely
		// stopped attempted member is insufficient to release this charge.
		if err := e.ReleaseRetainedReservation(ctx, pending); err != nil {
			return err
		}
		e.pendingStart = nil
	}
	unresolved, err := run()
	if unresolved != nil {
		pending, ok := unresolved.(*retainedReservation)
		if !ok || pending == nil || pending.owner != e || pending.operation != operationID {
			return &Error{Code: DiagnosticValidationFailed}
		}
		e.pendingStart = pending
		if err == nil {
			return &Error{Code: DiagnosticValidationFailed}
		}
	}
	return err
}
