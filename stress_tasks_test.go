package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stellar/go/keypair"

	"github.com/nectarlabsio/nectar-keeper/adapters"
	"github.com/nectarlabsio/nectar-keeper/alert"
	"github.com/nectarlabsio/nectar-keeper/soroban"
)

// loadAdapter is a goroutine-safe scripted adapter for stress tests: it
// returns `tasks` tasks per scan with mixed priorities and outcomes, and
// records every Execute.
type loadAdapter struct {
	name     string
	tasks    int
	mu       sync.Mutex
	executed []string
	inFlight atomic.Int32
	maxConc  atomic.Int32
	delay    time.Duration
}

func (l *loadAdapter) Name() string { return l.name }

func (l *loadAdapter) GetTasks(_ *soroban.Client) ([]adapters.Task, error) {
	out := make([]adapters.Task, l.tasks)
	for i := range out {
		out[i] = adapters.Task{Protocol: l.name, Type: "liquidation", Target: fmt.Sprintf("%s-%d", l.name, i),
			Priority: i % 11, Health: 0.5 + float64(i%50)/100}
	}
	return out, nil
}

func (l *loadAdapter) Execute(_ *soroban.Client, _ *keypair.Full, t adapters.Task) (*adapters.Result, error) {
	n := l.inFlight.Add(1)
	for {
		m := l.maxConc.Load()
		if n <= m || l.maxConc.CompareAndSwap(m, n) {
			break
		}
	}
	defer l.inFlight.Add(-1)
	if l.delay > 0 {
		time.Sleep(l.delay)
	}
	l.mu.Lock()
	l.executed = append(l.executed, t.Target)
	idx := len(l.executed)
	l.mu.Unlock()
	switch idx % 4 {
	case 0:
		return &adapters.Result{Success: true, Submitted: true, Drew: 100, Profit: 3, FeeStroops: 1000, TxHash: t.Target}, nil
	case 1:
		return &adapters.Result{Refusal: "CollateralPaused", Note: "execute simulation refused: CollateralPaused"}, nil
	case 2:
		return &adapters.Result{Submitted: true, Note: "execute not landed: NotProfitable"}, nil
	default:
		return nil, fmt.Errorf("scripted rpc error")
	}
}

func (l *loadAdapter) EstimateCapital(adapters.Task) (int64, error) { return 0, nil }

// TestStress_ManyTasksOneCycle runs one cycle with 1,000 tasks across 10
// adapters while HTTP readers scrape /metrics, /healthz, /api/state and
// /api/performance and the alerter evaluates concurrently. Run with -race.
// Every task must execute exactly once, in global priority order, and the
// counters must add up.
func TestStress_ManyTasksOneCycle(t *testing.T) {
	if testing.Short() {
		t.Skip("stress")
	}
	withFreshState(t)
	withFreshTelemetry(t)
	state.KeeperStats["test-keeper"] = &KeeperStat{Name: "test-keeper"}

	const nAdapters, perAdapter = 10, 100
	var ads []adapters.ProtocolAdapter
	var loads []*loadAdapter
	for i := 0; i < nAdapters; i++ {
		l := &loadAdapter{name: fmt.Sprintf("p%d", i), tasks: perAdapter}
		loads = append(loads, l)
		ads = append(ads, l)
	}
	k := testKeeper(t, "http://invalid.local", ads...)

	ctx, cancel := context.WithCancel(context.Background())
	var readers sync.WaitGroup
	handlers := []http.HandlerFunc{handleMetrics, handleHealthz, handleState, handlePerformance}
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func(h http.HandlerFunc) {
			defer readers.Done()
			for ctx.Err() == nil {
				w := httptest.NewRecorder()
				h(w, httptest.NewRequest(http.MethodGet, "/", nil))
			}
		}(handlers[i%len(handlers)])
	}
	al := alert.New(alert.Config{ExecFailures: 3, MaxPerHour: 1000}, func(context.Context, alert.Message) error { return nil })
	readers.Add(1)
	go func() {
		defer readers.Done()
		for ctx.Err() == nil {
			evaluateAlerts(ctx, al, time.Now())
		}
	}()

	if err := k.cycle(); err != nil {
		t.Fatal(err)
	}
	cancel()
	readers.Wait()

	total := nAdapters * perAdapter
	seen := map[string]int{}
	for _, l := range loads {
		for _, x := range l.executed {
			seen[x]++
		}
		if l.maxConc.Load() > 1 {
			t.Fatalf("%s: cycle executed tasks concurrently (%d): sequential by design", l.name, l.maxConc.Load())
		}
	}
	if len(seen) != total {
		t.Fatalf("executed %d distinct tasks, want %d", len(seen), total)
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("task %s executed %d times", k, n)
		}
	}
	// Outcome accounting: 1000 tasks spread over 4 scripted outcomes per adapter.
	succ, refused, failed, errs := 0, 0, 0, 0
	for _, l := range loads {
		for i := range l.executed {
			switch (i + 1) % 4 {
			case 0:
				succ++
			case 1:
				refused++
			case 2:
				failed++
			default:
				errs++
			}
		}
	}
	body := scrape(t)
	mustContain(t, body,
		fmt.Sprintf("nectar_tasks_last_cycle %d\n", total),
		fmt.Sprintf("nectar_executes_succeeded_total %d\n", succ),
		fmt.Sprintf("nectar_executes_failed_total %d\n", failed),
		fmt.Sprintf("nectar_executes_submitted_total %d\n", succ+failed),
		fmt.Sprintf(`nectar_preflight_refusals_total{error="CollateralPaused"} %d`, refused),
		fmt.Sprintf("nectar_profit_usdc_total %d\n", 3*succ),
		fmt.Sprintf("nectar_liquidations_total %d\n", succ),
	)
	if got := km.taskErrors.Value("p0") + km.taskErrors.Value("p9"); int(got) != 2*errs/nAdapters {
		t.Fatalf("task errors %v, want %d", got, 2*errs/nAdapters)
	}
	state.mu.RLock()
	nLiq := len(state.Liquidations)
	state.mu.RUnlock()
	if nLiq != maxLiquidationRecords {
		t.Fatalf("liquidation history %d, want capped %d", nLiq, maxLiquidationRecords)
	}
}

// TestStress_PriorityOrderUnderLoad checks the global priority queue holds for
// a large mixed batch: executions never go from a lower to a higher priority.
func TestStress_PriorityOrderUnderLoad(t *testing.T) {
	withFreshState(t)
	withFreshTelemetry(t)
	var order []string
	prio := map[string]int{}
	var ads []adapters.ProtocolAdapter
	for a := 0; a < 5; a++ {
		f := &fakeAdapter{name: fmt.Sprintf("a%d", a), executed: &order}
		for i := 0; i < 200; i++ {
			tgt := fmt.Sprintf("a%d-%d", a, i)
			p := (i*7 + a*3) % 11
			prio[f.name+":"+tgt] = p
			f.tasks = append(f.tasks, adapters.Task{Protocol: f.name, Type: "liquidation", Target: tgt, Priority: p})
		}
		ads = append(ads, f)
	}
	k := testKeeper(t, "http://invalid.local", ads...)
	if err := k.cycle(); err != nil {
		t.Fatal(err)
	}
	if len(order) != 1000 {
		t.Fatalf("executed %d", len(order))
	}
	ps := make([]int, len(order))
	for i, x := range order {
		ps[i] = prio[x]
	}
	if !sort.SliceIsSorted(ps, func(i, j int) bool { return ps[i] > ps[j] }) {
		t.Fatal("execution order is not descending by priority")
	}
}

// TestStress_ConcurrentObservers hammers the RPC and result hooks from many
// goroutines (the RPC observer is called from HTTP handlers, the faucet and
// the cycle concurrently in production) while scraping.
func TestStress_ConcurrentObservers(t *testing.T) {
	if testing.Short() {
		t.Skip("stress")
	}
	withFreshTelemetry(t)
	const workers, each = 32, 500
	var wg sync.WaitGroup
	stop := make(chan struct{})
	scraperDone := make(chan struct{})
	go func() {
		defer close(scraperDone)
		for {
			select {
			case <-stop:
				return
			default:
				_ = scrapeQuiet()
				health.status(time.Now(), time.Minute)
			}
		}
	}()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				var err error
				if i%10 == 0 {
					err = fmt.Errorf("x")
				}
				observeRPC([]string{"simulateTransaction", "getEvents", "getLatestLedger"}[i%3], time.Duration(i)*time.Millisecond, err)
				observeResult(adapters.Task{Protocol: "blend", Type: "liquidation"},
					&adapters.Result{Submitted: true, Success: i%2 == 0, Profit: 1, Drew: 1}, nil)
				health.cycleDone(time.Now(), true)
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	<-scraperDone
	n := float64(workers * each)
	reqs := km.rpcRequests.Value("simulateTransaction") + km.rpcRequests.Value("getEvents") + km.rpcRequests.Value("getLatestLedger")
	if reqs != n {
		t.Fatalf("rpc requests %v, want %v", reqs, n)
	}
	if km.execSubmitted.Value() != n || km.execSucceeded.Value()+km.execFailed.Value() != n {
		t.Fatalf("execute counters inconsistent: %v %v %v", km.execSubmitted.Value(), km.execSucceeded.Value(), km.execFailed.Value())
	}
	if c := km.rpcLatency.Count("getEvents"); c == 0 {
		t.Fatalf("latency histogram empty")
	}
}

func scrapeQuiet() string {
	w := httptest.NewRecorder()
	handleMetrics(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

// TestStress_MonitorWhileCycling runs the alert monitor loop against a live
// cycle loop: no races, alerts fire for the scripted failures, and the
// monitor stops on cancel.
func TestStress_MonitorWhileCycling(t *testing.T) {
	if testing.Short() {
		t.Skip("stress")
	}
	withFreshState(t)
	withFreshTelemetry(t)
	var sent atomic.Int32
	al := alert.New(alert.Config{ExecFailures: 2, MaxPerHour: 1000, Cooldown: time.Hour},
		func(context.Context, alert.Message) error { sent.Add(1); return nil })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runMonitor(ctx, nil, al, time.Millisecond, time.Hour); close(done) }()

	l := &loadAdapter{name: "blend", tasks: 40}
	k := testKeeper(t, "http://invalid.local", l)
	for i := 0; i < 20; i++ {
		if err := k.cycle(); err != nil {
			t.Fatal(err)
		}
		health.cycleDone(time.Now(), true)
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("monitor did not stop")
	}
	if len(l.executed) != 800 {
		t.Fatalf("executed %d", len(l.executed))
	}
	// The scripted outcomes end each cycle on an error streak of 2+ at times,
	// so execute_failures must have fired at least once.
	if sent.Load() == 0 {
		t.Fatal("expected at least one alert")
	}
}
