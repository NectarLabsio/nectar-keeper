# nectar-keeper

Operator daemon (Go) and SDK for the Nectar Protocol on Stellar.

- `/` — keeper daemon (Blend monitoring, auction evaluation, execution, DEX routing, faucet, metrics)
- `sdk/` — Go SDK for third-party operators (`github.com/nectarlabsio/nectar-keeper/sdk`)

History: split from `NectarLabsio/nectar` (`keeper/`, branch `tranche-3`, commit 83e7301) and
`NectarLabsio/keeper-sdk` (branch `sdk-hardened`), both with full history.

## How it executes (v2)

The keeper never holds depositor capital. For each underwater Blend position on a pool that a
Nectar commitment line serves, it:

1. Opens the user-liquidation auction if none exists, shaped to the line (bid = USDC, lot = the
   line's collateral). Before opening, it dry-runs `execute` with expired params: the pool runs
   all its checks (pause, line state, caps, circuit breaker, operator status) before the executor
   rejects the deadline, so the keeper doesn't open auctions it can't fill.
2. Waits until the auction's lot/bid ratio reaches `MIN_PROFIT`.
3. Sizes the draw (the USDC debt plus a 1% buffer, capped by the line's headroom; a partial fill
   when the cap binds) and **simulates** `NectarPool.execute`.
4. Submits only if the simulated profit is at least `MIN_PROFIT − 1` of the draw.

In one transaction the pool lends USDC to the line's executor, the executor fills the auction,
sells the collateral with an oracle floor and returns everything, and the pool checks its own
balance. A failed or ambiguous submission leaves nothing to recover.

The operator must be active in the OperatorRegistry. Set `OPERATOR_BOND` to bond at startup;
without it the keeper only reports its status. Bad-debt auctions are filled with the keeper's
own float (`BAD_DEBT_MAX_SPEND`), never with line capital.

Contracts: [`NectarLabsio/nectar-contracts`](https://github.com/NectarLabsio/nectar-contracts)
(tag `audit-freeze-v2`). The v1 vault flow (`draw` / `return_proceeds`) is removed.

## Build and test

```bash
go build ./... && go test -race ./...
cd sdk && go test -race ./...
```

Configuration is via environment variables only (see `config.go` and the reference in `railway.toml`).
