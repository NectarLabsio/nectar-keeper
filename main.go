package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/stellar/go/keypair"

	"github.com/nectarlabsio/nectar-keeper/adapters"
	blendadapter "github.com/nectarlabsio/nectar-keeper/adapters/blend"
	defindexadapter "github.com/nectarlabsio/nectar-keeper/adapters/defindex"
	"github.com/nectarlabsio/nectar-keeper/alert"
	"github.com/nectarlabsio/nectar-keeper/blend"
	"github.com/nectarlabsio/nectar-keeper/dex"
	"github.com/nectarlabsio/nectar-keeper/nectar"
	"github.com/nectarlabsio/nectar-keeper/soroban"
)

const maxSSEClients = 100

// LiquidationRecord is appended on every successful auction fill.
type LiquidationRecord struct {
	User      string    `json:"user"`
	Block     int64     `json:"block"`
	Drew      int64     `json:"drew"`
	Profit    int64     `json:"profit"`
	TxHash    string    `json:"tx_hash,omitempty"`
	Keeper    string    `json:"keeper,omitempty"`
	Timestamp time.Time `json:"ts"`
}

// maxLiquidationRecords bounds the in-memory fill history (and the
// /api/performance payload) on long-lived keepers; the chain remains the
// authoritative full history.
const maxLiquidationRecords = 200

// KeeperStat tracks per-keeper performance metrics.
type KeeperStat struct {
	Name         string `json:"name"`
	Address      string `json:"address"`
	Liquidations int    `json:"liquidations"`
	TotalProfit  int64  `json:"total_profit"`
}

// appMetrics are updated atomically to avoid lock contention.
type appMetrics struct {
	cyclesTotal       atomic.Int64
	liquidationsTotal atomic.Int64
	sseActive         atomic.Int64
	// cycleMillis / borrowersTracked / borrowersDebtors are the D3 cost
	// signals. Discovery grows the probed set over time, and each probe is a
	// sequential RPC round-trip, so cycle duration against POLL_INTERVAL is the
	// number that decides whether the keeper still keeps up.
	cycleMillis       atomic.Int64
	cycleOverruns     atomic.Int64
	borrowersTracked  atomic.Int64
	borrowersDebtors  atomic.Int64
	discoveryTruncate atomic.Int64
}

// State is the shared data bag for HTTP handlers and the keeper loop.
type State struct {
	mu           sync.RWMutex
	Keepers      []keeperRow            `json:"keepers"`
	Positions    []posRow               `json:"positions"`
	Events       []string               `json:"events"`
	Pool         *PoolSnapshot          `json:"pool"`
	Liquidations []LiquidationRecord    `json:"liquidations"`
	KeeperStats  map[string]*KeeperStat `json:"keeper_stats"`

	// subsMu guards the SSE subscriber list independently to prevent
	// addEvent from holding the data lock while iterating channels.
	subsMu sync.Mutex
	subs   []chan string
}

// PoolSnapshot is the NectarPool state the keeper refreshes each cycle.
// Amounts are USDC base units (7 decimals).
type PoolSnapshot struct {
	SeniorAssets int64     `json:"senior_assets"`
	JuniorAssets int64     `json:"junior_assets"`
	Paused       bool      `json:"paused"`
	Lines        []lineRow `json:"lines"`
}

type lineRow struct {
	ID          uint64 `json:"id"`
	Market      string `json:"market"`
	Collateral  string `json:"collateral"`
	Active      bool   `json:"active"`
	NotionalCap int64  `json:"notional_cap"`
	Used        int64  `json:"used"`
	Executions  uint64 `json:"executions"`
	TotalProfit int64  `json:"total_profit"`
}

type keeperRow struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Active  bool   `json:"active"`
}

type posRow struct {
	Address string  `json:"address"`
	HF      float64 `json:"hf"`
	Pool    string  `json:"pool,omitempty"`
}

// poolMode renders a BlendPoolConfig.Monitor flag for logs.
func poolMode(monitor bool) string {
	if monitor {
		return "monitor"
	}
	return "active"
}

var (
	state  = &State{KeeperStats: map[string]*KeeperStat{}}
	appMet = &appMetrics{}
)

// Keeper runs a set of protocol adapters each cycle. Capital for liquidations
// comes from Nectar lines inside each execute transaction; the keeper holds none.
type Keeper struct {
	rpc       *soroban.Client
	kp        *keypair.Full
	cfg       Config
	pool      *nectar.Pool // nil when NECTAR_POOL is unset (observe-only)
	borrowers *blend.BorrowerIndex
	protocols []adapters.ProtocolAdapter
}

// addEvent appends msg to the ring-buffer and broadcasts to SSE subscribers.
// Subscriber channels are iterated outside the data lock to avoid deadlock.
func (s *State) addEvent(msg string) {
	s.mu.Lock()
	if len(s.Events) >= 100 {
		s.Events = s.Events[1:]
	}
	s.Events = append(s.Events, msg)
	s.mu.Unlock()

	payload, _ := json.Marshal(map[string]string{"msg": msg})
	p := string(payload)

	// copy subscriber list under its own lock, then send without any lock held
	s.subsMu.Lock()
	subs := make([]chan string, len(s.subs))
	copy(subs, s.subs)
	s.subsMu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- p:
		default: // drop when buffer full — subscriber is slow
		}
	}
}

func (s *State) subscribe() chan string {
	ch := make(chan string, 32)
	s.subsMu.Lock()
	s.subs = append(s.subs, ch)
	s.subsMu.Unlock()
	return ch
}

func (s *State) unsubscribe(ch chan string) {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	for i, c := range s.subs {
		if c == ch {
			s.subs = append(s.subs[:i], s.subs[i+1:]...)
			return
		}
	}
}

// version is stamped at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	// Subcommands that must not need a full configuration: the container
	// HEALTHCHECK runs `keeper healthcheck` inside a distroless image that has
	// no shell, curl or wget.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(runHealthcheck(apiPort()))
		case "version", "--version", "-v":
			fmt.Println(version)
			return
		}
	}

	_ = godotenv.Load()
	cfg := LoadConfig()
	initLog(cfg.KeeperName)

	kp, err := keypair.ParseFull(cfg.SecretKey)
	if err != nil {
		// Never echo the key or any part of it. Exit non-zero so a supervisor
		// (Docker, Railway ON_FAILURE) sees the failure instead of a clean stop.
		logErr("KEEPER_SECRET is not a valid Stellar secret seed (S...)", "key_len", len(cfg.SecretKey))
		os.Exit(1)
	}
	logInfo("keeper starting", "version", version)

	rpc := soroban.NewClient(cfg.RpcURL)
	rpc.Observe = observeRPC
	healthStaleAfter = cfg.HealthStaleAfter

	reg := &nectar.Registry{RPC: rpc, Passphrase: cfg.Passphrase, HorizonURL: cfg.HorizonURL, ID: cfg.RegistryID}
	active, err := reg.IsActive(kp.Address())
	switch {
	case err != nil:
		logWarn("operator status unreadable", "err", err)
	case !active && cfg.OperatorBond > 0:
		// Bonding moves the operator's own USDC into the registry; it only
		// happens when the operator set OPERATOR_BOND explicitly.
		logInfo("registering operator", "name", cfg.KeeperName, "bond", cfg.OperatorBond)
		if err := reg.Register(kp, cfg.KeeperName, cfg.OperatorBond); err != nil {
			logWarn("operator registration failed", "err", err)
		} else {
			active = true
		}
	case !active:
		logWarn("operator not active in the registry: executions will be refused (set OPERATOR_BOND to register)")
	}
	logInfo("operator", "address", kp.Address(), "active", active)

	state.mu.Lock()
	state.Keepers = append(state.Keepers, keeperRow{
		Name:    cfg.KeeperName,
		Address: kp.Address(),
		Active:  active,
	})
	state.KeeperStats[cfg.KeeperName] = &KeeperStat{
		Name:    cfg.KeeperName,
		Address: kp.Address(),
	}
	state.mu.Unlock()

	// Build the protocol adapters this keeper runs each cycle. The DEX client is
	// shared by adapters that convert collateral; nil when no router is set.
	var dexc *dex.SwapClient
	if cfg.SoroswapRouter != "" || cfg.PhoenixRouter != "" {
		dexc = dex.NewSwapClient(rpc, dexConfig(cfg))
	}
	k := &Keeper{rpc: rpc, kp: kp, cfg: cfg}
	if cfg.NectarPool != "" {
		k.pool = &nectar.Pool{RPC: rpc, Passphrase: cfg.Passphrase, HorizonURL: cfg.HorizonURL, ID: cfg.NectarPool}
	}
	// Map each line to the Blend pool it serves. A pool with no line is
	// scanned and reported but its auctions are not filled.
	lineFor := map[string]uint64{}
	if k.pool != nil {
		for _, id := range cfg.LineIDs {
			// A line that can't be read at startup would leave its Blend pool
			// without an adapter for the life of the process, so retry and then
			// exit non-zero for the supervisor to restart us, rather than run
			// on silently doing nothing.
			l, err := readLineWithRetry(k.pool, id, 5, 2*time.Second)
			if err != nil {
				logErr("line unreadable at startup: exiting so the supervisor restarts the keeper", "line", id, "err", err)
				os.Exit(1)
			}
			if prev, dup := lineFor[l.Market]; dup {
				logWarn("two lines serve one Blend pool; using the first", "pool", short(l.Market), "kept", prev, "ignored", id)
				continue
			}
			lineFor[l.Market] = id
			logInfo("line", "id", id, "market", short(l.Market), "collateral", short(l.Collateral),
				"active", l.Active, "notional_cap", l.NotionalCap, "per_exec_cap", l.PerExecCap)
			if len(cfg.BlendPools) == 0 || !hasPool(cfg.BlendPools, l.Market) {
				cfg.BlendPools = append(cfg.BlendPools, BlendPoolConfig{Addr: l.Market})
			}
		}
	} else {
		logWarn("NECTAR_POOL unset: observe-only, no executions")
	}
	k.cfg = cfg
	// One shared borrower index across every Blend pool. A cold start always
	// works — it backfills the RPC's whole retention window — but it is not a
	// free equivalent: borrowers idle longer than that window (~7 days) have no
	// events left to be rediscovered from, so starting without a cache is a
	// real, if bounded, loss of coverage. Say so rather than shrug.
	borrowers := blend.NewBorrowerIndex(cfg.BorrowerCache)
	if err := borrowers.Load(); err != nil {
		logWarn("borrower cache unreadable — rebuilding by backfill; borrowers idle longer than the RPC retention window will stay invisible until they next transact",
			"path", cfg.BorrowerCache, "err", err)
	} else if cfg.BorrowerCache != "" {
		logInfo("borrower cache", "path", cfg.BorrowerCache)
	} else {
		logWarn("BORROWER_CACHE unset — the borrower set is rebuilt from the RPC retention window on every start; borrowers idle longer than that window are not rediscoverable (pin them with WATCH_ADDRESSES)")
	}
	k.borrowers = borrowers
	if len(cfg.WatchAddresses) > 0 {
		logInfo("watch addresses (additive to event discovery)", "count", len(cfg.WatchAddresses))
	}

	// One Blend adapter per configured pool (BLEND_POOLS, or legacy BLEND_POOL).
	cfg.BlendPools = verifySettleAssets(rpc, cfg)
	for _, pc := range cfg.BlendPools {
		var linePool *nectar.Pool
		lineID, hasLine := lineFor[pc.Addr]
		if hasLine {
			linePool = k.pool
		}
		k.protocols = append(k.protocols, blendadapter.NewAdapter(blendadapter.Config{
			PoolAddr:          pc.Addr,
			Monitor:           pc.Monitor,
			PoolUsdc:          pc.PoolUsdc,
			Pool:              linePool,
			LineID:            lineID,
			MinProfit:         cfg.MinProfit,
			HorizonURL:        cfg.HorizonURL,
			Passphrase:        cfg.Passphrase,
			UsdcAddr:          cfg.UsdcAddr,
			Index:             borrowers,
			WatchAddresses:    cfg.WatchAddresses,
			KeeperAddress:     kp.Address(),
			BadDebtMaxSpend:   cfg.BadDebtMaxSpend,
			BadDebtHaircutBps: cfg.BadDebtHaircutBps,
		}, dexc))
		logInfo("blend pool configured", "pool", short(pc.Addr), "mode", poolMode(pc.Monitor), "line", lineID, "has_line", hasLine)
	}
	if cfg.DeFindexVault != "" {
		k.protocols = append(k.protocols, defindexadapter.NewAdapter(defindexadapter.Config{
			VaultAddr:      cfg.DeFindexVault,
			HorizonURL:     cfg.HorizonURL,
			Passphrase:     cfg.Passphrase,
			DriftThreshold: float64(cfg.DriftBps) / 10000.0,
		}))
	}
	logInfo("adapters registered", "count", len(k.protocols))

	// Install adapter log hooks so auction/swap outcomes reach the keeper log
	// instead of vanishing inside the adapter.
	blendadapter.SetLoggers(
		func(msg, pool, user string, pct int, startBlock int64) {
			logInfo(msg, "pool", short(pool), "user", short(user), "percent", pct, "start_block", startBlock)
		},
		func(msg, asset string, amount int64, err error) {
			if err != nil {
				logWarn(msg, "asset", short(asset), "amount", amount, "err", err)
				return
			}
			logInfo(msg, "asset", short(asset), "amount", amount)
		},
	)

	initFaucet(rpc, cfg)

	go serveHTTP(cfg.APIPort)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	al := alert.New(alert.Config{
		WebhookURL:       cfg.AlertWebhookURL,
		TelegramChatID:   cfg.AlertTelegramChatID,
		Keeper:           cfg.KeeperName,
		Cooldown:         cfg.AlertCooldown,
		MaxPerHour:       cfg.AlertMaxPerHour,
		StaleAfter:       cfg.AlertStaleAfter,
		MinXLM:           cfg.AlertMinXLM,
		ExecFailures:     cfg.AlertExecFailures,
		RPCFailures:      cfg.AlertRPCFailures,
		NotifyOnResolved: true,
		OnSendError: func(m alert.Message, err error) {
			logWarn("alert delivery failed", "key", m.Key, "err", err)
		},
	}, nil)
	if al.Enabled() {
		logInfo("alerting enabled", "stale_after", cfg.AlertStaleAfter, "min_xlm", cfg.AlertMinXLM,
			"exec_failures", cfg.AlertExecFailures, "rpc_failures", cfg.AlertRPCFailures, "cooldown", cfg.AlertCooldown)
	} else {
		logInfo("alerting disabled (ALERT_WEBHOOK_URL unset): alerts are logged only")
	}
	probe := &operatorProbe{rpc: rpc, passphrase: cfg.Passphrase, address: kp.Address(), usdc: cfg.UsdcAddr, registry: reg}
	go runMonitor(ctx, probe, al, 30*time.Second, 60*time.Second)

	ticker := time.NewTicker(time.Duration(cfg.PollInterval) * time.Second)
	defer ticker.Stop()

	logInfo("keeper started", "pools", len(cfg.BlendPools), "interval", cfg.PollInterval)

	for {
		select {
		case <-ctx.Done():
			logInfo("shutdown signal received, exiting")
			// Persist what discovery learned before going down, so the next
			// start resumes instead of re-backfilling the whole window.
			if err := k.borrowers.Save(); err != nil {
				logWarn("borrower cache not saved on shutdown", "err", err)
			}
			return
		case <-ticker.C:
			appMet.cyclesTotal.Add(1)
			started := time.Now()
			err := k.cycle()
			if err != nil {
				km.cycleFailures.Inc()
				logWarn("cycle error", "err", err)
				state.addEvent(fmt.Sprintf("cycle error: %v", err))
			}
			done := time.Now()
			health.cycleDone(done, err == nil)
			if err == nil {
				km.lastSuccessTS.Set(float64(done.Unix()))
			}
			elapsed := done.Sub(started)
			km.cycleSeconds.Observe(elapsed.Seconds())
			appMet.cycleMillis.Store(elapsed.Milliseconds())
			tracked, debtors := appMet.borrowersTracked.Load(), appMet.borrowersDebtors.Load()
			// The cycle runs inline on this goroutine, so a cycle longer than
			// the poll interval silently coalesces ticks. Say so out loud —
			// with the set size, because that is what drives the cost.
			if elapsed > time.Duration(cfg.PollInterval)*time.Second {
				appMet.cycleOverruns.Add(1)
				logWarn("cycle exceeded poll interval", "ms", elapsed.Milliseconds(),
					"interval_ms", cfg.PollInterval*1000, "tracked", tracked, "debtors", debtors)
			} else {
				logInfo("cycle complete", "ms", elapsed.Milliseconds(), "tracked", tracked, "debtors", debtors)
			}
			// Save after the cycle rather than inside it: one write per cycle,
			// skipped entirely when nothing changed.
			if err := k.borrowers.Save(); err != nil {
				logWarn("borrower cache not saved", "err", err)
			}
		}
	}
}

// plannedTask pairs a discovered task with the adapter that produced it, so
// tasks from every protocol can be ordered by priority in one queue.
type plannedTask struct {
	ad   adapters.ProtocolAdapter
	task adapters.Task
}

func (k *Keeper) cycle() error {
	// Scan every protocol first, then execute across protocols in a single
	// priority order — a critical Blend liquidation must not wait behind a
	// routine DeFindex rebalance just because of adapter registration order.
	var planned []plannedTask
	var posRows []posRow
	// Borrower counts are per pool; sum them across adapters before publishing,
	// or a multi-pool keeper reports only whichever pool happened to scan last.
	var cycleTracked, cycleDebtors int64
	scansOK := 0
	var lastScanErr error
	for _, ad := range k.protocols {
		tasks, err := ad.GetTasks(k.rpc)
		if err != nil {
			lastScanErr = err
			logWarn("get tasks failed", "protocol", ad.Name(), "err", err)
			state.addEvent(fmt.Sprintf("%s scan error: %v", ad.Name(), err))
			continue
		}
		scansOK++
		for _, task := range tasks {
			km.tasksFound.Inc(task.Protocol, task.Type)
		}

		// Adapters that report scans (one Blend pool each) surface everything
		// they saw — reserves, oracle prices, every position's HF — regardless
		// of whether any task came out of it.
		if sr, ok := ad.(adapters.ScanReporter); ok {
			if rep := sr.LastScan(); rep != nil {
				logInfo("pool scan", "pool", short(rep.Pool), "mode", poolMode(rep.Monitor),
					"status", rep.Status, "reserves", rep.Reserves,
					"oracle_decimals", rep.OracleDecimals, "positions", len(rep.Positions))
				if d := rep.Discovery; d != nil {
					logInfo("borrower discovery", "pool", short(rep.Pool),
						"backfill", d.Backfill, "from", d.FromLedger, "to", d.ToLedger,
						"events", d.Events, "added", d.Added, "tracked", d.Tracked,
						"debtors", d.Debtors, "probed", d.Probed,
						"pool_load_ms", d.PoolLoadMs, "sync_ms", d.SyncMs, "probe_ms", d.ProbeMs)
					cycleTracked += int64(d.Tracked)
					cycleDebtors += int64(d.Debtors)
					if d.Truncated {
						appMet.discoveryTruncate.Add(1)
						logWarn("borrower discovery truncated — resuming next cycle",
							"pool", short(rep.Pool), "covered_through", d.ToLedger)
					}
					if d.GapAtStart > 0 {
						logWarn("borrower cache predates RPC retention — those ledgers are unreachable",
							"pool", short(rep.Pool), "gap_ledgers", d.GapAtStart)
					}
					if d.ProbeFails > 0 {
						logWarn("position probes failed — those addresses keep their prior state",
							"pool", short(rep.Pool), "failed", d.ProbeFails, "of", d.Probed)
					}
				}
				if rep.Note != "" {
					logWarn("pool scan note", "pool", short(rep.Pool), "note", rep.Note)
				}
				for asset, price := range rep.Prices {
					logInfo("reserve price", "pool", short(rep.Pool), "asset", short(asset), "usd", fmt.Sprintf("%.7f", price))
				}
				if len(rep.Positions) == 0 {
					logInfo("no positions visible", "pool", short(rep.Pool))
				}
				for _, ph := range rep.Positions {
					logInfo("position", "pool", short(rep.Pool), "addr", short(ph.Address), "hf", fmt.Sprintf("%.4f", ph.HF))
					posRows = append(posRows, posRow{Address: ph.Address, HF: ph.HF, Pool: rep.Pool})
					if ph.HF > 0 && ph.HF < 1.0 {
						state.addEvent(fmt.Sprintf("underwater: %s hf=%.4f pool=%s", short(ph.Address), ph.HF, short(rep.Pool)))
					}
				}
			}
		} else {
			for _, task := range tasks {
				// Surface liquidation targets (with their health factor) on the
				// dashboard; rebalance/other task types are not positions and must
				// not push a drift value into the HF field.
				if task.Type == "liquidation" {
					posRows = append(posRows, posRow{Address: task.Target, HF: task.Health})
					if task.Health > 0 && task.Health < 1.0 {
						state.addEvent(fmt.Sprintf("underwater: %s hf=%.4f", short(task.Target), task.Health))
					}
				}
			}
		}
		for _, task := range tasks {
			planned = append(planned, plannedTask{ad: ad, task: task})
		}
	}
	appMet.borrowersTracked.Store(cycleTracked)
	appMet.borrowersDebtors.Store(cycleDebtors)

	km.tasksLastCycle.Set(float64(len(planned)))
	sort.SliceStable(planned, func(i, j int) bool {
		return planned[i].task.Priority > planned[j].task.Priority
	})

	for _, p := range planned {
		task := p.task
		logInfo("executing task", "protocol", task.Protocol, "type", task.Type,
			"target", short(task.Target), "priority", task.Priority)
		res, err := p.ad.Execute(k.rpc, k.kp, task)
		observeResult(task, res, err)
		if err != nil {
			logWarn("execute failed", "protocol", task.Protocol, "type", task.Type,
				"target", short(task.Target), "err", err)
			state.addEvent(fmt.Sprintf("%s %s failed: %s %v", task.Protocol, task.Type, short(task.Target), err))
			continue
		}
		k.recordResult(task, res)
	}
	state.mu.Lock()
	state.Positions = posRows
	state.mu.Unlock()

	snap := k.poolSnapshot()
	snapOK := snap != nil
	if snap != nil {
		state.mu.Lock()
		state.Pool = snap
		state.mu.Unlock()
	}

	// A cycle in which every protocol scan failed saw nothing: it must not
	// count as a successful (liveness-proving) cycle.
	if len(k.protocols) > 0 && scansOK == 0 {
		return fmt.Errorf("all %d protocol scans failed: %w", len(k.protocols), lastScanErr)
	}
	if len(k.protocols) == 0 && k.pool != nil && !snapOK {
		return errors.New("no protocols configured and the NectarPool is unreadable")
	}
	return nil
}

// readLineWithRetry reads a line, retrying with doubling backoff.
func readLineWithRetry(p *nectar.Pool, id uint64, attempts int, backoff time.Duration) (*nectar.Line, error) {
	var err error
	for i := 0; i < attempts; i++ {
		var l *nectar.Line
		if l, err = p.Line(id); err == nil {
			return l, nil
		}
		logWarn("line unreadable, retrying", "line", id, "attempt", i+1, "of", attempts, "err", err)
		if i < attempts-1 {
			time.Sleep(backoff)
			backoff *= 2
		}
	}
	return nil, err
}

// recordResult folds an adapter Result into dashboard state and metrics.
func (k *Keeper) recordResult(task adapters.Task, res *adapters.Result) {
	if res == nil {
		return
	}
	if !res.Success {
		if res.Note != "" {
			logInfo("task not executed", "protocol", task.Protocol, "target", short(task.Target), "note", res.Note)
		}
		return
	}

	logInfo("task executed", "protocol", task.Protocol, "type", task.Type, "target", short(task.Target),
		"drew", res.Drew, "profit", res.Profit, "tx", res.TxHash)
	state.addEvent(fmt.Sprintf("%s %s: %s drew=%d profit=%d", task.Protocol, task.Type, short(task.Target), res.Drew, res.Profit))

	// Liquidation-specific accounting; other task types (e.g. rebalance) only log.
	if task.Type == "liquidation" {
		appMet.liquidationsTotal.Add(1)
		state.mu.Lock()
		if len(state.Liquidations) >= maxLiquidationRecords {
			state.Liquidations = state.Liquidations[1:]
		}
		state.Liquidations = append(state.Liquidations, LiquidationRecord{
			User:      task.Target,
			Block:     res.Block,
			Drew:      res.Drew,
			Profit:    res.Profit,
			TxHash:    res.TxHash,
			Keeper:    k.cfg.KeeperName,
			Timestamp: time.Now().UTC(),
		})
		if ks := state.KeeperStats[k.cfg.KeeperName]; ks != nil {
			ks.Liquidations++
			ks.TotalProfit += res.Profit
		}
		state.mu.Unlock()
	}
}

// poolSnapshot reads the NectarPool figures the dashboard shows. Nil when no
// pool is configured or a read fails (the previous snapshot is kept).
func (k *Keeper) poolSnapshot() *PoolSnapshot {
	if k.pool == nil {
		return nil
	}
	senior, err := k.pool.I128("total_assets")
	if err != nil || !senior.IsInt64() {
		logWarn("pool snapshot: total_assets", "err", err)
		return nil
	}
	junior, err := k.pool.I128("junior_total_assets")
	if err != nil || !junior.IsInt64() {
		logWarn("pool snapshot: junior_total_assets", "err", err)
		return nil
	}
	paused, err := k.pool.Paused()
	if err != nil {
		logWarn("pool snapshot: paused", "err", err)
		return nil
	}
	snap := &PoolSnapshot{SeniorAssets: senior.Int64(), JuniorAssets: junior.Int64(), Paused: paused}
	var lines []*nectar.Line
	breakers := map[string]bool{}
	for _, id := range k.cfg.LineIDs {
		l, err := k.pool.Line(id)
		if err != nil {
			continue
		}
		lines = append(lines, l)
		snap.Lines = append(snap.Lines, lineRow{ID: l.ID, Market: l.Market, Collateral: l.Collateral, Active: l.Active,
			NotionalCap: l.NotionalCap, Used: l.Used, Executions: l.Executions, TotalProfit: l.TotalProfit})
		if _, seen := breakers[l.Collateral]; !seen {
			if tripped, err := k.pool.CollateralPaused(l.Collateral); err == nil {
				breakers[l.Collateral] = tripped
			} else {
				logWarn("pool snapshot: collateral_paused", "collateral", short(l.Collateral), "err", err)
			}
		}
	}
	observePool(snap, lines, breakers)
	return snap
}

func hasPool(pools []BlendPoolConfig, addr string) bool {
	for _, p := range pools {
		if p.Addr == addr {
			return true
		}
	}
	return false
}

// dexConfig projects the keeper Config into the dex package's Config.
func dexConfig(cfg Config) dex.Config {
	return dex.Config{
		HorizonURL:     cfg.HorizonURL,
		Passphrase:     cfg.Passphrase,
		UsdcAddr:       cfg.UsdcAddr,
		SoroswapRouter: cfg.SoroswapRouter,
		PhoenixRouter:  cfg.PhoenixRouter,
		SlippageBps:    cfg.SlippageBps,
	}
}

// ── HTTP handlers ─────────────────────────────────────────────────────────────

func serveHTTP(port string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/state", corsMiddleware(handleState))
	mux.HandleFunc("/api/events", corsMiddleware(handleSSE))
	mux.HandleFunc("/api/performance", corsMiddleware(handlePerformance))
	mux.HandleFunc("/api/faucet/info", corsMiddleware(handleFaucetInfo))
	mux.HandleFunc("/api/faucet", corsMiddleware(handleFaucetClaim))
	mux.HandleFunc("/metrics", handleMetrics)
	mux.HandleFunc("/healthz", handleHealthz)

	addr := ":" + port
	logInfo("API server listening", "addr", addr)
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		// No WriteTimeout: /api/events is a long-lived SSE stream.
		IdleTimeout: 120 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		logErr("API server", "err", err)
	}
}

func corsMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func handleState(w http.ResponseWriter, r *http.Request) {
	state.mu.RLock()
	snap := struct {
		Keepers   []keeperRow   `json:"keepers"`
		Positions []posRow      `json:"positions"`
		Events    []string      `json:"events"`
		Pool      *PoolSnapshot `json:"pool"`
	}{
		Keepers:   state.Keepers,
		Positions: state.Positions,
		Events:    state.Events,
		Pool:      state.Pool,
	}
	state.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(snap); err != nil {
		logWarn("handleState encode error", "err", err)
	}
}

func handleSSE(w http.ResponseWriter, r *http.Request) {
	if appMet.sseActive.Load() >= maxSSEClients {
		http.Error(w, "too many SSE clients", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	appMet.sseActive.Add(1)
	defer appMet.sseActive.Add(-1)

	ch := state.subscribe()
	defer state.unsubscribe(ch)

	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			if _, err := fmt.Fprintf(w, "data: %s\n\n", msg); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

type perfResponse struct {
	Pool         *PoolSnapshot          `json:"pool"`
	KeeperStats  map[string]*KeeperStat `json:"keeper_stats"`
	Liquidations []LiquidationRecord    `json:"liquidations"`
}

func handlePerformance(w http.ResponseWriter, r *http.Request) {
	// Copy under the lock: KeeperStats holds pointers that recordResult
	// mutates, and encoding them after RUnlock races with the cycle.
	state.mu.RLock()
	stats := make(map[string]*KeeperStat, len(state.KeeperStats))
	for k, v := range state.KeeperStats {
		c := *v
		stats[k] = &c
	}
	resp := perfResponse{
		Pool:         state.Pool,
		KeeperStats:  stats,
		Liquidations: append([]LiquidationRecord(nil), state.Liquidations...),
	}
	state.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		logWarn("handlePerformance encode error", "err", err)
	}
}

// verifySettleAssets checks, at startup and against live chain state, that
// every pool configured `active` actually lists Nectar's USDC as a reserve.
// A pool that settles a different asset can never be filled with vault capital
// (docs/FACTS.md "USDC asset bridging"), and trusting the operator's config
// for that is how capital ends up somewhere it cannot come back from.
//
// A definitive mismatch is a configuration error and exits: the operator asked
// for active liquidation on a pool that cannot settle. A check that cannot be
// PERFORMED (RPC down, unreadable pool) does not exit — that would crash-loop
// on a transient outage — the pool is demoted to monitor instead, which is the
// capital-safe direction.
func verifySettleAssets(rpc *soroban.Client, cfg Config) []BlendPoolConfig {
	if cfg.UsdcAddr == "" {
		return cfg.BlendPools
	}
	out := make([]BlendPoolConfig, 0, len(cfg.BlendPools))
	for _, pc := range cfg.BlendPools {
		if pc.Monitor {
			out = append(out, pc)
			continue
		}
		assets, err := blend.ReserveAssets(rpc, cfg.Passphrase, pc.Addr)
		if err != nil {
			logWarn("settle-asset check failed — demoting pool to monitor",
				"pool", short(pc.Addr), "err", err)
			pc.Monitor = true
			out = append(out, pc)
			continue
		}
		found := false
		for _, a := range assets {
			if a == cfg.UsdcAddr {
				found = true
				break
			}
		}
		if !found {
			logErr("pool configured active does not list the vault's USDC as a reserve",
				"pool", short(pc.Addr), "vault_usdc", short(cfg.UsdcAddr), "reserves", len(assets))
			fmt.Fprintf(os.Stderr,
				"BLEND_POOLS: pool %s is active but does not settle %s — refusing to start.\n"+
					"Set it to :monitor, or point USDC_CONTRACT at the asset this pool settles.\n",
				pc.Addr, cfg.UsdcAddr)
			os.Exit(1)
		}
		if pc.PoolUsdc != "" && pc.PoolUsdc != cfg.UsdcAddr {
			logWarn("pool declares a different settle asset — monitor only",
				"pool", short(pc.Addr), "pool_usdc", short(pc.PoolUsdc))
		}
		out = append(out, pc)
	}
	return out
}
