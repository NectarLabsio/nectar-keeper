# Keeper benchmarks (Tranche 3)

Live measurements of the v2 execute path on the testnet deployment
(`nectar-contracts/deployments/testnet.json`), plus the offline stress tests that run in CI.

## Method

`cmd/bench` drives the keeper's own Blend adapter (`adapters/blend`: scan, preflight, open
auction, wait, simulate `NectarPool.execute`, submit), the same code `main.go` runs each cycle,
against the shared testnet deployment:

1. Takes the testnet lock (`mkdir /Volumes/nectarlabs-ws/testnet.lock`, owner written inside;
   waits while another run holds it).
2. Checks preconditions: operator active in the registry, pool not paused, XLM breaker clear,
   line 1 active.
3. Sets USDC 1.00 / XLM 0.12 on both mock oracles and creates `N` fresh borrowers (friendbot
   accounts, USDC trustline), each supplying 9,000 XLM collateral and borrowing 590 USDC
   (health factor ≈ 1.03).
4. Sets the mock router to 0.5% under the crash price, so the executor's oracle floor
   (`max_slippage_bps` 200) passes, and tops up the router's USDC if needed.
5. **Crash:** sets XLM to 0.09 on both oracles (HF ≈ 0.77). `T0` is when the last price
   transaction landed. Prices are re-set every 4 minutes so they never pass the pool's
   600-second staleness limit.
6. Runs keeper cycles every 10 s (`POLL_INTERVAL=10`, `MIN_PROFIT=1.02`), probing only the
   bench borrowers (`WATCH_ADDRESSES`, no event discovery, so other agents' positions are
   untouched), until each borrower has one landed `execute`.
7. Restores USDC 1.00 / XLM 0.12 and the router's previous rate, then releases the lock. This
   also runs on error and on Ctrl-C.

Measured:

| Metric | Definition |
| --- | --- |
| Detection latency | `T0` → start of the first cycle that produced a liquidation task for the borrower |
| Detect-to-fill | That cycle start → the `execute` transaction confirmed |
| Auction age at fill | Ledgers between `new_auction` and the filling `execute` |
| Reaction | Start of the first cycle in which the auction passed the lot/bid gate → `execute` confirmed |
| Execute latency | Wall time of the adapter's `Execute` for the filling call (auction read, sizing, simulation, submit, confirmation) |
| Liquidations per cycle | Landed `execute`s within one cycle |
| Cost | Fee charged on each `execute` (from `getTransaction`), and the operator's total XLM spent (native SAC balance before/after), which also covers the `new_auction` transactions |

Reproduce (needs the deployer and a bonded operator key in `~/.nectar/testnet-keys.json`, mode
0600; borrower keys go to `~/.nectar/bench-keys.json`):

```bash
go run ./cmd/bench -n 5 -out bench-out/run.json
go run ./cmd/bench -restore-only      # recovery: take the lock, restore prices, release
```

## Results (5 liquidations, one run)

Crash 0.12 → 0.09, router rate 0.08955, `MIN_PROFIT=1.02`. All 5 borrowers were liquidated
through line 1, and USDC 1.00 / XLM 0.12 and the router rate were restored afterwards.

| Borrower | Auction age at fill (ledgers) | Detect-to-fill (s) | Reaction (s) | Execute latency (s) | Draw (USDC) | Execute fee (stroops) |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 170 | 885.0 | 20.2 | 12.5 | 446.93 | 23,097,321 |
| 2 | 170 | 896.9 | 32.2 | 11.6 | 446.93 | 48,530 |
| 3 | 171 | 905.8 | 41.0 | 7.7 | 446.93 | 48,530 |
| 4 | 169 | 914.6 | 49.8 | 8.4 | 446.93 | 48,530 |
| 5 | 169 | 926.3 | 61.5 | 11.3 | 446.93 | 48,486 |

| Summary | Value |
| --- | --- |
| Liquidations | 5 / 5 |
| Max liquidations landed in one cycle | **5** (all in cycle 36) |
| Max auctions opened in one cycle | 5 (cycle 1) |
| Detection latency | ~0 s (see note) |
| Detect-to-fill, median | 905.8 s, almost all of it Blend's auction ramp (~170 ledgers) |
| Reaction, median | 41.0 s (fills are sequential: the n-th fill waits for n-1 executes) |
| Execute latency, median | 11.3 s (simulation, submit, confirmation) |
| Cycle time, steady state | 19–26 s for 5 watched borrowers; 67 s for the cycle that opened 5 auctions |
| `execute` fee, steady state | **~48,500 stroops** (0.00485 XLM): 24 read-only and 17 read-write footprint entries, ~13.07M instructions |
| `execute` fee, first fill | 23,097,321 stroops, of which 23,048,793 is rent: the first execute in a while creates or extends persistent entries (line and accounting state). Later fills pay no rent |
| `new_auction` fee | 288,307 stroops each (279,725 rent for the auction entry) |
| Operator XLM spent, total | 24,732,932 stroops: executes 23,291,397 and auction opens 1,441,535 |
| Operator XLM per liquidation | ~337k stroops at steady state (one auction open plus one execute), 4.95M averaged with the first-fill rent |
| Keeper USDC earned (operator balance delta) | 8.95 USDC over 5 fills (~1.79 USDC each) |

Notes:

- **Detection** is ~0 because the harness starts its first cycle as soon as the crash lands, and
  the borrowers are on `WATCH_ADDRESSES`, so no event discovery is needed. In production,
  detection is bounded by `POLL_INTERVAL` plus one scan (19–26 s here), plus discovery lag for
  borrowers that are not yet indexed.
- **Detect-to-fill is set by the protocol, not the keeper.** A Blend user-liquidation auction is
  unprofitable for ~170 ledgers at this price gap. The keeper's own share is the reaction time:
  20 s for the first fill and about 10 s for each one after it.
- **Concurrency.** The cycle executes tasks sequentially in priority order, so one cycle with 5
  ready auctions lands all 5 in ~41 s. The stress tests drive 1,000 tasks across 10 adapters
  through one cycle under `-race`.
- One transient RPC timeout (`latest ledger: context deadline exceeded`) hit borrower 4 in
  cycle 22. The next cycle retried with no intervention.

## Offline stress tests (CI)

`stress_tasks_test.go` runs under `go test -race`:

- one cycle with 1,000 tasks across 10 adapters while `/metrics`, `/healthz`, `/api/state` and
  `/api/performance` are scraped and the alerter evaluates. Each task executes exactly once and
  the counters reconcile.
- global priority ordering over a mixed 1,000-task batch.
- RPC and result observers called from 32 goroutines while metrics are scraped.
- the alert monitor running against a live cycle loop.

These tests found a data race in `/api/performance`, which encoded `KeeperStats` pointers after
releasing the state lock. It is fixed on the same branch.
