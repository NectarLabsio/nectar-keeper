# nectar-keeper

Operator daemon (Go) and SDK for the Nectar Protocol on Stellar.

- `/` — keeper daemon (Blend monitoring, auction evaluation, execution, DEX routing, faucet, metrics)
- `sdk/` — Go SDK for third-party operators (`github.com/nectarlabsio/nectar-keeper/sdk`)

History: split from `NectarLabsio/nectar` (`keeper/`, branch `tranche-3`, commit 83e7301) and
`NectarLabsio/keeper-sdk` (branch `sdk-hardened`), both with full history.

Status: this code targets the v1 vault surface (`draw` / `return_proceeds`, tag `audit-freeze-v1`).
It is being migrated to the v2 `execute` flow in `NectarLabsio/nectar-contracts`.

## Build and test

```bash
go build ./... && go test -race ./...
cd sdk && go test -race ./...
```

Configuration is via environment variables only (see `config.go`).
