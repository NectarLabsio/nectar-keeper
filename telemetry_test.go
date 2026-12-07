package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stellar/go/keypair"
	"github.com/stellar/go/xdr"

	"github.com/nectarlabsio/nectar-keeper/adapters"
	"github.com/nectarlabsio/nectar-keeper/alert"
	"github.com/nectarlabsio/nectar-keeper/nectar"
	"github.com/nectarlabsio/nectar-keeper/soroban"
)

// withFreshTelemetry swaps the metrics registry and health tracker for the
// test (tests in this package run sequentially).
func withFreshTelemetry(t *testing.T) {
	t.Helper()
	oldKM, oldHealth, oldStale, oldMet := km, health, healthStaleAfter, appMet
	km = newKeeperMetrics()
	health = newHealthTracker(time.Now())
	appMet = &appMetrics{}
	t.Cleanup(func() { km, health, healthStaleAfter, appMet = oldKM, oldHealth, oldStale, oldMet })
}

func scrape(t *testing.T) string {
	t.Helper()
	w := httptest.NewRecorder()
	handleMetrics(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics %d", w.Code)
	}
	return w.Body.String()
}

func mustContain(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Fatalf("missing %q in:\n%s", w, body)
		}
	}
}

func TestHealthz_FreshStaleAndStartBaseline(t *testing.T) {
	withFreshTelemetry(t)
	healthStaleAfter = time.Minute

	get := func() (int, healthStatus) {
		w := httptest.NewRecorder()
		handleHealthz(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		var st healthStatus
		_ = json.Unmarshal(w.Body.Bytes(), &st)
		return w.Code, st
	}

	// Just started, no cycle yet: healthy (start time is the baseline).
	if code, st := get(); code != 200 || st.Status != "ok" || st.LastSuccess != "" {
		t.Fatalf("fresh start: %d %+v", code, st)
	}
	// Started long ago, never succeeded: stale.
	health.started = time.Now().Add(-2 * time.Minute)
	if code, st := get(); code != 503 || st.Status != "stale" {
		t.Fatalf("never succeeded: %d %+v", code, st)
	}
	// A successful cycle makes it healthy again.
	health.cycleDone(time.Now(), true)
	if code, st := get(); code != 200 || st.LastSuccess == "" {
		t.Fatalf("after success: %d %+v", code, st)
	}
	// A failed cycle does not refresh liveness.
	health.lastSuccess = time.Now().Add(-90 * time.Second)
	health.cycleDone(time.Now(), false)
	if code, _ := get(); code != 503 {
		t.Fatalf("failed cycles must not count: %d", code)
	}
}

func TestObserveResult_Counters(t *testing.T) {
	withFreshTelemetry(t)
	liq := adapters.Task{Protocol: "blend", Type: "liquidation", Target: "U"}

	observeResult(liq, &adapters.Result{Refusal: "CollateralPaused"}, nil)
	observeResult(liq, &adapters.Result{Refusal: "CollateralPaused"}, nil)
	observeResult(liq, &adapters.Result{Refusal: "OperatorInactive"}, nil)
	observeResult(liq, &adapters.Result{Submitted: true, Note: "execute not landed: NotProfitable"}, nil)
	observeResult(liq, &adapters.Result{Submitted: true, Success: true, Drew: 1000, Profit: 50, FeeStroops: 12345}, nil)
	observeResult(liq, &adapters.Result{Submitted: true, Success: true, Drew: 2000, Profit: 70, FeeStroops: 10000}, nil)
	observeResult(liq, nil, errors.New("get auction: boom"))
	observeResult(liq, &adapters.Result{Note: "not profitable yet"}, nil)

	mustContain(t, scrape(t),
		`nectar_preflight_refusals_total{error="CollateralPaused"} 2`,
		`nectar_preflight_refusals_total{error="OperatorInactive"} 1`,
		"nectar_executes_submitted_total 3\n",
		"nectar_executes_succeeded_total 2\n",
		"nectar_executes_failed_total 1\n",
		"nectar_profit_usdc_total 120\n",
		"nectar_drawn_usdc_total 3000\n",
		"nectar_execute_fees_stroops_total 22345\n",
		`nectar_task_errors_total{protocol="blend"} 1`,
	)
	// The streak: fail, ok, ok, error → 1.
	if s := health.snapshot(time.Now()); s.ConsecutiveExecFailures != 1 || !strings.Contains(s.LastExecError, "boom") {
		t.Fatalf("streak %+v", s)
	}
}

func TestObserveRPC(t *testing.T) {
	withFreshTelemetry(t)
	observeRPC("simulateTransaction", 120*time.Millisecond, nil)
	observeRPC("simulateTransaction", 3*time.Second, errors.New("timeout"))
	observeRPC("getEvents", 50*time.Millisecond, errors.New("timeout"))
	body := scrape(t)
	mustContain(t, body,
		`nectar_rpc_requests_total{method="simulateTransaction"} 2`,
		`nectar_rpc_errors_total{method="simulateTransaction"} 1`,
		`nectar_rpc_errors_total{method="getEvents"} 1`,
		`nectar_rpc_latency_seconds_bucket{method="simulateTransaction",le="0.25"} 1`,
		`nectar_rpc_latency_seconds_count{method="simulateTransaction"} 2`,
	)
	if s := health.snapshot(time.Now()); s.ConsecutiveRPCFailures != 2 {
		t.Fatalf("rpc streak %d", s.ConsecutiveRPCFailures)
	}
	observeRPC("getLatestLedger", time.Millisecond, nil)
	if s := health.snapshot(time.Now()); s.ConsecutiveRPCFailures != 0 {
		t.Fatalf("success must reset the streak: %d", s.ConsecutiveRPCFailures)
	}
}

func TestObservePool(t *testing.T) {
	withFreshTelemetry(t)
	lines := []*nectar.Line{
		{ID: 1, Active: true, NotionalCap: 1000, PerExecCap: 300, Used: 800},
		{ID: 2, Active: false, NotionalCap: 1000, PerExecCap: 500, Used: 0},
	}
	observePool(&PoolSnapshot{Paused: true}, lines, map[string]bool{"CXLM": true, "CBTC": false})
	mustContain(t, scrape(t),
		"nectar_pool_paused 1\n",
		`nectar_line_headroom_usdc{line="1"} 200`,
		`nectar_line_headroom_usdc{line="2"} 500`,
		`nectar_line_used_usdc{line="1"} 800`,
		`nectar_line_active{line="2"} 0`,
		`nectar_breaker_tripped{collateral="CXLM"} 1`,
		`nectar_breaker_tripped{collateral="CBTC"} 0`,
	)
	s := health.snapshot(time.Now())
	if !s.PoolPaused || len(s.BreakerTripped) != 1 || s.BreakerTripped[0] != "CXLM" {
		t.Fatalf("snapshot %+v", s)
	}
}

func TestMetrics_AllFamiliesExposed(t *testing.T) {
	withFreshTelemetry(t)
	body := scrape(t)
	for _, name := range []string{
		"nectar_cycles_total", "nectar_cycle_failures_total", "nectar_cycle_duration_seconds",
		"nectar_last_successful_cycle_timestamp_seconds", "nectar_tasks_found_total",
		"nectar_preflight_refusals_total", "nectar_executes_submitted_total",
		"nectar_executes_succeeded_total", "nectar_executes_failed_total", "nectar_profit_usdc_total",
		"nectar_rpc_requests_total", "nectar_rpc_errors_total", "nectar_rpc_latency_seconds",
		"nectar_operator_balance", "nectar_line_headroom_usdc", "nectar_pool_paused",
		"nectar_breaker_tripped", "nectar_pool_senior_assets", "nectar_liquidations_total",
		"nectar_alerts_firing",
	} {
		mustContain(t, body, "# TYPE "+name+" ")
	}
}

func TestCycle_AllScansFailedIsAnError(t *testing.T) {
	withFreshState(t)
	withFreshTelemetry(t)
	var order []string
	a := &fakeAdapter{name: "a", executed: &order, scanErr: fmt.Errorf("rpc down")}
	b := &fakeAdapter{name: "b", executed: &order, scanErr: fmt.Errorf("rpc down")}
	k := testKeeper(t, "http://invalid.local", a, b)
	if err := k.cycle(); err == nil || !strings.Contains(err.Error(), "all 2 protocol scans failed") {
		t.Fatalf("want all-scans-failed error, got %v", err)
	}
}

func TestCycle_CountsTasksAndOutcomes(t *testing.T) {
	withFreshState(t)
	withFreshTelemetry(t)
	var order []string
	a := &fakeAdapter{name: "blend", executed: &order,
		tasks: []adapters.Task{
			{Protocol: "blend", Type: "liquidation", Target: "OK", Priority: 5},
			{Protocol: "blend", Type: "liquidation", Target: "REFUSED", Priority: 4},
			{Protocol: "blend", Type: "liquidation", Target: "ERR", Priority: 3},
		},
		results: map[string]*adapters.Result{
			"OK":      {Success: true, Submitted: true, Drew: 10, Profit: 2},
			"REFUSED": {Refusal: "LineCapExceeded"},
			"ERR":     nil,
		}}
	k := testKeeper(t, "http://invalid.local", a)
	if err := k.cycle(); err != nil {
		t.Fatal(err)
	}
	mustContain(t, scrape(t),
		`nectar_tasks_found_total{protocol="blend",type="liquidation"} 3`,
		"nectar_tasks_last_cycle 3\n",
		`nectar_preflight_refusals_total{error="LineCapExceeded"} 1`,
		"nectar_executes_succeeded_total 1\n",
		`nectar_task_errors_total{protocol="blend"} 1`,
	)
}

func TestEvaluateAlerts_UsesHealth(t *testing.T) {
	withFreshTelemetry(t)
	var got []alert.Message
	al := alert.New(alert.Config{StaleAfter: time.Minute, RPCFailures: 2, MaxPerHour: 100},
		func(_ context.Context, m alert.Message) error { got = append(got, m); return nil })
	health.started = time.Now().Add(-5 * time.Minute)
	health.rpcResult(errors.New("dial tcp: refused"))
	health.rpcResult(errors.New("dial tcp: refused"))
	evaluateAlerts(context.Background(), al, time.Now())
	keys := map[string]bool{}
	for _, m := range got {
		keys[m.Key] = true
	}
	if !keys["stale_cycle"] || !keys["rpc_down"] {
		t.Fatalf("alerts %+v", got)
	}
	mustContain(t, scrape(t), "nectar_alerts_firing 2\n", "nectar_alerts_sent_total 2\n")
}

func TestOperatorProbe_BalancesAndActive(t *testing.T) {
	withFreshTelemetry(t)
	i128, _ := xdr.MarshalBase64(soroban.ScvI128(123_4567890)) // 123.456789 units
	tru, _ := xdr.MarshalBase64(xdr.ScVal{Type: xdr.ScValTypeScvBool, B: ptrBool(true)})
	srv := mockRPCServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct {
				Transaction string `json:"transaction"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := i128
		if strings.Contains(decodeFn(req.Params.Transaction), "is_active") {
			out = tru
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{"results": []map[string]any{{"xdr": out}}, "latestLedger": 1}})
	})
	rpc := soroban.NewClient(srv.URL)
	kp, _ := keypair.Random()
	p := &operatorProbe{rpc: rpc, passphrase: "Test SDF Network ; September 2015", address: kp.Address(),
		usdc:     "CDRSS7TQMBDAQR7COY73LAIQCGZWGCGBHZV5ASVNV7G32PRCDDTYEHKU",
		registry: &nectar.Registry{RPC: rpc, Passphrase: "Test SDF Network ; September 2015", ID: "CB6U4TRNAMODI5NUP2ZMQNIMCA24VC2YT3ROI4ADYERI4QGWIC24U25L"}}
	p.refresh()
	mustContain(t, scrape(t),
		`nectar_operator_balance{asset="XLM"} 123.456789`,
		`nectar_operator_balance{asset="USDC"} 123.456789`,
		"nectar_operator_active 1\n",
	)
	if s := health.snapshot(time.Now()); !s.XLMKnown || s.XLMBalance < 123.45 {
		t.Fatalf("xlm not tracked: %+v", s)
	}
}

func ptrBool(b bool) *bool { return &b }

// decodeFn returns the invoked function name of a base64 envelope.
func decodeFn(envB64 string) string {
	var env xdr.TransactionEnvelope
	if err := xdr.SafeUnmarshalBase64(envB64, &env); err != nil {
		return ""
	}
	for _, op := range env.Operations() {
		if ih, ok := op.Body.GetInvokeHostFunctionOp(); ok && ih.HostFunction.InvokeContract != nil {
			return string(ih.HostFunction.InvokeContract.FunctionName)
		}
	}
	return ""
}

func TestCycle_NoProtocolsAndPoolUnreadableIsAnError(t *testing.T) {
	withFreshState(t)
	withFreshTelemetry(t)
	k := testKeeper(t, "http://127.0.0.1:1")
	k.pool = &nectar.Pool{RPC: k.rpc, Passphrase: "test", ID: "CDWWZE7LC77RFBTRAU3DIIAHTOHTC7R47LEGEVO4KMPSXEFBSRUT6XKK"}
	if err := k.cycle(); err == nil {
		t.Fatal("a cycle that read nothing must not count as successful")
	}
}

func TestReadLineWithRetry_GivesUp(t *testing.T) {
	calls := 0
	srv := mockRPCServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": -1, "message": "down"}})
	})
	p := &nectar.Pool{RPC: soroban.NewClient(srv.URL), Passphrase: "test", ID: "CDWWZE7LC77RFBTRAU3DIIAHTOHTC7R47LEGEVO4KMPSXEFBSRUT6XKK"}
	if _, err := readLineWithRetry(p, 1, 3, time.Millisecond); err == nil {
		t.Fatal("expected an error")
	}
	if calls != 3 {
		t.Fatalf("attempts %d, want 3", calls)
	}
}
