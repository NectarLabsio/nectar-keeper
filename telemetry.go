package main

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/nectarlabsio/nectar-keeper/adapters"
	"github.com/nectarlabsio/nectar-keeper/alert"
	"github.com/nectarlabsio/nectar-keeper/metrics"
	"github.com/nectarlabsio/nectar-keeper/nectar"
	"github.com/nectarlabsio/nectar-keeper/soroban"
)

// ── Prometheus metrics ───────────────────────────────────────────────────────

// keeperMetrics are the keeper's /metrics families. The original atomics in
// appMetrics stay the source for the metrics they already back; they are
// exposed through func metrics so existing names and tests keep working.
type keeperMetrics struct {
	reg *metrics.Registry

	cycleFailures   *metrics.Counter
	cycleSeconds    *metrics.Histogram
	lastSuccessTS   *metrics.Gauge
	tasksFound      *metrics.CounterVec // protocol, type
	tasksLastCycle  *metrics.Gauge
	refusals        *metrics.CounterVec // error
	taskErrors      *metrics.CounterVec // protocol
	execSubmitted   *metrics.Counter
	execSucceeded   *metrics.Counter
	execFailed      *metrics.Counter
	profitTotal     *metrics.Counter
	drawnTotal      *metrics.Counter
	feesTotal       *metrics.Counter
	rpcRequests     *metrics.CounterVec   // method
	rpcErrors       *metrics.CounterVec   // method
	rpcLatency      *metrics.HistogramVec // method
	operatorBalance *metrics.GaugeVec     // asset
	operatorActive  *metrics.Gauge
	lineHeadroom    *metrics.GaugeVec // line
	lineUsed        *metrics.GaugeVec // line
	lineActive      *metrics.GaugeVec // line
	poolPaused      *metrics.Gauge
	breakerTripped  *metrics.GaugeVec // collateral
	alertsFiring    *metrics.Gauge
	alertsSent      *metrics.Counter
}

func newKeeperMetrics() *keeperMetrics {
	r := metrics.NewRegistry()
	m := &keeperMetrics{reg: r}

	// Pre-existing names, backed by appMetrics atomics and dashboard state.
	r.NewCounterFunc("nectar_cycles_total", "Number of keeper poll cycles",
		func() float64 { return float64(appMet.cyclesTotal.Load()) })
	r.NewGaugeFunc("nectar_cycle_duration_ms", "Wall time of the most recent keeper cycle",
		func() float64 { return float64(appMet.cycleMillis.Load()) })
	r.NewCounterFunc("nectar_cycle_overruns_total", "Cycles that ran longer than POLL_INTERVAL",
		func() float64 { return float64(appMet.cycleOverruns.Load()) })
	r.NewGaugeFunc("nectar_borrowers_tracked", "Addresses in the event-built borrower index",
		func() float64 { return float64(appMet.borrowersTracked.Load()) })
	r.NewGaugeFunc("nectar_borrowers_with_debt", "Indexed addresses whose last probe saw liabilities",
		func() float64 { return float64(appMet.borrowersDebtors.Load()) })
	r.NewCounterFunc("nectar_discovery_truncated_total", "Event sweeps that hit a cap and resumed later",
		func() float64 { return float64(appMet.discoveryTruncate.Load()) })
	r.NewCounterFunc("nectar_liquidations_total", "Number of successful auction fills",
		func() float64 { return float64(appMet.liquidationsTotal.Load()) })
	r.NewGaugeFunc("nectar_pool_senior_assets", "NectarPool senior tranche assets (USDC, 7 decimals)",
		func() float64 { s, _ := poolAssets(); return float64(s) })
	r.NewGaugeFunc("nectar_pool_junior_assets", "NectarPool junior tranche assets (USDC, 7 decimals)",
		func() float64 { _, j := poolAssets(); return float64(j) })
	r.NewGaugeFunc("nectar_sse_active", "Active SSE connections",
		func() float64 { return float64(appMet.sseActive.Load()) })

	m.cycleFailures = r.NewCounter("nectar_cycle_failures_total", "Cycles in which no protocol scan succeeded")
	m.cycleSeconds = r.NewHistogram("nectar_cycle_duration_seconds", "Keeper cycle wall time",
		[]float64{0.5, 1, 2, 5, 10, 20, 30, 60, 120})
	m.lastSuccessTS = r.NewGauge("nectar_last_successful_cycle_timestamp_seconds", "Unix time of the last successful cycle")
	m.tasksFound = r.NewCounterVec("nectar_tasks_found_total", "Actionable tasks discovered", "protocol", "type")
	m.tasksLastCycle = r.NewGauge("nectar_tasks_last_cycle", "Tasks discovered in the most recent cycle")
	m.refusals = r.NewCounterVec("nectar_preflight_refusals_total", "Executions refused by the pool in preflight or simulation, by pool error", "error")
	m.taskErrors = r.NewCounterVec("nectar_task_errors_total", "Task executions that returned an error", "protocol")
	m.execSubmitted = r.NewCounter("nectar_executes_submitted_total", "Execution transactions sent")
	m.execSucceeded = r.NewCounter("nectar_executes_succeeded_total", "Execution transactions that landed")
	m.execFailed = r.NewCounter("nectar_executes_failed_total", "Execution transactions sent that did not land")
	m.profitTotal = r.NewCounter("nectar_profit_usdc_total", "Simulated profit of landed executions (USDC base units, 7 decimals)")
	m.drawnTotal = r.NewCounter("nectar_drawn_usdc_total", "Line capital drawn by landed executions (USDC base units)")
	m.feesTotal = r.NewCounter("nectar_execute_fees_stroops_total", "Fees charged for landed execute transactions (stroops)")
	m.rpcRequests = r.NewCounterVec("nectar_rpc_requests_total", "Soroban RPC / Horizon requests", "method")
	m.rpcErrors = r.NewCounterVec("nectar_rpc_errors_total", "Soroban RPC / Horizon requests that failed", "method")
	m.rpcLatency = r.NewHistogramVec("nectar_rpc_latency_seconds", "Soroban RPC / Horizon request latency",
		metrics.DefaultLatencyBuckets, "method")
	m.operatorBalance = r.NewGaugeVec("nectar_operator_balance", "Operator account balance in whole units", "asset")
	m.operatorActive = r.NewGauge("nectar_operator_active", "1 when the operator is active in the OperatorRegistry")
	m.lineHeadroom = r.NewGaugeVec("nectar_line_headroom_usdc", "Most one execution may draw now: min(per_exec_cap, notional_cap - used), base units", "line")
	m.lineUsed = r.NewGaugeVec("nectar_line_used_usdc", "Line notional in use (base units)", "line")
	m.lineActive = r.NewGaugeVec("nectar_line_active", "1 when the line is active", "line")
	m.poolPaused = r.NewGauge("nectar_pool_paused", "1 when the NectarPool is paused by the guardian")
	m.breakerTripped = r.NewGaugeVec("nectar_breaker_tripped", "1 when the circuit breaker for a line collateral is tripped", "collateral")
	m.alertsFiring = r.NewGauge("nectar_alerts_firing", "Alerts currently firing")
	m.alertsSent = r.NewCounter("nectar_alerts_sent_total", "Alert notifications sent")
	return m
}

func poolAssets() (senior, junior int64) {
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.Pool != nil {
		return state.Pool.SeniorAssets, state.Pool.JuniorAssets
	}
	return 0, 0
}

var km = newKeeperMetrics()

func handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	if err := km.reg.WriteText(w); err != nil {
		logWarn("metrics write", "err", err)
	}
}

// ── Health tracking ──────────────────────────────────────────────────────────

// healthTracker is the shared view of keeper liveness that /healthz and the
// alerter read. Writers: the cycle loop, the RPC observer and the monitor.
type healthTracker struct {
	mu          sync.Mutex
	started     time.Time
	lastSuccess time.Time
	lastCycle   time.Time

	execFails   int
	lastExecErr string
	rpcFails    int
	lastRPCErr  string

	paused   bool
	breakers map[string]bool
	xlm      float64
	xlmKnown bool
}

func newHealthTracker(now time.Time) *healthTracker {
	return &healthTracker{started: now, breakers: map[string]bool{}}
}

var health = newHealthTracker(time.Now())

func (h *healthTracker) cycleDone(now time.Time, ok bool) {
	h.mu.Lock()
	h.lastCycle = now
	if ok {
		h.lastSuccess = now
	}
	h.mu.Unlock()
}

func (h *healthTracker) rpcResult(err error) {
	h.mu.Lock()
	if err != nil {
		h.rpcFails++
		h.lastRPCErr = err.Error()
	} else {
		h.rpcFails = 0
	}
	h.mu.Unlock()
}

func (h *healthTracker) execOutcome(ok bool, why string) {
	h.mu.Lock()
	if ok {
		h.execFails = 0
	} else {
		h.execFails++
		h.lastExecErr = why
	}
	h.mu.Unlock()
}

func (h *healthTracker) setPool(paused bool, breakers map[string]bool) {
	h.mu.Lock()
	h.paused = paused
	h.breakers = breakers
	h.mu.Unlock()
}

func (h *healthTracker) setXLM(v float64) {
	h.mu.Lock()
	h.xlm, h.xlmKnown = v, true
	h.mu.Unlock()
}

// snapshot builds the alerter's input.
func (h *healthTracker) snapshot(now time.Time) alert.Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := alert.Snapshot{
		Now: now, Started: h.started, LastSuccess: h.lastSuccess,
		XLMBalance: h.xlm, XLMKnown: h.xlmKnown,
		ConsecutiveExecFailures: h.execFails, LastExecError: h.lastExecErr,
		PoolPaused:             h.paused,
		ConsecutiveRPCFailures: h.rpcFails, LastRPCError: h.lastRPCErr,
	}
	for c, tripped := range h.breakers {
		if tripped {
			s.BreakerTripped = append(s.BreakerTripped, c)
		}
	}
	return s
}

// healthStatus reports whether the keeper is live: the last successful cycle
// (or process start, before the first one) is within staleAfter.
type healthStatus struct {
	Status          string  `json:"status"`
	LastSuccess     string  `json:"last_success,omitempty"`
	SecondsSince    float64 `json:"seconds_since_success"`
	StaleAfterSecs  float64 `json:"stale_after_seconds"`
	RPCFailures     int     `json:"consecutive_rpc_failures"`
	ExecFailures    int     `json:"consecutive_execute_failures"`
	CyclesCompleted int64   `json:"cycles"`
}

func (h *healthTracker) status(now time.Time, staleAfter time.Duration) (healthStatus, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	base := h.lastSuccess
	if base.IsZero() {
		base = h.started
	}
	age := now.Sub(base)
	st := healthStatus{
		Status: "ok", SecondsSince: age.Seconds(), StaleAfterSecs: staleAfter.Seconds(),
		RPCFailures: h.rpcFails, ExecFailures: h.execFails, CyclesCompleted: appMet.cyclesTotal.Load(),
	}
	if !h.lastSuccess.IsZero() {
		st.LastSuccess = h.lastSuccess.UTC().Format(time.RFC3339)
	}
	ok := age <= staleAfter
	if !ok {
		st.Status = "stale"
	}
	return st, ok
}

// healthStaleAfter is set from config in main; tests override it.
var healthStaleAfter = 2 * time.Minute

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	st, ok := health.status(time.Now(), healthStaleAfter)
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(st)
}

// ── Hooks ────────────────────────────────────────────────────────────────────

// observeRPC is installed as the soroban client's Observe hook.
func observeRPC(method string, d time.Duration, err error) {
	km.rpcRequests.Inc(method)
	km.rpcLatency.Observe(d.Seconds(), method)
	if err != nil {
		km.rpcErrors.Inc(method)
	}
	health.rpcResult(err)
}

// observeResult folds one task outcome into metrics and the failure streak.
func observeResult(task adapters.Task, res *adapters.Result, err error) {
	if err != nil {
		km.taskErrors.Inc(task.Protocol)
		if task.Type == "liquidation" || task.Type == "bad_debt" {
			health.execOutcome(false, err.Error())
		}
		return
	}
	if res == nil {
		return
	}
	if res.Refusal != "" {
		km.refusals.Inc(res.Refusal)
	}
	if res.Submitted {
		km.execSubmitted.Inc()
		if res.Success {
			km.execSucceeded.Inc()
		} else {
			km.execFailed.Inc()
		}
		health.execOutcome(res.Success, res.Note)
	}
	if res.Success {
		if res.Profit > 0 {
			km.profitTotal.Add(float64(res.Profit))
		}
		if res.Drew > 0 {
			km.drawnTotal.Add(float64(res.Drew))
		}
		if res.FeeStroops > 0 {
			km.feesTotal.Add(float64(res.FeeStroops))
		}
	}
}

// observePool publishes line, pause and breaker state.
func observePool(snap *PoolSnapshot, lines []*nectar.Line, breakers map[string]bool) {
	km.poolPaused.SetBool(snap.Paused)
	km.lineHeadroom.Reset()
	km.lineUsed.Reset()
	km.lineActive.Reset()
	for _, l := range lines {
		id := strconv.FormatUint(l.ID, 10)
		km.lineHeadroom.Set(float64(l.Headroom()), id)
		km.lineUsed.Set(float64(l.Used), id)
		km.lineActive.SetBool(l.Active, id)
	}
	km.breakerTripped.Reset()
	for c, t := range breakers {
		km.breakerTripped.SetBool(t, c)
	}
	health.setPool(snap.Paused, breakers)
}

// ── Operator monitor and alerter loop ────────────────────────────────────────

// operatorProbe reads the operator's balances and registry status.
type operatorProbe struct {
	rpc        *soroban.Client
	passphrase string
	address    string
	usdc       string
	registry   *nectar.Registry
}

const stroopsPerUnit = 1e7

func toUnits(n *big.Int) float64 {
	f, _ := new(big.Float).Quo(new(big.Float).SetInt(n), big.NewFloat(stroopsPerUnit)).Float64()
	return f
}

func (p *operatorProbe) refresh() {
	if xlmSAC, err := soroban.NativeContractID(p.passphrase); err == nil {
		if b, err := nectar.TokenBalance(p.rpc, p.passphrase, xlmSAC, p.address); err == nil {
			v := toUnits(b)
			km.operatorBalance.Set(v, "XLM")
			health.setXLM(v)
		} else {
			logWarn("operator XLM balance unreadable", "err", err)
		}
	}
	if p.usdc != "" {
		if b, err := nectar.TokenBalance(p.rpc, p.passphrase, p.usdc, p.address); err == nil {
			km.operatorBalance.Set(toUnits(b), "USDC")
		} else {
			logWarn("operator USDC balance unreadable", "err", err)
		}
	}
	if p.registry != nil {
		if active, err := p.registry.IsActive(p.address); err == nil {
			km.operatorActive.SetBool(active)
		}
	}
}

// runMonitor refreshes operator state and evaluates alerts until ctx ends.
// It runs on its own goroutine so a hung cycle still raises the staleness
// alert.
func runMonitor(ctx context.Context, probe *operatorProbe, al *alert.Alerter, every, balanceEvery time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	var lastBalance time.Time
	for {
		now := time.Now()
		if probe != nil && now.Sub(lastBalance) >= balanceEvery {
			probe.refresh()
			lastBalance = now
		}
		evaluateAlerts(ctx, al, now)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func evaluateAlerts(ctx context.Context, al *alert.Alerter, now time.Time) {
	if al == nil {
		return
	}
	for _, m := range al.Evaluate(ctx, health.snapshot(now)) {
		km.alertsSent.Inc()
		logWarn("alert", "key", m.Key, "severity", m.Severity, "summary", m.Summary, "webhook", al.Enabled())
	}
	km.alertsFiring.Set(float64(len(al.Active())))
}
