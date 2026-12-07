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

## Run it

Operators: start with [`docs/OPERATORS.md`](docs/OPERATORS.md), which covers key generation,
bonding, Docker, monitoring and troubleshooting. Short version:

```bash
cp .env.example .env    # fill in KEEPER_SECRET, KEEPER_NAME
docker run -d --env-file .env -p 8080:8080 ghcr.io/nectarlabsio/nectar-keeper:latest
```

Images are published to `ghcr.io/nectarlabsio/nectar-keeper` for `linux/amd64` and `linux/arm64`
on every `v*.*.*` tag (`.github/workflows/release.yml`).

## Build and test

```bash
go build ./... && go vet ./... && go test -race ./...
cd sdk && go test -race ./...
docker build -t nectar-keeper .
```

CI (`.github/workflows/ci.yml`) runs gofmt, `go vet`, `go test -race` (keeper and SDK),
`govulncheck` and a Docker build on every pull request and push to `main`.

## Deploying on Railway

The service is described in [`.railway/railway.ts`](.railway/railway.ts) (Railway Infrastructure
as Code; Railway retired `railway.toml`). Railway builds the `Dockerfile` and gates each deploy on
`GET /healthz`.

```bash
railway link                 # the Nectar project
railway config plan          # review
railway config apply
```

Then set the secrets in the service's Variables tab. The full variable set for the testnet
keeper:

| Variable | Value | Notes |
| --- | --- | --- |
| `KEEPER_SECRET` | operator `S...` seed | **Secret.** Bonded operator key, used by nothing else |
| `ALERT_WEBHOOK_URL` | Discord/Slack/generic webhook URL | **Secret.** Empty disables alerts |
| `KEEPER_NAME` | `keeper-alpha` | One name per instance |
| `SOROBAN_RPC` | `https://soroban-testnet.stellar.org:443` | |
| `HORIZON_URL` | `https://horizon-testnet.stellar.org` | |
| `NETWORK_PASSPHRASE` | `Test SDF Network ; September 2015` | |
| `REGISTRY_CONTRACT` | `CB6U4TRNAMODI5NUP2ZMQNIMCA24VC2YT3ROI4ADYERI4QGWIC24U25L` | |
| `NECTAR_POOL` | `CDWWZE7LC77RFBTRAU3DIIAHTOHTC7R47LEGEVO4KMPSXEFBSRUT6XKK` | |
| `NECTAR_LINES` | `1` | |
| `USDC_CONTRACT` | `CDRSS7TQMBDAQR7COY73LAIQCGZWGCGBHZV5ASVNV7G32PRCDDTYEHKU` | |
| `MIN_PROFIT` | `1.02` | |
| `POLL_INTERVAL` | `10` | |
| `OPERATOR_BOND` | `0` | The operator is already bonded; `10000000000` bonds a fresh one at start |
| `BAD_DEBT_MAX_SPEND` | `0` | No operator-float bad-debt fills |
| `API_PORT` / `PORT` | `8080` | The health check probes `PORT` |
| `BORROWER_CACHE` | `/data/borrowers.json` | Needs the `keeper-state` volume at `/data` |
| `RAILWAY_RUN_UID` | `0` | Railway volumes are root-owned; the image's default user is uid 65532 |

Optional: `FAUCET_SECRET` (secret, a dedicated treasury key) with `FAUCET_AMOUNT` and
`FAUCET_COOLDOWN_SECS` to run the testnet USDC faucet, and the alerting thresholds in
`docs/OPERATORS.md`. Run **one replica per operator key**. When the Railway service is healthy,
retire the old Render service (`nectar-keeper.onrender.com`) so two keepers don't sign from the
same account.

Configuration is via environment variables only; the reference is in `docs/OPERATORS.md`.
