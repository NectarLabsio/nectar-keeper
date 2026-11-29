// Package blend adapts the Blend liquidation protocol to the generic
// adapters.ProtocolAdapter interface. It wraps the lower-level
// github.com/nectarlabsio/nectar-keeper/sdk/blend package (pool/auction/position logic)
// and the dex package (collateral→USDC conversion), turning underwater
// positions into Tasks. Execute is intentionally a stub in the SDK (see its
// doc); the verified fill implementation lives in the reference keeper. The
// underlying blend package is left intact (and fully tested); this is a thin
// translation layer.
package blend

import (
	"fmt"

	"github.com/stellar/go/keypair"

	"github.com/nectarlabsio/nectar-keeper/sdk/adapters"
	core "github.com/nectarlabsio/nectar-keeper/sdk/blend"
	"github.com/nectarlabsio/nectar-keeper/sdk/dex"
	"github.com/nectarlabsio/nectar-keeper/sdk/soroban"
)

// Config holds the per-adapter settings not passed on each call.
type Config struct {
	PoolAddr   string
	MinProfit  float64
	HorizonURL string
	Passphrase string
	UsdcAddr   string
}

// Adapter implements adapters.ProtocolAdapter for Blend.
type Adapter struct {
	cfg Config
	dex *dex.SwapClient
}

// NewAdapter builds a Blend adapter. dexc may be nil to disable collateral
// swapping (proceeds are then only the USDC directly present in the lot).
func NewAdapter(cfg Config, dexc *dex.SwapClient) *Adapter {
	return &Adapter{cfg: cfg, dex: dexc}
}

// Name returns the protocol identifier.
func (a *Adapter) Name() string { return "blend" }

// taskData is the per-task payload threaded from GetTasks to Execute so the
// pool snapshot (oracle prices, reserves) is reused without re-loading.
type taskData struct {
	pool *core.PoolState
}

// GetTasks loads the pool and returns one liquidation task per underwater
// position (health factor < 1).
func (a *Adapter) GetTasks(rpc *soroban.Client) ([]adapters.Task, error) {
	if a.cfg.PoolAddr == "" {
		return nil, nil
	}
	pool, err := core.LoadPool(rpc, a.cfg.Passphrase, a.cfg.PoolAddr)
	if err != nil {
		return nil, fmt.Errorf("load pool: %w", err)
	}
	ledger, err := rpc.LatestLedger()
	if err != nil {
		return nil, fmt.Errorf("latest ledger: %w", err)
	}
	positions, err := core.GetPositions(rpc, a.cfg.Passphrase, a.cfg.PoolAddr, ledger-1000)
	if err != nil {
		return nil, fmt.Errorf("get positions: %w", err)
	}

	var tasks []adapters.Task
	for i := range positions {
		pos := &positions[i]
		hf := core.CalcHealthFactor(*pos, pool)
		if hf >= 1.0 {
			continue
		}
		tasks = append(tasks, adapters.Task{
			Protocol: a.Name(),
			Type:     "liquidation",
			Target:   pos.Address,
			Priority: priorityFromHF(hf),
			Health:   hf,
			Data:     taskData{pool: pool},
		})
	}
	return tasks, nil
}

// Execute is intentionally NOT implemented in this SDK version. The previous
// implementation was wrong-as-implemented against Blend v2 and could never
// have filled a real auction (fixed 50% creation percent — the pool rejects
// percents that miss its [1.03, 1.15] post-liquidation health band; fill
// amount 0 — the amount is a fill PERCENT and 0 panics BadRequest; and a
// bare fill followed by "swap the collateral" — a Blend fill moves no
// tokens, the filler ASSUMES dToken debt, so repay and unwind must happen
// atomically in the SAME submit or the keeper strands debt).
//
// The verified execution pipeline (simulation-chosen percent, atomic
// fill+repay+withdraw, measured proceeds, ambiguity resolution by tx hash,
// bad-debt fill-and-hold, interest deferral) lives in the reference keeper:
// github.com/Nectar-Network/nectar (keeper/adapters/blend). It will be
// ported here as a whole; until then the SDK adapter provides detection and
// valuation only, and Execute reports that honestly instead of submitting
// transactions that cannot succeed.
func (a *Adapter) Execute(rpc *soroban.Client, kp *keypair.Full, task adapters.Task, vc adapters.VaultClient) (*adapters.Result, error) {
	return &adapters.Result{Note: "fill execution is not implemented in this SDK version — " +
		"a safe Blend fill must atomically repay the assumed debt in the same submit, with the " +
		"liquidation percent chosen by on-chain simulation; see the reference keeper " +
		"(github.com/Nectar-Network/nectar) for the verified implementation"}, nil
}

// EstimateCapital returns 0: the SDK adapter does not execute fills (see
// Execute), so no capital is ever requested.
func (a *Adapter) EstimateCapital(task adapters.Task) (int64, error) {
	return 0, nil
}

// priorityFromHF maps a health factor to a task priority: the more underwater,
// the more urgent.
func priorityFromHF(hf float64) int {
	switch {
	case hf < 0.5:
		return 10
	case hf < 0.8:
		return 7
	case hf < 0.95:
		return 4
	default:
		return 1
	}
}
