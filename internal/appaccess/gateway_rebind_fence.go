package appaccess

import (
	"context"
	"database/sql"
	"errors"
)

var ErrGatewayRebindActive = errors.New("LAN gateway rebind fence is active")

// CheckGatewayRebindFence allows runtime effects only when a fresh, fully
// validated SQLite recovery snapshot has no active rebind claim. Terminal
// history is allowed only after the complete retained history and selected
// current authority have passed recovery validation.
func (r *Repository) CheckGatewayRebindFence(ctx context.Context) error {
	snapshot, err := r.GatewayRebindRecoverySnapshot(ctx)
	if err != nil {
		return err
	}
	return checkGatewayRebindSnapshot(snapshot)
}

// CheckGatewayRebindFenceTx validates the same retained history and current
// authority inside the caller's transaction, without opening a second reader.
func CheckGatewayRebindFenceTx(ctx context.Context, tx *sql.Tx) error {
	if ctx == nil || tx == nil {
		return ErrInvalidInput
	}
	snapshot, err := readGatewayRebindRecoverySnapshot(ctx, tx)
	if err != nil {
		return err
	}
	return checkGatewayRebindSnapshot(snapshot)
}

func checkGatewayRebindSnapshot(snapshot GatewayRebindRecoverySnapshot) error {
	if snapshot.Active != nil {
		return ErrGatewayRebindActive
	}
	return nil
}
