# Running a Nectar keeper

This guide takes a new operator from nothing to a bonded keeper on testnet in about ten
minutes. Mainnet is the same procedure with mainnet addresses, real XLM and real USDC.

A keeper watches Blend pools that a Nectar commitment line serves. When a position goes
underwater it opens the Blend liquidation auction, waits until the auction is profitable,
simulates `NectarPool.execute`, and submits it. In that one transaction the pool lends USDC to
the line's executor, the executor fills the auction and sells the collateral, and the pool checks
that it got its principal back plus a profit. **The keeper never holds depositor capital.** A bad
or late submission can only make the operator's own transaction fail.

Contents:

1. [Prerequisites](#1-prerequisites)
2. [Generate an operator key](#2-generate-an-operator-key)
3. [Fund the key and bond](#3-fund-the-key-and-bond)
4. [Configure](#4-configure)
5. [Run with Docker](#5-run-with-docker)
6. [Testnet sandbox walk-through](#6-testnet-sandbox-walk-through)
7. [How profit and fees work](#7-how-profit-and-fees-work)
8. [Monitoring](#8-monitoring)
9. [Troubleshooting by pool error](#9-troubleshooting-by-pool-error)
10. [Security notes](#10-security-notes)
11. [Environment variable reference](#11-environment-variable-reference)

## 1. Prerequisites

| Need | Why |
| --- | --- |
| Docker 24+ (or Go 1.25 to build from source) | Runs the keeper image |
| [Stellar CLI](https://developers.stellar.org/docs/tools/cli) (`stellar`) | Key generation, trustline, manual bonding |
| ~50 XLM on the operator account | Transaction fees and account reserves. A liquidation costs a few hundredths of an XLM in fees (see `docs/BENCHMARKS.md`) |
| 1,000 USDC on the operator account | The registry's minimum bond (`min_bond` = `10000000000` base units) |
| A host with outbound HTTPS | The keeper only talks to Soroban RPC and Horizon. Nothing needs to reach it except your monitoring |

Testnet addresses (v2 deployment, `nectar-contracts/deployments/testnet.json`):

| Contract | Address |
| --- | --- |
| NectarPool | `CDWWZE7LC77RFBTRAU3DIIAHTOHTC7R47LEGEVO4KMPSXEFBSRUT6XKK` |
| OperatorRegistry | `CB6U4TRNAMODI5NUP2ZMQNIMCA24VC2YT3ROI4ADYERI4QGWIC24U25L` |
| USDC (SAC) | `CDRSS7TQMBDAQR7COY73LAIQCGZWGCGBHZV5ASVNV7G32PRCDDTYEHKU` |
| USDC (classic) | `USDC:GC4AHXJR7UORTE42SAKBCQ2U6PLWICL2UWZN6AGVZPYTEIYFYYPKNYXD` |
| Blend pool (served by line 1) | `CCOF7FHC7L7RCB2SAILUA4RINWHRXXKUA4DCWHI74Z43LUW5QXSP4BMC` |
| Commitment line | `1` (XLM collateral) |

## 2. Generate an operator key

Use a fresh key that does nothing but run this keeper.

```bash
stellar keys generate nectar-operator --network testnet --fund   # --fund uses friendbot (testnet only)
stellar keys address nectar-operator                              # G... public key
stellar keys show nectar-operator                                 # S... secret: goes into KEEPER_SECRET
```

On mainnet, omit `--fund` and send XLM to the address from an exchange or another wallet.

## 3. Fund the key and bond

The operator needs a USDC trustline and 1,000 USDC for the bond.

```bash
# USDC trustline (classic asset behind the USDC SAC)
stellar tx new change-trust --source nectar-operator --network testnet \
  --line USDC:GC4AHXJR7UORTE42SAKBCQ2U6PLWICL2UWZN6AGVZPYTEIYFYYPKNYXD
```

Testnet USDC is issued by the Nectar test deployment. Claim it from a keeper that runs the faucet
(`POST /api/faucet` with `{"address":"G..."}`; it pays 1,000 USDC per claim with a cooldown), or
ask the Nectar team. On mainnet, buy USDC and send it to the operator address.

Then bond, either way:

- **Let the keeper do it.** Set `OPERATOR_BOND=10000000000` for the first start. If the operator is
  not active, the keeper calls `register(operator, KEEPER_NAME, OPERATOR_BOND)` and logs
  `operator ... active=true`. After that the variable is harmless: an active operator is never
  re-registered. Set it back to `0` if you prefer.
- **Do it by hand:**

  ```bash
  stellar contract invoke --id CB6U4TRNAMODI5NUP2ZMQNIMCA24VC2YT3ROI4ADYERI4QGWIC24U25L \
    --source nectar-operator --network testnet -- \
    register --operator $(stellar keys address nectar-operator) --name my-keeper --bond 10000000000
  ```

Check it took:

```bash
stellar contract invoke --id CB6U4TRNAMODI5NUP2ZMQNIMCA24VC2YT3ROI4ADYERI4QGWIC24U25L \
  --source nectar-operator --network testnet --send=no -- \
  is_active --operator $(stellar keys address nectar-operator)        # → true
```

The bond stays in the registry. To leave, call `request_exit`, wait out the unbonding period
(`unbonding_secs`, 7 days on testnet), then `withdraw_bond`. A guardian can deactivate an
operator; a deactivated operator can still exit and recover the bond.

## 4. Configure

```bash
curl -fsSLO https://raw.githubusercontent.com/NectarLabsio/nectar-keeper/main/.env.example
cp .env.example .env && chmod 600 .env
```

Fill in `KEEPER_SECRET`, `KEEPER_NAME`, and (first start only, if the keeper should bond)
`OPERATOR_BOND`. The testnet contract addresses are already in the file. To try the keeper
without executing anything, leave `NECTAR_POOL` empty: it then runs observe-only.

## 5. Run with Docker

```bash
docker run -d --name nectar-keeper --restart unless-stopped \
  --env-file .env -p 8080:8080 \
  -v nectar-keeper-data:/data -e BORROWER_CACHE=/data/borrowers.json \
  ghcr.io/nectarlabsio/nectar-keeper:latest

docker logs -f nectar-keeper
curl -s localhost:8080/healthz      # 200 when the last cycle is recent, 503 when stale
curl -s localhost:8080/metrics      # Prometheus metrics
```

The image is a static binary on `distroless/static` running as uid 65532, with no shell. Its
`HEALTHCHECK` runs `/keeper healthcheck`, which probes `/healthz`; `docker ps` shows it as
`healthy` / `unhealthy`. `/keeper version` prints the build version.

Build it yourself instead of pulling:

```bash
git clone https://github.com/NectarLabsio/nectar-keeper && cd nectar-keeper
docker build -t nectar-keeper .
docker run --rm --env-file .env -p 8080:8080 nectar-keeper
```

A healthy start logs, in order: `keeper starting`, `operator ... active=true`,
`line id=1 market=CCOF..4BMC ... active=true`, `blend pool configured ... has_line=true`,
`API server listening`, `keeper started`, and then one `pool scan` and `cycle complete` per
`POLL_INTERVAL`.

## 6. Testnet sandbox walk-through

1. **Observe-only.** Start with `NECTAR_POOL` empty and
   `BLEND_POOLS=CCOF7FHC7L7RCB2SAILUA4RINWHRXXKUA4DCWHI74Z43LUW5QXSP4BMC:monitor`. Expect
   `NECTAR_POOL unset: observe-only`, then `pool scan ... positions=N` and one `position ... hf=`
   line per borrower each cycle. Nothing is signed. This is a good check of RPC connectivity.
2. **Bond.** Follow section 3. Restart with `OPERATOR_BOND=10000000000` or bond by hand, and
   look for `operator ... active=true`.
3. **Execute.** Set `NECTAR_POOL` and `NECTAR_LINES=1` (the `.env.example` defaults) and restart.
   Expect `line id=1 ... active=true` and `blend pool configured ... has_line=true`.
4. **Watch a liquidation.** When a position on the pool goes underwater (HF below 1), the keeper
   logs `underwater` and opens the auction (`auction created`). Blend auctions start with the
   lot near zero and grow it every ledger, so the keeper waits, logging
   `task not executed ... not profitable yet (0.8123 < 1.0200)`. After roughly 200 ledgers
   (about 17 minutes) the ratio crosses `MIN_PROFIT`, the simulation passes and you see
   `line 1 executed: draw ..., profit ~...` followed by `task executed ... tx=<hash>`. Look the
   hash up on `https://stellar.expert/explorer/testnet/tx/<hash>`: the operator receives its
   keeper share in USDC in that transaction.

On testnet, positions only go underwater when someone moves the mock oracle price. The Nectar
team does this for scheduled sandbox sessions; `cmd/bench` is the harness that does it for the
benchmark (it needs the deployer key, which operators do not have).

## 7. How profit and fees work

For one execution with draw `D`:

1. The pool sends `D` USDC to the line's executor.
2. The executor fills the Blend auction: it repays the borrower's USDC debt (the bid) and
   receives the borrower's collateral (the lot). It sells the collateral through the line's
   route, with a minimum output of the oracle value less the route's slippage bound.
3. The executor returns everything to the pool. The pool requires
   `cash_after ≥ cash_before`; anything above is the **profit** `P`. Otherwise the whole
   transaction reverts (`NotProfitable`).
4. `P` goes through the pool's waterfall (income kind *Discount*):

   | Share | Testnet setting | Goes to |
   | --- | --- | --- |
   | `keeper_bps` of P | 1000 (10%) | **The operator**, paid in USDC in the same transaction |
   | `fee_discount_bps` of P | 1000 (10%) | Protocol fees |
   | The rest | 80% | Senior and junior depositors, junior weighted ×3 by assets |

What the operator spends:

- **XLM transaction fees** for `new_auction` (opening the auction) and `execute`. Both are
  Soroban calls; the keeper uses the fee the simulation asks for.
  `docs/BENCHMARKS.md` has measured numbers.
- **Nothing else for line liquidations.** No USDC leaves the operator's account; the draw is the
  pool's.
- **Bad-debt fills** (optional, `BAD_DEBT_MAX_SPEND`) are different: they use the operator's own
  USDC, receive backstop LP tokens rather than collateral, and are the operator's risk. Set
  `BAD_DEBT_MAX_SPEND=0` to turn them off.

When it submits: the auction's lot/bid ratio must reach `MIN_PROFIT` (default 1.02), and the
simulated `execute` profit must be at least `(MIN_PROFIT − 1) × D`. The draw is the auction's
USDC bid plus a 1% buffer, capped by the line's headroom (`min(per_exec_cap, notional_cap − used)`);
when the cap binds the keeper fills the largest whole percentage that fits.

Several keepers can watch the same pool. The first valid `execute` wins the auction; the others'
simulations then fail and nothing is spent beyond simulation.

## 8. Monitoring

### Endpoints

- `GET /healthz`: `200` while the last successful cycle (or process start, before the first
  one) is within `HEALTH_STALE_SECS`; `503` otherwise. The body is JSON:
  `{"status":"ok","last_success":"...","seconds_since_success":4.2,"stale_after_seconds":120,...}`.
  A cycle counts as successful when at least one protocol scan succeeded. Used by the Docker
  `HEALTHCHECK` and the Railway deploy health check.
- `GET /metrics`: Prometheus text format. Scrape it every 15–60 s.
- `GET /api/state`, `GET /api/performance`, `GET /api/events` (SSE): dashboard JSON.

### Metrics

| Metric | Type | Meaning |
| --- | --- | --- |
| `nectar_cycles_total` / `nectar_cycle_failures_total` | counter | Cycles run / cycles where every scan failed |
| `nectar_cycle_duration_seconds` | histogram | Cycle wall time (also `nectar_cycle_duration_ms`, last cycle) |
| `nectar_cycle_overruns_total` | counter | Cycles longer than `POLL_INTERVAL` |
| `nectar_last_successful_cycle_timestamp_seconds` | gauge | Unix time of the last successful cycle |
| `nectar_tasks_found_total{protocol,type}` / `nectar_tasks_last_cycle` | counter / gauge | Actionable tasks discovered |
| `nectar_preflight_refusals_total{error}` | counter | Executions the pool refused in preflight or simulation, by pool error name (`unknown` when uncoded) |
| `nectar_executes_submitted_total` / `_succeeded_total` / `_failed_total` | counter | `execute` transactions sent / landed / not landed |
| `nectar_task_errors_total{protocol}` | counter | Task executions that errored (RPC, auction reads) |
| `nectar_profit_usdc_total` / `nectar_drawn_usdc_total` | counter | Simulated profit and line capital of landed executes, USDC base units (7 decimals) |
| `nectar_execute_fees_stroops_total` | counter | Fees charged for landed `execute` transactions |
| `nectar_liquidations_total` | counter | Successful auction fills |
| `nectar_rpc_requests_total{method}` / `nectar_rpc_errors_total{method}` | counter | Soroban RPC and Horizon calls |
| `nectar_rpc_latency_seconds{method}` | histogram | RPC latency |
| `nectar_operator_balance{asset="XLM"\|"USDC"}` | gauge | Operator balances, whole units (refreshed every 60 s) |
| `nectar_operator_active` | gauge | 1 when the operator is active in the registry |
| `nectar_line_headroom_usdc{line}` / `nectar_line_used_usdc{line}` / `nectar_line_active{line}` | gauge | Per-line capacity |
| `nectar_pool_paused` | gauge | 1 when the guardian paused the pool |
| `nectar_breaker_tripped{collateral}` | gauge | 1 when a line collateral's circuit breaker is tripped |
| `nectar_pool_senior_assets` / `nectar_pool_junior_assets` | gauge | Tranche assets, base units |
| `nectar_borrowers_tracked` / `nectar_borrowers_with_debt` | gauge | Borrower index size |
| `nectar_alerts_firing` / `nectar_alerts_sent_total` | gauge / counter | Built-in alerter state |

### Alerts

The keeper has a built-in alerter, so a single operator needs no Alertmanager. Set
`ALERT_WEBHOOK_URL` to a Discord or Slack incoming webhook, a Telegram
`https://api.telegram.org/bot<token>/sendMessage` URL (plus `ALERT_TELEGRAM_CHAT_ID`), or any
endpoint that accepts JSON. Every message is one POST of:

```json
{"text": "[CRITICAL] nectar-keeper my-keeper: RPC down: 5 consecutive failed calls: ...",
 "content": "<same text>", "alert": "rpc_down", "severity": "critical",
 "summary": "RPC down: ...", "keeper": "my-keeper", "ts": "<RFC3339>"}
```

| Alert | Fires when | Severity |
| --- | --- | --- |
| `stale_cycle` | No successful cycle for `ALERT_STALE_MINUTES` | critical |
| `low_xlm` | Operator XLM below `ALERT_MIN_XLM` | warning |
| `execute_failures` | `ALERT_EXECUTE_FAILURES` consecutive failed executions (sent but not landed, or errored) | critical |
| `pool_paused` | The NectarPool is paused | warning |
| `breaker:<collateral>` | A line collateral's circuit breaker is tripped | warning |
| `rpc_down` | `ALERT_RPC_FAILURES` consecutive failed RPC/Horizon calls | critical |

Rules are evaluated every 30 s on their own goroutine, so a hung cycle still raises
`stale_cycle`. An alert that keeps firing is repeated at most every `ALERT_COOLDOWN_SECS`; when it
clears, one `resolved` message is sent. No more than `ALERT_MAX_PER_HOUR` messages go out per
rolling hour in total. Without a webhook, alerts are written to the log as `WARN alert ...`.

## 9. Troubleshooting by pool error

The keeper names NectarPool errors in its logs, e.g.
`execute simulation refused: CollateralPaused` or `not opening auction: pool refuses execution: OperatorInactive`.
Codes are from `nectar-contracts/contracts/nectar-pool/src/errors.rs` (the keeper's table is
`nectar/pool.go` `poolErrors`).

| Code | Name | What it means | What to do |
| --- | --- | --- | --- |
| 1 | `InvalidConfig` | A pool config value is out of range | Protocol-side; report it |
| 2 | `InvalidAmount` | Draw ≤ 0 | Keeper bug if seen on `execute`; report it |
| 4 | `MathOverflow` | Arithmetic overflow | Report it with the log line |
| 5 | `Paused` | The guardian paused the pool | Wait. The keeper skips the line while paused |
| 11 | `Illiquid` | The pool can't raise enough cash for the draw | Transient; it retries next cycle |
| 15 | `NotConfigured` | Oracles or the collateral's breaker are not set | Protocol-side |
| 17 | `NoDexFeed` | No DEX feed for the collateral | Protocol-side |
| 18 | `CollateralPaused` | The collateral's circuit breaker is tripped (stale price or feed deviation) | Wait for the guardian to clear it once feeds are healthy |
| 19 | `OracleUnavailable` | No fresh, consistent oracle price | Usually transient; persists if the oracle stops updating |
| 20 | `Unauthorized` | Guardian/admin-only call | Not reachable from the keeper |
| 22 | `LineNotFound` | `NECTAR_LINES` names a line that doesn't exist | Fix `NECTAR_LINES` |
| 24 | `Reentrant` | Pool lock held | Should never happen; report it |
| 25 | `LineInactive` | Line closed, deactivated or expired | Remove it from `NECTAR_LINES` |
| 26 | `PremiumExhausted` | The line's prepaid premium ran out and the grace period passed | Line owner must top up; nothing for the operator to do |
| 27 | `LineCapExceeded` | Draw above `per_exec_cap` or remaining notional | Normally prevented by the keeper's sizing. Persistent: the line is fully used |
| 28 | `OperatorInactive` | The operator is not active in the registry | Bond (section 3) or check for deactivation/exit |
| 29 | `NotProfitable` | The executor returned less than it was given | The sale price moved between simulation and landing, or the route is thin. Raise `MIN_PROFIT` |
| 31 | `BufferBreached` | Supplying to the adapter would breach the cash buffer | Not reachable from `execute` |

Other messages:

| Log | Meaning |
| --- | --- |
| `operator not active in the registry` at startup | Not bonded. Set `OPERATOR_BOND` or bond by hand |
| `operator registration failed ... #5` | `BondTooLow`: bond below `min_bond` |
| `operator registration failed` with a balance/trustline error | The operator lacks USDC or the USDC trustline |
| `pool configured active does not list the vault's USDC` (exits) | `USDC_CONTRACT` doesn't match the pool, or the pool should be `:monitor` |
| `line N has no headroom` / `line N expired` / `line N inactive` | Read from the line before simulating; same remedies as 27 / 25 |
| `not profitable yet (x < y)` | Normal while an auction matures |
| `auction past the price curve ... waiting for t=500` | The auction aged out unfilled; the keeper deletes and reopens it at t=500 |
| `execute not landed: ...` | Submission failed or timed out without landing. No capital at risk; next cycle re-reads the auction |
| `cycle exceeded poll interval` | RPC slow or too many borrowers for `POLL_INTERVAL`; raise it or use a faster RPC |
| `KEEPER_SECRET is not a valid Stellar secret seed` (exits 1) | The variable is empty, truncated or a public key |

A note on codes: the line executor has its own error codes (`InvalidParams` 2, `PoolNotAllowed` 3,
`NoRoute` 4, `OracleUnavailable` 5, `MathOverflow` 6). When the executor fails inside `execute`,
the first contract error in the message is the executor's, and the keeper's table names it as if
it were the pool's (an executor `#5` shows as `Paused`). If a refusal doesn't match the pool's
state, check the executor codes too.

## 10. Security notes

- **Key handling.** `KEEPER_SECRET` controls the operator account: its XLM, its keeper earnings and
  the bond's exit. Keep it in a secret store (Railway/Docker secrets, a `chmod 600` env file
  outside any repository). Never bake it into an image, a compose file in git, or a shell history
  (`stellar keys show` output included). The keeper never logs it.
- **Dedicated account.** Use the operator key for nothing else. Two processes signing from one
  account race for the sequence number and both see failed submissions.
- **Earnings.** Keeper shares accumulate as USDC on the operator account. Sweep them to cold storage
  periodically so a leaked key loses as little as possible.
- **Least exposure.** The keeper needs no inbound traffic. Don't publish port 8080 to the internet
  unless you need the dashboard or faucet there; scrape `/metrics` over a private network.
  The faucet is off unless `FAUCET_SECRET` is set, and must never use the operator or an admin key.
- **Capital.** Line liquidations never touch the operator's USDC. The only operator-funded path is
  the bad-debt fill, capped by `BAD_DEBT_MAX_SPEND` (set it to `0` to disable).
- **Image.** Distroless, non-root (uid 65532), no shell. Pin a version tag in production rather
  than `latest`.

## 11. Environment variable reference

Required:

| Variable | Default | Description |
| --- | --- | --- |
| `KEEPER_SECRET` | — | Operator secret seed (`S...`). Signs auctions and executes, pays fees |
| `REGISTRY_CONTRACT` | — | OperatorRegistry contract |

Execution:

| Variable | Default | Description |
| --- | --- | --- |
| `NECTAR_POOL` | empty | NectarPool contract. Empty = observe-only |
| `NECTAR_LINES` | empty | Comma-separated line ids to execute. Required when `NECTAR_POOL` is set |
| `USDC_CONTRACT` | empty | The pool's USDC SAC. Active pools must list it as a reserve or the keeper refuses to start |
| `KEEPER_NAME` | `nectar-keeper-1` | Registry name (≤ 64 chars) and log tag |
| `MIN_PROFIT` | `1.02` | Minimum lot/bid ratio, and minimum simulated profit as `(MIN_PROFIT − 1) × draw` |
| `POLL_INTERVAL` | `10` | Seconds between cycles, 3–300 |
| `OPERATOR_BOND` | `0` | USDC base units to bond at startup if not active. `0` never registers |

Network:

| Variable | Default | Description |
| --- | --- | --- |
| `SOROBAN_RPC` | `https://soroban-testnet.stellar.org:443` | Soroban RPC endpoint |
| `HORIZON_URL` | `https://horizon-testnet.stellar.org` | Horizon (account sequence numbers) |
| `NETWORK_PASSPHRASE` | `Test SDF Network ; September 2015` | Mainnet: `Public Global Stellar Network ; September 2015` |

Discovery and state:

| Variable | Default | Description |
| --- | --- | --- |
| `BLEND_POOLS` | empty | Extra pools, `ADDR[:active|monitor[:POOL_USDC]]`. Line pools are added automatically |
| `BLEND_POOL` | empty | Legacy single pool, used only when `BLEND_POOLS` is empty |
| `BORROWER_CACHE` | empty | Path for the borrower index, e.g. `/data/borrowers.json`. Without it each start re-scans the RPC retention window (~7 days) and cannot see borrowers idle longer than that |
| `WATCH_ADDRESSES` | empty | Addresses probed every cycle, in addition to event discovery |

Bad-debt path (operator float):

| Variable | Default | Description |
| --- | --- | --- |
| `BAD_DEBT_MAX_SPEND` | `1000000000` (100 USDC) | Max operator USDC per bad-debt fill, stroops. `0` disables |
| `BAD_DEBT_LP_HAIRCUT_BPS` | `5000` | Discount on backstop LP value in the profitability check |
| `SOROSWAP_ROUTER` | empty | Router for LP/collateral exits after a bad-debt fill |
| `PHOENIX_ROUTER` | empty | Phoenix pair, fallback DEX |
| `SLIPPAGE_BPS` | `100` | Exit swap slippage bound |

Other:

| Variable | Default | Description |
| --- | --- | --- |
| `API_PORT` | `8080` | HTTP port for `/healthz`, `/metrics` and the dashboard API |
| `DEFINDEX_VAULT` | empty | DeFindex vault to monitor for rebalancing |
| `DEFINDEX_DRIFT_BPS` | `500` | Rebalance drift threshold |
| `FAUCET_SECRET` | empty | Testnet USDC faucet treasury key. Empty disables the faucet |
| `FAUCET_AMOUNT` | `10000000000` | Stroops per faucet claim |
| `FAUCET_COOLDOWN_SECS` | `3600` | Per-address faucet cooldown |

Health and alerting:

| Variable | Default | Description |
| --- | --- | --- |
| `HEALTH_STALE_SECS` | `max(120, 6 × POLL_INTERVAL)` | `/healthz` returns 503 after this long without a successful cycle |
| `ALERT_WEBHOOK_URL` | empty | Webhook for alerts (secret). Empty: alerts are only logged |
| `ALERT_TELEGRAM_CHAT_ID` | empty | Added as `chat_id` for Telegram's `sendMessage` |
| `ALERT_STALE_MINUTES` | `5` | `stale_cycle` threshold |
| `ALERT_MIN_XLM` | `20` | `low_xlm` threshold in XLM. `0` disables |
| `ALERT_EXECUTE_FAILURES` | `3` | `execute_failures` threshold |
| `ALERT_RPC_FAILURES` | `5` | `rpc_down` threshold |
| `ALERT_COOLDOWN_SECS` | `1800` | Minimum interval between repeats of one firing alert |
| `ALERT_MAX_PER_HOUR` | `20` | Global cap on alert messages per rolling hour |
