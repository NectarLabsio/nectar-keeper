package blend

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/stellar/go/keypair"

	"github.com/nectarlabsio/nectar-keeper/adapters"
	core "github.com/nectarlabsio/nectar-keeper/blend"
	"github.com/nectarlabsio/nectar-keeper/nectar"
	"github.com/nectarlabsio/nectar-keeper/soroban"
)

// fillDeadline is how long the executor's swap deadline runs past submission.
const fillDeadline = 5 * time.Minute

// Seams for the NectarPool calls, injectable by tests. Production never
// reassigns them.
var (
	lineRead     = func(p *nectar.Pool, id uint64) (*nectar.Line, error) { return p.Line(id) }
	poolPaused   = func(p *nectar.Pool) (bool, error) { return p.Paused() }
	simulateExec = func(p *nectar.Pool, id uint64, op string, amount int64, params []byte) (int64, error) {
		return p.SimulateExecute(id, op, amount, params)
	}
	submitExec = func(p *nectar.Pool, kp *keypair.Full, id uint64, amount int64, params []byte) (*soroban.TxResult, error) {
		return p.Execute(kp, id, amount, params)
	}
	nowUnix = func() int64 { return time.Now().Unix() }
)

// loadLine reads this cycle's line and checks it can serve executions. It
// returns nil plus the reason when it can't.
func (a *Adapter) loadLine() (*nectar.Line, string) {
	if a.cfg.Pool == nil {
		return nil, "no Nectar line configured: user liquidations observe-only"
	}
	if paused, err := poolPaused(a.cfg.Pool); err != nil {
		return nil, fmt.Sprintf("pool pause flag unreadable: %v (fail closed)", err)
	} else if paused {
		return nil, "Nectar pool paused by the guardian"
	}
	l, err := lineRead(a.cfg.Pool, a.cfg.LineID)
	if err != nil {
		return nil, fmt.Sprintf("line %d unreadable: %v", a.cfg.LineID, err)
	}
	switch {
	case l.Market != a.cfg.PoolAddr:
		return nil, fmt.Sprintf("line %d serves %s, not this pool", l.ID, shortAddr(l.Market))
	case !l.Active:
		return nil, fmt.Sprintf("line %d inactive", l.ID)
	case uint64(nowUnix()) >= l.Expiry:
		return nil, fmt.Sprintf("line %d expired", l.ID)
	case l.Headroom() <= 0:
		return nil, fmt.Sprintf("line %d has no headroom", l.ID)
	}
	return l, ""
}

// preflight dry-runs `execute` with deliberately expired params. Every pool
// check (pause, line state, premium, caps, circuit breaker, operator status)
// runs before the executor, and the executor's first act is to reject the
// expired deadline (InvalidParams, #2). So #2 means "the pool would let this
// operator execute on this line now", and any other refusal is the pool's
// reason not to. Used before opening an auction, so a tripped breaker or an
// inactive operator doesn't create auctions the keeper can't fill.
func (a *Adapter) preflight(user string) error {
	params, err := nectar.FillParams{
		BlendPool: a.cfg.PoolAddr, User: user, FillPct: 1,
		Collateral: a.line.Collateral, Repay: 1, Deadline: 0,
	}.Encode()
	if err != nil {
		return err
	}
	_, err = simulateExec(a.cfg.Pool, a.line.ID, a.cfg.KeeperAddress, 1, params)
	if err == nil {
		return fmt.Errorf("preflight unexpectedly succeeded")
	}
	// #2 counts only when it is the executor's: the pool's own #2 is
	// InvalidAmount. Without diagnostic events the origin is unknown and the
	// expired-deadline #2 is the only one this probe can produce.
	if ce, ok := nectar.ParseError(err.Error()); ok && ce.Code == nectar.ExecInvalidParams &&
		(ce.Origin == "" || ce.FromExecutor(a.line.Executor, nectar.ExecInvalidParams)) {
		return nil
	}
	if n := a.errorName(err); n != "" {
		return &poolRefusal{name: n}
	}
	return err
}

// errorName names the contract error in err against the pool and this
// line's executor (see nectar.ErrorName), or returns "".
func (a *Adapter) errorName(err error) string {
	var poolID, execID string
	if a.cfg.Pool != nil {
		poolID = a.cfg.Pool.ID
	}
	if a.line != nil {
		execID = a.line.Executor
	}
	return nectar.ErrorName(err.Error(), poolID, execID)
}

// poolRefusal is a preflight refusal that named a contract error.
type poolRefusal struct{ name string }

func (e *poolRefusal) Error() string { return "pool refuses execution: " + e.name }

// Execute runs one task. User liquidations go through the Nectar line:
//
//  1. Find the user-liquidation auction, or open one shaped to the line (bid =
//     USDC, lot = the line's collateral) after a preflight shows the pool
//     would let this operator execute.
//  2. Wait until the auction's lot/bid ratio reaches MinProfit.
//  3. Size the draw: the bid's USDC debt plus drawBufferBps, capped by the
//     line's headroom (a partial fill when the cap binds).
//  4. Simulate NectarPool.execute. Submit only if the simulated profit is at
//     least (MinProfit − 1) of the draw.
//
// The keeper never holds capital: the pool funds the executor, the executor
// fills, repays, withdraws and sells the collateral, and the pool checks its
// balance in the same transaction. A failed or ambiguous submission leaves
// nothing to recover; the next cycle re-reads the auction.
func (a *Adapter) Execute(rpc *soroban.Client, kp *keypair.Full, task adapters.Task) (*adapters.Result, error) {
	start := time.Now()
	if task.Type == "bad_debt" {
		return a.executeBadDebt(rpc, kp, task, start)
	}
	td, ok := task.Data.(taskData)
	if !ok || td.pool == nil {
		return &adapters.Result{Note: "missing pool snapshot"}, nil
	}
	if a.cfg.Monitor {
		return &adapters.Result{Note: "monitor-only pool — execution disabled"}, nil
	}
	if a.line == nil {
		return &adapters.Result{Note: "no usable line this cycle"}, nil
	}
	pool, user, line := td.pool, task.Target, a.line

	auction, err := coreGetAuction(rpc, a.cfg.Passphrase, a.cfg.PoolAddr, user)
	if err != nil {
		return nil, fmt.Errorf("get auction: %w", err)
	}
	if auction != nil {
		ledger, lerr := latestLedger(rpc)
		if lerr != nil {
			return nil, fmt.Errorf("latest ledger: %w", lerr)
		}
		// Past t=400 the scaled bid is empty and a repay-carrying fill reverts;
		// from t=500 the pool lets anyone delete the stale auction and open a
		// new one (auction.rs:97-109, 217-221).
		switch elapsed := ledger - auction.StartBlock; {
		case elapsed >= core.StaleAuctionBlocks:
			if derr := coreDeleteStale(rpc, a.cfg.HorizonURL, kp, a.cfg.Passphrase, a.cfg.PoolAddr, user,
				core.AuctionUserLiquidation); derr != nil {
				return nil, fmt.Errorf("delete stale auction (age %d): %w", elapsed, derr)
			}
			auction = nil
		case elapsed >= 400:
			return &adapters.Result{Block: ledger, Note: fmt.Sprintf(
				"auction past the price curve (age %d) but not yet stale-deletable — waiting for t=500", elapsed)}, nil
		}
	}
	if auction == nil {
		if perr := a.preflight(user); perr != nil {
			return &adapters.Result{Note: fmt.Sprintf("not opening auction: %v", perr), Refusal: a.refusalName(perr)}, nil
		}
		pct, perr := coreFindLiqPct(rpc, a.cfg.Passphrase, a.cfg.PoolAddr, user, td.bidAssets, td.lotAssets)
		if perr != nil {
			return &adapters.Result{Note: fmt.Sprintf("no acceptable liquidation size: %v", perr)}, nil
		}
		if err := coreCreateAuction(rpc, a.cfg.HorizonURL, kp, a.cfg.Passphrase, a.cfg.PoolAddr, user, pct,
			td.bidAssets, td.lotAssets); err != nil {
			return nil, fmt.Errorf("create auction: %w", err)
		}
		if auction, err = coreGetAuction(rpc, a.cfg.Passphrase, a.cfg.PoolAddr, user); err != nil {
			return nil, fmt.Errorf("get auction: %w", err)
		}
		if auction == nil {
			return &adapters.Result{Note: "auction created but not readable"}, nil
		}
		logAuction("auction created", a.cfg.PoolAddr, user, pct, auction.StartBlock)
	}

	ledger, err := latestLedger(rpc)
	if err != nil {
		return nil, fmt.Errorf("latest ledger: %w", err)
	}
	// Someone else's auction may carry other reserves; the executor can only
	// repay USDC and withdraw the line's collateral.
	if why := lineShapeMismatch(auction, a.cfg.UsdcAddr, line.Collateral); why != "" {
		return &adapters.Result{Block: ledger, Note: why}, nil
	}
	if ratio := core.Profitability(*auction, pool, ledger); ratio < a.cfg.MinProfit {
		return &adapters.Result{Block: ledger, Note: fmt.Sprintf("not profitable yet (%.4f < %.4f)", ratio, a.cfg.MinProfit)}, nil
	}

	legs, err := debtNeeds(pool, auction)
	if err != nil {
		return &adapters.Result{Block: ledger, Note: fmt.Sprintf("cannot size the repay: %v", err)}, nil
	}
	fillPct, repay := sizeFill(legs[0].need, line.Headroom())
	if fillPct == 0 {
		return &adapters.Result{Block: ledger, Note: fmt.Sprintf(
			"line headroom %d below 1%% of the repay %d", line.Headroom(), legs[0].need)}, nil
	}
	params, err := nectar.FillParams{
		BlendPool: a.cfg.PoolAddr, User: user, FillPct: fillPct, Collateral: line.Collateral,
		Repay: repay, Deadline: uint64(nowUnix()) + uint64(fillDeadline.Seconds()),
	}.Encode()
	if err != nil {
		return nil, fmt.Errorf("encode params: %w", err)
	}

	profit, err := simulateExec(a.cfg.Pool, line.ID, kp.Address(), repay, params)
	if err != nil {
		why := a.errorName(err)
		if why == "" {
			why = err.Error()
		}
		return &adapters.Result{Block: ledger, Note: fmt.Sprintf("execute simulation refused: %s", why), Refusal: a.refusalName(err)}, nil
	}
	if minProfit := minProfitFor(repay, a.cfg.MinProfit); profit < minProfit {
		return &adapters.Result{Block: ledger, Note: fmt.Sprintf(
			"simulated profit %d below minimum %d for a %d draw", profit, minProfit, repay)}, nil
	}

	res := &adapters.Result{Block: ledger, Drew: repay, Submitted: true}
	tx, err := submitExec(a.cfg.Pool, kp, line.ID, repay, params)
	if err != nil {
		if hash, landed, _ := ambiguity(rpc, err); landed {
			tx = &soroban.TxResult{Hash: hash, Status: "SUCCESS"}
		} else {
			res.Drew = 0
			res.Latency = time.Since(start)
			why := a.errorName(err)
			if why == "" {
				why = err.Error()
			}
			res.Note = fmt.Sprintf("execute not landed: %s (no capital at risk; next cycle re-reads the auction)", why)
			return res, nil
		}
	}
	res.Success = true
	res.TxHash = tx.Hash
	if fee, ok := soroban.FeeCharged(tx.ResultXDR); ok {
		res.FeeStroops = fee
	}
	res.Profit = profit // simulated at submission; the pool books the realized figure
	res.Latency = time.Since(start)
	logAuction(fmt.Sprintf("line %d executed: draw %d, profit ~%d, fill %d%%", line.ID, repay, profit, fillPct),
		a.cfg.PoolAddr, user, int(fillPct), auction.StartBlock)
	return res, nil
}

// refusalName maps a preflight/simulation error to a bounded label: the
// contract error name (attributed to the contract that raised it) when the
// message carries a contract code, else "unknown".
func (a *Adapter) refusalName(err error) string {
	if err == nil {
		return ""
	}
	var pr *poolRefusal
	if errors.As(err, &pr) {
		return pr.name
	}
	if n := a.errorName(err); n != "" {
		return n
	}
	return "unknown"
}

// lineShapeMismatch explains why an auction can't be filled through the line,
// or returns "".
func lineShapeMismatch(au *core.Auction, usdc, collateral string) string {
	for asset, amt := range au.Bid {
		if asset != usdc && amt != nil && amt.Sign() > 0 {
			return fmt.Sprintf("auction bid includes %s: the line repays USDC only", shortAddr(asset))
		}
	}
	if v := au.Bid[usdc]; v == nil || v.Sign() <= 0 {
		return "auction bid has no USDC"
	}
	for asset, amt := range au.Lot {
		if asset != collateral && amt != nil && amt.Sign() > 0 {
			return fmt.Sprintf("auction lot includes %s: the line withdraws %s only", shortAddr(asset), shortAddr(collateral))
		}
	}
	if v := au.Lot[collateral]; v == nil || v.Sign() <= 0 {
		return "auction lot has none of the line's collateral"
	}
	return ""
}

// sizeFill returns the auction share to fill and the USDC to repay, given the
// full fill's padded repay and the line's headroom. When the headroom binds,
// it fills the largest whole percent that fits. fillPct 0 means none fits.
func sizeFill(need, headroom int64) (uint32, int64) {
	if need <= 0 || headroom <= 0 {
		return 0, 0
	}
	if need <= headroom {
		return 100, need
	}
	pct := new(big.Int).Div(new(big.Int).Mul(big.NewInt(headroom), big.NewInt(100)), big.NewInt(need)).Int64()
	if pct < 1 {
		return 0, 0
	}
	// Round the share's repay up so it still covers the scaled bid.
	r := new(big.Int).Mul(big.NewInt(need), big.NewInt(pct))
	r.Add(r, big.NewInt(99))
	r.Div(r, big.NewInt(100))
	if r.Int64() > headroom {
		return uint32(pct), headroom
	}
	return uint32(pct), r.Int64()
}

// minProfitFor converts the MinProfit ratio (1.02 = 2%) into base units for a
// draw.
func minProfitFor(draw int64, ratio float64) int64 {
	if ratio <= 1 {
		return 1
	}
	f := new(big.Float).Mul(new(big.Float).SetInt64(draw), big.NewFloat(ratio-1))
	n, _ := f.Int64()
	if n < 1 {
		return 1
	}
	return n
}
