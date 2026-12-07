package blend

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/stellar/go/keypair"

	core "github.com/nectarlabsio/nectar-keeper/blend"
	"github.com/nectarlabsio/nectar-keeper/nectar"
	"github.com/nectarlabsio/nectar-keeper/soroban"
)

const tNow = int64(1_800_000_000)

// lineHarness scripts the NectarPool and Blend seams for one test and records
// what Execute asked for.
type lineHarness struct {
	auction   *core.Auction
	elapsed   int64
	line      nectar.Line
	paused    bool
	simProfit int64
	simErr    error
	preErr    error // preflight refusal; nil = the executor's InvalidParams (#2)
	submitErr error

	sims    []simCall
	submits []simCall
	created [][2][]string
	deleted int
}

type simCall struct {
	amount int64
	params nectar.FillParams
}

func (h *lineHarness) install(t *testing.T) {
	t.Helper()
	oGet, oLedger, oFind, oCreate, oDel := coreGetAuction, latestLedger, coreFindLiqPct, coreCreateAuction, coreDeleteStale
	oLine, oPaused, oSim, oSubmit, oNow := lineRead, poolPaused, simulateExec, submitExec, nowUnix
	t.Cleanup(func() {
		coreGetAuction, latestLedger, coreFindLiqPct, coreCreateAuction, coreDeleteStale = oGet, oLedger, oFind, oCreate, oDel
		lineRead, poolPaused, simulateExec, submitExec, nowUnix = oLine, oPaused, oSim, oSubmit, oNow
	})
	nowUnix = func() int64 { return tNow }
	coreGetAuction = func(*soroban.Client, string, string, string) (*core.Auction, error) { return h.auction, nil }
	latestLedger = func(*soroban.Client) (int64, error) {
		if h.auction == nil {
			return 5_000, nil
		}
		return h.auction.StartBlock + h.elapsed, nil
	}
	coreFindLiqPct = func(*soroban.Client, string, string, string, []string, []string) (int, error) { return 40, nil }
	coreCreateAuction = func(_ *soroban.Client, _ string, _ *keypair.Full, _, _, _ string, _ int, bid, lot []string) error {
		h.created = append(h.created, [2][]string{bid, lot})
		h.auction = usdcAuction()
		h.elapsed = 0
		return nil
	}
	coreDeleteStale = func(*soroban.Client, string, *keypair.Full, string, string, string, core.AuctionType) error {
		h.deleted++
		return nil
	}
	lineRead = func(*nectar.Pool, uint64) (*nectar.Line, error) { l := h.line; return &l, nil }
	poolPaused = func(*nectar.Pool) (bool, error) { return h.paused, nil }
	simulateExec = func(_ *nectar.Pool, _ uint64, _ string, amount int64, params []byte) (int64, error) {
		p, err := nectar.DecodeFillParams(params)
		if err != nil {
			t.Fatal(err)
		}
		if p.Deadline == 0 { // preflight
			if h.preErr != nil {
				return 0, h.preErr
			}
			return 0, errors.New("HostError: Error(Contract, #2)")
		}
		h.sims = append(h.sims, simCall{amount, p})
		return h.simProfit, h.simErr
	}
	submitExec = func(_ *nectar.Pool, _ *keypair.Full, _ uint64, amount int64, params []byte) (*soroban.TxResult, error) {
		p, _ := nectar.DecodeFillParams(params)
		h.submits = append(h.submits, simCall{amount, p})
		if h.submitErr != nil {
			return nil, h.submitErr
		}
		return &soroban.TxResult{Status: "SUCCESS", Hash: "beef"}, nil
	}
}

func newLineHarness() *lineHarness {
	return &lineHarness{
		auction:   usdcAuction(),
		elapsed:   300, // phase 2: bid 50%, lot 100% — well past MinProfit
		simProfit: 20_000_000,
		line: nectar.Line{ID: 1, Market: tPool, Collateral: tXLM, Active: true, Expiry: uint64(tNow) + 86_400,
			NotionalCap: 250_000_000_000, PerExecCap: 50_000_000_000},
	}
}

// lineAdapter returns an adapter whose GetTasks already loaded the line.
func lineAdapter(t *testing.T) *Adapter {
	t.Helper()
	a := NewAdapter(Config{PoolAddr: tPool, MinProfit: 1.02, Passphrase: "test", UsdcAddr: tUSDC,
		Pool: &nectar.Pool{ID: "pool"}, LineID: 1, KeeperAddress: tUser}, nil)
	l, why := a.loadLine()
	if l == nil {
		t.Fatalf("loadLine: %s", why)
	}
	a.line = l
	return a
}

func TestExecuteLine_HappyPath_SimulatesThenSubmits(t *testing.T) {
	h := newLineHarness()
	h.install(t)
	res, err := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success || res.TxHash != "beef" {
		t.Fatalf("want success, got %+v", res)
	}
	if len(h.sims) != 1 || len(h.submits) != 1 {
		t.Fatalf("sims %d submits %d", len(h.sims), len(h.submits))
	}
	s := h.submits[0]
	if s.amount != settleNeed || s.params.Repay != settleNeed || s.params.FillPct != 100 {
		t.Fatalf("draw %d repay %d pct %d, want %d/%d/100", s.amount, s.params.Repay, s.params.FillPct, settleNeed, settleNeed)
	}
	if s.params.Collateral != tXLM || s.params.BlendPool != tPool || s.params.User != tUser {
		t.Fatalf("params %+v", s.params)
	}
	if s.params.Deadline != uint64(tNow)+300 {
		t.Fatalf("deadline %d", s.params.Deadline)
	}
	if res.Drew != settleNeed || res.Profit != 20_000_000 {
		t.Fatalf("drew %d profit %d", res.Drew, res.Profit)
	}
}

func TestExecuteLine_HeadroomBinds_PartialFill(t *testing.T) {
	h := newLineHarness()
	h.line.PerExecCap = 60_000_000 // below the 101_000_000 repay
	h.install(t)
	res, err := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if err != nil || !res.Success {
		t.Fatalf("%v %+v", err, res)
	}
	s := h.submits[0]
	if s.params.FillPct != 59 || s.amount > 60_000_000 || s.amount != s.params.Repay {
		t.Fatalf("pct %d draw %d repay %d", s.params.FillPct, s.amount, s.params.Repay)
	}
	if s.amount < settleNeed*59/100 {
		t.Fatalf("repay %d must cover 59%% of %d", s.amount, settleNeed)
	}
}

func TestExecuteLine_SimulationRefused_NoSubmit(t *testing.T) {
	h := newLineHarness()
	h.simErr = errors.New("HostError: Error(Contract, #18)")
	h.install(t)
	res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if res.Success || len(h.submits) != 0 || !strings.Contains(res.Note, "CollateralPaused") {
		t.Fatalf("%+v submits %d", res, len(h.submits))
	}
}

func TestExecuteLine_ProfitBelowMinimum_NoSubmit(t *testing.T) {
	h := newLineHarness()
	h.simProfit = 2_000_000 // < 2% of 101_000_000
	h.install(t)
	res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if res.Success || len(h.submits) != 0 || !strings.Contains(res.Note, "below minimum") {
		t.Fatalf("%+v", res)
	}
}

func TestExecuteLine_NotProfitableYet_NoSimulation(t *testing.T) {
	h := newLineHarness()
	h.elapsed = 1 // phase 1: lot barely scaled in
	h.install(t)
	res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if res.Success || len(h.sims) != 0 || !strings.Contains(res.Note, "not profitable yet") {
		t.Fatalf("%+v sims %d", res, len(h.sims))
	}
}

func TestExecuteLine_ForeignAuctionShape_Skipped(t *testing.T) {
	for name, mut := range map[string]func(*core.Auction){
		"extra lot asset": func(a *core.Auction) { a.Lot[tUSDC] = big.NewInt(5) },
		"non-USDC bid":    func(a *core.Auction) { a.Bid = map[string]*big.Int{tXLM: big.NewInt(5)} },
	} {
		h := newLineHarness()
		mut(h.auction)
		h.install(t)
		res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
		if res.Success || len(h.sims) != 0 {
			t.Fatalf("%s: %+v", name, res)
		}
	}
}

func TestExecuteLine_NoAuction_PreflightGatesCreation(t *testing.T) {
	h := newLineHarness()
	h.auction = nil
	h.preErr = errors.New("HostError: Error(Contract, #28)")
	h.install(t)
	res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if len(h.created) != 0 || !strings.Contains(res.Note, "OperatorInactive") {
		t.Fatalf("created %d note %q", len(h.created), res.Note)
	}
}

func TestExecuteLine_NoAuction_CreatesLineShapedAuction(t *testing.T) {
	h := newLineHarness()
	h.auction = nil
	h.install(t)
	res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if len(h.created) != 1 {
		t.Fatalf("created %d (%q)", len(h.created), res.Note)
	}
	if bid, lot := h.created[0][0], h.created[0][1]; len(bid) != 1 || bid[0] != tUSDC || len(lot) != 1 || lot[0] != tXLM {
		t.Fatalf("bid %v lot %v", bid, lot)
	}
	// A fresh auction is at t=0: not yet profitable, so nothing is simulated.
	if len(h.sims) != 0 || res.Success {
		t.Fatalf("%+v", res)
	}
}

func TestExecuteLine_SubmitFails_NothingAtRisk(t *testing.T) {
	h := newLineHarness()
	h.submitErr = errors.New("HostError: Error(Contract, #29)")
	h.install(t)
	res, err := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if err != nil || res.Success || res.Drew != 0 || !strings.Contains(res.Note, "NotProfitable") {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestExecuteLine_AuctionAging(t *testing.T) {
	h := newLineHarness()
	h.elapsed = 450
	h.install(t)
	res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if h.deleted != 0 || len(h.sims) != 0 || !strings.Contains(res.Note, "waiting for t=500") {
		t.Fatalf("t=450: %+v", res)
	}

	h = newLineHarness()
	h.elapsed = core.StaleAuctionBlocks
	h.install(t)
	_, _ = lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
	if h.deleted != 1 || len(h.created) != 1 {
		t.Fatalf("stale: deleted %d created %d", h.deleted, len(h.created))
	}
}

func TestLoadLine_RefusesUnusableLines(t *testing.T) {
	cases := map[string]func(*lineHarness){
		"paused":       func(h *lineHarness) { h.paused = true },
		"other market": func(h *lineHarness) { h.line.Market = tUSDC },
		"inactive":     func(h *lineHarness) { h.line.Active = false },
		"expired":      func(h *lineHarness) { h.line.Expiry = uint64(tNow) },
		"no headroom":  func(h *lineHarness) { h.line.Used = h.line.NotionalCap },
	}
	for name, mut := range cases {
		h := newLineHarness()
		mut(h)
		h.install(t)
		a := NewAdapter(Config{PoolAddr: tPool, Pool: &nectar.Pool{}, LineID: 1}, nil)
		if l, why := a.loadLine(); l != nil || why == "" {
			t.Errorf("%s: want refusal", name)
		}
	}
	if l, why := NewAdapter(Config{PoolAddr: tPool}, nil).loadLine(); l != nil || !strings.Contains(why, "observe-only") {
		t.Errorf("no pool configured: %q", why)
	}
}

func TestSizeFill(t *testing.T) {
	cases := []struct{ need, head, pct, repay int64 }{
		{100, 1_000, 100, 100},
		{1_000, 1_000, 100, 1_000},
		{1_000, 999, 99, 990},
		{1_000, 9, 0, 0},
		{0, 1_000, 0, 0},
	}
	for _, c := range cases {
		pct, repay := sizeFill(c.need, c.head)
		if int64(pct) != c.pct || repay != c.repay {
			t.Errorf("sizeFill(%d,%d)=%d,%d want %d,%d", c.need, c.head, pct, repay, c.pct, c.repay)
		}
	}
}

func TestMinProfitFor(t *testing.T) {
	if got := minProfitFor(100_000_000, 1.02); got < 1_999_999 || got > 2_000_000 {
		t.Errorf("2%% of 10 USDC: %d", got)
	}
	if minProfitFor(100, 1.0) != 1 || minProfitFor(10, 1.01) != 1 {
		t.Error("floor is one base unit")
	}
}

// The metrics fields: Refusal names the pool error (bounded vocabulary),
// Submitted marks every sent transaction, FeeStroops comes from the result.
func TestExecuteLine_ResultMetricsFields(t *testing.T) {
	t.Run("simulation refusal", func(t *testing.T) {
		h := newLineHarness()
		h.simErr = errors.New("HostError: Error(Contract, #18)")
		h.install(t)
		res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
		if res.Refusal != "CollateralPaused" || res.Submitted {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("preflight refusal", func(t *testing.T) {
		h := newLineHarness()
		h.auction = nil
		h.preErr = errors.New("HostError: Error(Contract, #28)")
		h.install(t)
		res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
		if res.Refusal != "OperatorInactive" || res.Submitted {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("uncoded refusal", func(t *testing.T) {
		h := newLineHarness()
		h.simErr = errors.New("connection reset by peer")
		h.install(t)
		res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
		if res.Refusal != "unknown" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("submitted and failed", func(t *testing.T) {
		h := newLineHarness()
		h.submitErr = errors.New("HostError: Error(Contract, #29)")
		h.install(t)
		res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
		if !res.Submitted || res.Success || res.Refusal != "" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("success carries no refusal", func(t *testing.T) {
		h := newLineHarness()
		h.install(t)
		res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
		if !res.Submitted || !res.Success || res.Refusal != "" || res.FeeStroops != 0 {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("not profitable yet is not a refusal", func(t *testing.T) {
		h := newLineHarness()
		h.elapsed = 1
		h.install(t)
		res, _ := lineAdapter(t).Execute(nil, mustKPExec(t), mkTask())
		if res.Refusal != "" || res.Submitted {
			t.Fatalf("%+v", res)
		}
	})
}
