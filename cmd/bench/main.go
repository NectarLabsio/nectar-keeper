// Command bench is the live testnet benchmark for the keeper's v2 execute
// path. It creates N fresh Blend borrowers, drops the mock XLM oracle price so
// all of them go underwater at once, and runs the keeper's own Blend adapter
// (the code main.go runs each cycle: scan, preflight, open auction, wait,
// simulate, execute) until every borrower has been liquidated through the
// Nectar line. It measures:
//
//   - detection latency: price crash landed → first cycle that saw the task
//   - detection-to-fill latency, split into auction maturation and the keeper's
//     reaction once the auction is profitable
//   - liquidations filled in a single cycle
//   - cost per operation: fee charged for each execute, operator XLM spent in
//     total (auction opening + execute), keeper USDC earned
//
// The deployment is shared, so the run holds an exclusive lock directory
// (default /Volumes/nectarlabs-ws/testnet.lock) for as long as prices are
// moved, and always restores USDC 1.00 / XLM 0.12 (and the router rate)
// before releasing it, including on Ctrl-C.
//
// Keys come from a 0600 JSON file of name → secret seed (deployer: mock
// oracle/router admin and USDC issuer; operator: a bonded keeper). Bench
// borrower keys are generated into a separate 0600 file. No secret is ever
// printed.
//
//	go run ./cmd/bench -n 5 -out bench-out/run.json
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/stellar/go/keypair"
	"github.com/stellar/go/txnbuild"
	"github.com/stellar/go/xdr"

	"github.com/nectarlabsio/nectar-keeper/adapters"
	blendadapter "github.com/nectarlabsio/nectar-keeper/adapters/blend"
	core "github.com/nectarlabsio/nectar-keeper/blend"
	"github.com/nectarlabsio/nectar-keeper/nectar"
	"github.com/nectarlabsio/nectar-keeper/soroban"
)

const unit = 10_000_000 // 7 decimals

type deployment struct {
	Passphrase string `json:"passphrase"`
	Assets     struct {
		USDC        string `json:"usdc"`
		USDCClassic string `json:"usdc_classic"`
		XLM         string `json:"xlm"`
	} `json:"assets"`
	Mocks struct {
		OracleExternal string `json:"oracle_external"`
		OracleDex      string `json:"oracle_dex"`
		Router         string `json:"router"`
	} `json:"testnet_mocks"`
	Blend struct {
		Pool string `json:"pool"`
	} `json:"blend"`
	Nectar struct {
		Pool     string `json:"pool"`
		Registry string `json:"operator_registry"`
	} `json:"nectar"`
	Steps struct {
		HouseLine struct {
			ID string `json:"id"`
		} `json:"house_line"`
	} `json:"steps"`
}

type opts struct {
	n          int
	crash      float64
	restore    float64
	collateral int64 // XLM supplied per borrower (whole)
	borrow     int64 // USDC borrowed per borrower (whole)
	minProfit  float64
	poll       time.Duration
	timeout    time.Duration
	lockWait   time.Duration
	rpcURL     string
	horizon    string
	deployPath string
	keysPath   string
	benchKeys  string
	lockDir    string
	out        string
	who        string
}

func main() {
	o := opts{}
	home, _ := os.UserHomeDir()
	flag.IntVar(&o.n, "n", 5, "borrowers to create and liquidate")
	flag.Float64Var(&o.crash, "crash", 0.09, "XLM price (USD) during the run")
	flag.Float64Var(&o.restore, "restore", 0.12, "XLM price restored afterwards")
	flag.Int64Var(&o.collateral, "collateral", 9000, "XLM collateral per borrower")
	flag.Int64Var(&o.borrow, "borrow", 590, "USDC borrowed per borrower")
	flag.Float64Var(&o.minProfit, "min-profit", 1.02, "keeper MIN_PROFIT")
	flag.DurationVar(&o.poll, "poll", 10*time.Second, "keeper poll interval")
	flag.DurationVar(&o.timeout, "timeout", 50*time.Minute, "give up liquidating after this long")
	flag.DurationVar(&o.lockWait, "lock-wait", 2*time.Hour, "how long to wait for the testnet lock")
	flag.StringVar(&o.rpcURL, "rpc", "https://soroban-testnet.stellar.org:443", "Soroban RPC")
	flag.StringVar(&o.horizon, "horizon", "https://horizon-testnet.stellar.org", "Horizon")
	flag.StringVar(&o.deployPath, "deployment", "/Volumes/nectarlabs-ws/repos/nectar-contracts/deployments/testnet.json", "deployment JSON")
	flag.StringVar(&o.keysPath, "keys", filepath.Join(home, ".nectar", "testnet-keys.json"), "0600 key file with deployer and operator")
	flag.StringVar(&o.benchKeys, "bench-keys", filepath.Join(home, ".nectar", "bench-keys.json"), "0600 file for generated borrower keys")
	flag.StringVar(&o.lockDir, "lock", "/Volumes/nectarlabs-ws/testnet.lock", "exclusive lock directory")
	flag.StringVar(&o.out, "out", "bench-out/run.json", "result JSON")
	flag.StringVar(&o.who, "who", "nectar-keeper cmd/bench", "owner name written into the lock")
	restoreOnly := flag.Bool("restore-only", false, "take the lock, restore prices, release")
	flag.Parse()

	if err := run(o, *restoreOnly); err != nil {
		logf("FAILED: %v", err)
		os.Exit(1)
	}
}

func logf(format string, a ...any) {
	fmt.Printf("%s %s\n", time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, a...))
}

// ── keys ─────────────────────────────────────────────────────────────────────

func readKeys(path string) (map[string]string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be mode 0600", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	return m, json.Unmarshal(b, &m)
}

func keyFrom(m map[string]string, name string) (*keypair.Full, error) {
	s, ok := m[name]
	if !ok {
		return nil, fmt.Errorf("key %q not in key file", name)
	}
	kp, err := keypair.ParseFull(s)
	if err != nil {
		return nil, fmt.Errorf("key %q: not a secret seed", name)
	}
	return kp, nil
}

// benchBorrowers loads or creates n borrower keys in a 0600 file.
func benchBorrowers(path string, n int) ([]*keypair.Full, error) {
	m := map[string]string{}
	if _, err := os.Stat(path); err == nil {
		if m, err = readKeys(path); err != nil {
			return nil, err
		}
	}
	changed := false
	var out []*keypair.Full
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("bench_borrower_%d", i)
		if _, ok := m[name]; !ok {
			kp, err := keypair.Random()
			if err != nil {
				return nil, err
			}
			m[name] = kp.Seed()
			changed = true
		}
		kp, err := keyFrom(m, name)
		if err != nil {
			return nil, err
		}
		out = append(out, kp)
	}
	if changed {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		b, _ := json.MarshalIndent(m, "", "  ")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			return nil, err
		}
		_ = os.Chmod(path, 0o600)
	}
	return out, nil
}

// ── lock ─────────────────────────────────────────────────────────────────────

func acquireLock(dir, who string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			owner := fmt.Sprintf("%s pid=%d host=%s since=%s\n", who, os.Getpid(), hostname(), time.Now().UTC().Format(time.RFC3339))
			return os.WriteFile(filepath.Join(dir, "owner"), []byte(owner), 0o644)
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("lock %s still held after %s", dir, wait)
		}
		holder, _ := os.ReadFile(filepath.Join(dir, "owner"))
		logf("lock held by: %s — retrying in 30s", strings.TrimSpace(string(holder)))
		time.Sleep(30 * time.Second)
	}
}

func releaseLock(dir string) {
	_ = os.Remove(filepath.Join(dir, "owner"))
	if err := os.Remove(dir); err != nil {
		logf("WARNING: could not remove lock %s: %v", dir, err)
		return
	}
	logf("lock released")
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

// ── chain helpers ────────────────────────────────────────────────────────────

type env struct {
	o        opts
	dep      deployment
	rpc      *soroban.Client
	hc       *http.Client
	deployer *keypair.Full
	operator *keypair.Full
	lineID   uint64
	xlmSAC   string

	depMu sync.Mutex // serialises deployer transactions (one sequence number)
}

func (e *env) invokeDeployer(contract, fn string, args ...xdr.ScVal) (*soroban.TxResult, error) {
	e.depMu.Lock()
	defer e.depMu.Unlock()
	return e.rpc.InvokeWithRetry(e.o.horizon, e.deployer, e.dep.Passphrase, contract, fn, soroban.DefaultRetry(), args...)
}

func oracleAsset(addr string) (xdr.ScVal, error) {
	a, err := soroban.ScvAddress(addr)
	if err != nil {
		return xdr.ScVal{}, err
	}
	return soroban.ScvVec(soroban.ScvSymbol("Stellar"), a), nil
}

// setPrices sets USDC = 1.00 and XLM = xlm on both mock oracles. Returns the
// time the last transaction landed.
func (e *env) setPrices(xlm float64) (time.Time, error) {
	usdcA, err := oracleAsset(e.dep.Assets.USDC)
	if err != nil {
		return time.Time{}, err
	}
	xlmA, err := oracleAsset(e.dep.Assets.XLM)
	if err != nil {
		return time.Time{}, err
	}
	px := int64(math.Round(xlm * unit))
	for _, o := range []string{e.dep.Mocks.OracleExternal, e.dep.Mocks.OracleDex} {
		if _, err := e.invokeDeployer(o, "set_price", usdcA, soroban.ScvI128(unit)); err != nil {
			return time.Time{}, fmt.Errorf("set_price USDC on %s: %w", o[:6], err)
		}
		if _, err := e.invokeDeployer(o, "set_price", xlmA, soroban.ScvI128(px)); err != nil {
			return time.Time{}, fmt.Errorf("set_price XLM on %s: %w", o[:6], err)
		}
	}
	return time.Now(), nil
}

// routerRate reads the mock router's (num, den) from its instance storage.
func (e *env) routerRate() (int64, int64, error) {
	addr, err := soroban.ScvAddress(e.dep.Mocks.Router)
	if err != nil {
		return 0, 0, err
	}
	key := xdr.LedgerKey{Type: xdr.LedgerEntryTypeContractData, ContractData: &xdr.LedgerKeyContractData{
		Contract:   *addr.Address,
		Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
		Durability: xdr.ContractDataDurabilityPersistent,
	}}
	kb, err := xdr.MarshalBase64(key)
	if err != nil {
		return 0, 0, err
	}
	entries, err := e.rpc.GetLedgerEntries([]string{kb})
	if err != nil || len(entries) == 0 {
		return 0, 0, fmt.Errorf("router instance: %v", err)
	}
	var data xdr.LedgerEntryData
	if err := xdr.SafeUnmarshalBase64(entries[0].XDR, &data); err != nil {
		return 0, 0, err
	}
	inst := data.ContractData.Val.Instance
	if inst == nil || inst.Storage == nil {
		return 0, 0, errors.New("router instance has no storage")
	}
	for _, ent := range *inst.Storage {
		if s, ok := ent.Key.GetSym(); ok && s == "rate" {
			v, ok := ent.Val.GetVec()
			if !ok || v == nil || len(*v) != 2 {
				return 0, 0, errors.New("router rate: not a pair")
			}
			num, ok1 := soroban.I128ToInt64((*v)[0])
			den, ok2 := soroban.I128ToInt64((*v)[1])
			if !ok1 || !ok2 {
				return 0, 0, errors.New("router rate: not i128")
			}
			return num, den, nil
		}
	}
	return 0, 0, errors.New("router rate unset")
}

func (e *env) setRouterRate(num, den int64) error {
	_, err := e.invokeDeployer(e.dep.Mocks.Router, "set_rate", soroban.ScvI128(num), soroban.ScvI128(den))
	return err
}

func (e *env) balance(token, holder string) (int64, error) {
	b, err := nectar.TokenBalance(e.rpc, e.dep.Passphrase, token, holder)
	if err != nil {
		return 0, err
	}
	if !b.IsInt64() {
		return 0, errors.New("balance exceeds int64")
	}
	return b.Int64(), nil
}

// horizonAccount is the subset of Horizon's account resource the bench needs.
type horizonAccount struct {
	Sequence string `json:"sequence"`
	Balances []struct {
		AssetCode   string `json:"asset_code"`
		AssetIssuer string `json:"asset_issuer"`
	} `json:"balances"`
}

func (e *env) account(addr string) (*horizonAccount, error) {
	resp, err := e.hc.Get(e.o.horizon + "/accounts/" + addr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("horizon account %s: HTTP %d", short(addr), resp.StatusCode)
	}
	var a horizonAccount
	return &a, json.NewDecoder(resp.Body).Decode(&a)
}

func (e *env) accountExists(addr string) bool {
	_, err := e.account(addr)
	return err == nil
}

func (e *env) friendbot(addr string) error {
	if e.accountExists(addr) {
		return nil
	}
	resp, err := http.Get("https://friendbot.stellar.org/?addr=" + addr)
	if err != nil {
		return err
	}
	resp.Body.Close()
	for i := 0; i < 10; i++ {
		if e.accountExists(addr) {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("friendbot did not fund %s (HTTP %d)", addr, resp.StatusCode)
}

func (e *env) trustUSDC(kp *keypair.Full) error {
	acct, err := e.account(kp.Address())
	if err != nil {
		return err
	}
	parts := strings.SplitN(e.dep.Assets.USDCClassic, ":", 2)
	for _, b := range acct.Balances {
		if b.AssetCode == parts[0] && b.AssetIssuer == parts[1] {
			return nil
		}
	}
	var seq int64
	if _, err := fmt.Sscan(acct.Sequence, &seq); err != nil {
		return fmt.Errorf("sequence: %w", err)
	}
	asset, err := txnbuild.CreditAsset{Code: parts[0], Issuer: parts[1]}.ToChangeTrustAsset()
	if err != nil {
		return err
	}
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: kp.Address(), Sequence: seq},
		IncrementSequenceNum: true,
		Operations:           []txnbuild.Operation{&txnbuild.ChangeTrust{Line: asset, Limit: txnbuild.MaxTrustlineLimit}},
		BaseFee:              10_000,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewTimeout(180)},
	})
	if err != nil {
		return err
	}
	if tx, err = tx.Sign(e.dep.Passphrase, kp); err != nil {
		return err
	}
	b64, err := tx.Base64()
	if err != nil {
		return err
	}
	resp, err := e.hc.PostForm(e.o.horizon+"/transactions", url.Values{"tx": {b64}})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("change_trust: HTTP %d: %s", resp.StatusCode, body)
	}
	return nil
}

// ── result types ─────────────────────────────────────────────────────────────

type borrowerResult struct {
	Address          string   `json:"address"`
	DetectedAt       string   `json:"detected_at,omitempty"`
	DetectionSecs    float64  `json:"detection_secs"` // crash landed → task first seen
	AuctionOpenedAt  string   `json:"auction_opened_at,omitempty"`
	AuctionBlock     int64    `json:"auction_start_block"`
	AuctionPct       int      `json:"auction_pct,omitempty"`
	FilledAt         string   `json:"filled_at,omitempty"`
	FillBlock        int64    `json:"fill_block"`
	AuctionAgeBlocks int64    `json:"auction_age_blocks_at_fill"`
	DetectToFillSecs float64  `json:"detect_to_fill_secs"`
	CrashToFillSecs  float64  `json:"crash_to_fill_secs"`
	ReactionSecs     float64  `json:"reaction_secs"` // first profitable cycle start → fill landed
	ExecuteLatencyMs int64    `json:"execute_latency_ms"`
	Drew             int64    `json:"drew"`
	Profit           int64    `json:"profit"`
	FeeStroops       int64    `json:"execute_fee_stroops"`
	TxHash           string   `json:"tx_hash,omitempty"`
	Cycle            int      `json:"fill_cycle"`
	Notes            []string `json:"notes,omitempty"`

	detected, opened, filled, firstProfitable time.Time
}

type cycleResult struct {
	N       int     `json:"n"`
	Secs    float64 `json:"secs"`
	Tasks   int     `json:"tasks"`
	Fills   int     `json:"fills"`
	Opened  int     `json:"auctions_opened"`
	Ledger  int64   `json:"ledger"`
	Started string  `json:"started"`
}

type runResult struct {
	Started            string            `json:"started"`
	Finished           string            `json:"finished"`
	Borrowers          int               `json:"borrowers"`
	CrashPrice         float64           `json:"crash_price"`
	MinProfit          float64           `json:"min_profit"`
	PollSecs           float64           `json:"poll_secs"`
	CrashLandedAt      string            `json:"crash_landed_at"`
	RouterRate         [2]int64          `json:"router_rate_used"`
	Results            []*borrowerResult `json:"results"`
	Cycles             []cycleResult     `json:"cycles"`
	MaxFillsOneCycle   int               `json:"max_fills_in_one_cycle"`
	MaxOpenedOneCycle  int               `json:"max_auctions_opened_in_one_cycle"`
	OperatorXLMSpent   int64             `json:"operator_xlm_spent_stroops"`
	OperatorUSDCEarned int64             `json:"operator_usdc_earned"`
	ExecuteFeesTotal   int64             `json:"execute_fees_total_stroops"`
	AuctionFeesTotal   int64             `json:"auction_open_fees_total_stroops"`
	Liquidated         int               `json:"liquidated"`
	Error              string            `json:"error,omitempty"`
}

// ── run ──────────────────────────────────────────────────────────────────────

func run(o opts, restoreOnly bool) (err error) {
	var dep deployment
	b, err := os.ReadFile(o.deployPath)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &dep); err != nil {
		return err
	}
	keys, err := readKeys(o.keysPath)
	if err != nil {
		return err
	}
	e := &env{o: o, dep: dep, rpc: soroban.NewClient(o.rpcURL), hc: &http.Client{Timeout: 30 * time.Second}}
	if e.deployer, err = keyFrom(keys, "deployer"); err != nil {
		return err
	}
	if e.operator, err = keyFrom(keys, "operator"); err != nil {
		return err
	}
	if _, err := fmt.Sscan(dep.Steps.HouseLine.ID, &e.lineID); err != nil {
		return fmt.Errorf("line id: %w", err)
	}
	if e.xlmSAC, err = soroban.NativeContractID(dep.Passphrase); err != nil {
		return err
	}

	logf("acquiring %s", o.lockDir)
	if err := acquireLock(o.lockDir, o.who, o.lockWait); err != nil {
		return err
	}
	logf("lock acquired")

	// Whatever happens from here, restore and release.
	var restoreOnce sync.Once
	var routerNum, routerDen int64
	restore := func() {
		restoreOnce.Do(func() {
			logf("restoring prices: USDC 1.00, XLM %.2f", o.restore)
			var rerr error
			for i := 0; i < 5; i++ {
				if _, rerr = e.setPrices(o.restore); rerr == nil {
					break
				}
				logf("restore attempt %d failed: %v", i+1, rerr)
				time.Sleep(5 * time.Second)
			}
			if rerr != nil {
				logf("WARNING: prices NOT restored; keeping the lock so nobody runs against a moved price: %v", rerr)
				return
			}
			if routerNum > 0 && routerDen > 0 {
				if err := e.setRouterRate(routerNum, routerDen); err != nil {
					logf("WARNING: router rate not restored: %v", err)
				} else {
					logf("router rate restored to %d/%d", routerNum, routerDen)
				}
			}
			releaseLock(o.lockDir)
		})
	}
	defer restore()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		logf("interrupted")
		restore()
		os.Exit(130)
	}()

	if restoreOnly {
		return nil
	}

	res := &runResult{Started: time.Now().UTC().Format(time.RFC3339), Borrowers: o.n, CrashPrice: o.crash,
		MinProfit: o.minProfit, PollSecs: o.poll.Seconds()}
	defer func() {
		res.Finished = time.Now().UTC().Format(time.RFC3339)
		if err != nil {
			res.Error = err.Error()
		}
		writeResult(o.out, res)
	}()

	// Preconditions.
	reg := &nectar.Registry{RPC: e.rpc, Passphrase: dep.Passphrase, HorizonURL: o.horizon, ID: dep.Nectar.Registry}
	if active, err := reg.IsActive(e.operator.Address()); err != nil || !active {
		return fmt.Errorf("operator not active (err %v)", err)
	}
	pool := &nectar.Pool{RPC: e.rpc, Passphrase: dep.Passphrase, HorizonURL: o.horizon, ID: dep.Nectar.Pool}
	if p, err := pool.Paused(); err != nil || p {
		return fmt.Errorf("pool paused=%v err=%v", p, err)
	}
	if tripped, err := pool.CollateralPaused(dep.Assets.XLM); err != nil || tripped {
		return fmt.Errorf("XLM breaker tripped=%v err=%v: needs the guardian", tripped, err)
	}
	line, err := pool.Line(e.lineID)
	if err != nil {
		return err
	}
	logf("line %d: active=%v headroom=%d market=%s", line.ID, line.Active, line.Headroom(), line.Market)
	if routerNum, routerDen, err = e.routerRate(); err != nil {
		logf("router rate unreadable (%v): it will not be restored", err)
	} else {
		logf("router rate before: %d/%d", routerNum, routerDen)
	}

	// Borrowers.
	borrowers, err := benchBorrowers(o.benchKeys, o.n)
	if err != nil {
		return err
	}
	logf("setting prices to USDC 1.00 / XLM %.2f for borrower setup", o.restore)
	if _, err := e.setPrices(o.restore); err != nil {
		return err
	}
	var addrs []string
	for i, kp := range borrowers {
		addr := kp.Address()
		addrs = append(addrs, addr)
		if err := e.friendbot(addr); err != nil {
			return err
		}
		if err := e.trustUSDC(kp); err != nil {
			return fmt.Errorf("trustline %d: %w", i, err)
		}
		pos, err := core.LoadPosition(e.rpc, dep.Passphrase, dep.Blend.Pool, addr)
		if err == nil && pos != nil && pos.HasDebt() {
			logf("borrower %d %s already has debt: reusing", i, short(addr))
			continue
		}
		reqs := []core.PoolRequest{
			{Type: 2, Address: dep.Assets.XLM, Amount: o.collateral * unit},
			{Type: 4, Address: dep.Assets.USDC, Amount: o.borrow * unit},
		}
		hash, err := core.SubmitRequests(e.rpc, o.horizon, kp, dep.Passphrase, dep.Blend.Pool, reqs)
		if err != nil {
			return fmt.Errorf("borrower %d position: %w", i, err)
		}
		logf("borrower %d %s: %d XLM collateral, %d USDC debt (tx %s)", i, short(addr), o.collateral, o.borrow, hash[:8])
	}

	// The executor sells the seized XLM to the mock router, which pays out of
	// its own USDC balance. Make sure it can.
	need := int64(float64(o.n*int(o.collateral))*o.crash*1.2) * unit
	if rb, err := e.balance(dep.Assets.USDC, dep.Mocks.Router); err == nil && rb < need {
		logf("router USDC %d below %d: topping up", rb, need)
		to, _ := soroban.ScvAddress(dep.Mocks.Router)
		if _, err := e.invokeDeployer(dep.Assets.USDC, "mint", to, soroban.ScvI128(need-rb)); err != nil {
			return fmt.Errorf("router top-up: %w", err)
		}
	}
	// Router rate just under the oracle so the executor's oracle floor
	// (max_slippage_bps 200) passes: 0.5% below the crash price.
	num, den := int64(math.Round(o.crash*0.995*1e6)), int64(1e6)
	if err := e.setRouterRate(num, den); err != nil {
		return err
	}
	res.RouterRate = [2]int64{num, den}

	xlmBefore, err := e.balance(e.xlmSAC, e.operator.Address())
	if err != nil {
		return err
	}
	usdcBefore, err := e.balance(dep.Assets.USDC, e.operator.Address())
	if err != nil {
		return err
	}

	// The crash.
	logf("CRASH: XLM %.2f → %.2f", o.restore, o.crash)
	crashAt, err := e.setPrices(o.crash)
	if err != nil {
		return err
	}
	res.CrashLandedAt = crashAt.UTC().Format(time.RFC3339Nano)

	// Keep oracle prices fresh: the pool refuses executions on prices older
	// than max_staleness_secs (600 s) and anyone may trip the breaker.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		t := time.NewTicker(4 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := e.setPrices(o.crash); err != nil {
					logf("price refresh failed: %v", err)
				} else {
					logf("prices refreshed")
				}
			}
		}
	}()

	err = e.keeperLoop(ctx, res, addrs, crashAt)

	xlmAfter, xerr := e.balance(e.xlmSAC, e.operator.Address())
	usdcAfter, uerr := e.balance(dep.Assets.USDC, e.operator.Address())
	if xerr == nil {
		res.OperatorXLMSpent = xlmBefore - xlmAfter
	}
	if uerr == nil {
		res.OperatorUSDCEarned = usdcAfter - usdcBefore
	}
	res.AuctionFeesTotal = res.OperatorXLMSpent - res.ExecuteFeesTotal
	cancel()
	summarize(res)
	return err
}

// keeperLoop runs the keeper's Blend adapter exactly as main.go's cycle does,
// restricted to the bench borrowers, until each has one landed fill.
func (e *env) keeperLoop(ctx context.Context, res *runResult, addrs []string, crashAt time.Time) error {
	o, dep := e.o, e.dep
	pool := &nectar.Pool{RPC: e.rpc, Passphrase: dep.Passphrase, HorizonURL: o.horizon, ID: dep.Nectar.Pool}
	ad := blendadapter.NewAdapter(blendadapter.Config{
		PoolAddr:       dep.Blend.Pool,
		Pool:           pool,
		LineID:         e.lineID,
		MinProfit:      o.minProfit,
		HorizonURL:     o.horizon,
		Passphrase:     dep.Passphrase,
		UsdcAddr:       dep.Assets.USDC,
		WatchAddresses: addrs, // Index nil: only the bench borrowers are probed
		KeeperAddress:  e.operator.Address(),
	}, nil)
	blendadapter.SetLoggers(func(msg, _, user string, pct int, start int64) {
		logf("  adapter: %s user=%s pct=%d start=%d", msg, short(user), pct, start)
	}, func(string, string, int64, error) {})

	byAddr := map[string]*borrowerResult{}
	for _, a := range addrs {
		r := &borrowerResult{Address: a}
		byAddr[a] = r
		res.Results = append(res.Results, r)
	}
	deadline := time.Now().Add(o.timeout)
	tick := time.NewTicker(o.poll)
	defer tick.Stop()
	for n := 1; ; n++ {
		start := time.Now()
		cr := cycleResult{N: n, Started: start.UTC().Format(time.RFC3339)}
		tasks, err := ad.GetTasks(e.rpc)
		if err != nil {
			logf("cycle %d: scan failed: %v", n, err)
		}
		adapters.SortByPriority(tasks)
		for _, t := range tasks {
			r := byAddr[t.Target]
			if t.Type != "liquidation" || r == nil || !r.filled.IsZero() {
				continue
			}
			cr.Tasks++
			if r.detected.IsZero() {
				r.detected = start
				r.DetectedAt = start.UTC().Format(time.RFC3339Nano)
				r.DetectionSecs = start.Sub(crashAt).Seconds()
				logf("cycle %d: detected %s hf=%.4f", n, short(t.Target), t.Health)
			}
			hadAuction := !r.opened.IsZero()
			out, xerr := ad.Execute(e.rpc, e.operator, t)
			switch {
			case xerr != nil:
				logf("cycle %d: %s execute error: %v", n, short(t.Target), xerr)
				r.Notes = appendNote(r.Notes, "error: "+xerr.Error())
				continue
			case out.Success:
				r.filled = time.Now()
				r.FilledAt = r.filled.UTC().Format(time.RFC3339Nano)
				r.FillBlock = out.Block
				r.TxHash = out.TxHash
				r.Drew, r.Profit = out.Drew, out.Profit
				r.ExecuteLatencyMs = out.Latency.Milliseconds()
				r.Cycle = n
				r.DetectToFillSecs = r.filled.Sub(r.detected).Seconds()
				r.CrashToFillSecs = r.filled.Sub(crashAt).Seconds()
				if r.firstProfitable.IsZero() {
					r.firstProfitable = start
				}
				r.ReactionSecs = r.filled.Sub(r.firstProfitable).Seconds()
				r.AuctionAgeBlocks = out.Block - r.AuctionBlock
				if fee, ferr := e.rpc.TxFee(out.TxHash); ferr == nil {
					r.FeeStroops = fee
					res.ExecuteFeesTotal += fee
				} else {
					r.Notes = appendNote(r.Notes, "fee lookup: "+ferr.Error())
				}
				cr.Fills++
				logf("cycle %d: FILLED %s draw=%d profit=%d tx=%s", n, short(t.Target), out.Drew, out.Profit, out.TxHash)
			default:
				if strings.Contains(out.Note, "simulated profit") || strings.Contains(out.Note, "simulation refused") || strings.Contains(out.Note, "not landed") {
					// Past the lot/bid gate: from here on it is keeper reaction time.
					if r.firstProfitable.IsZero() {
						r.firstProfitable = start
					}
				}
				r.Notes = appendNote(r.Notes, out.Note)
			}
			if !hadAuction {
				if au, aerr := core.GetAuction(e.rpc, dep.Passphrase, dep.Blend.Pool, t.Target); aerr == nil && au != nil {
					r.opened = time.Now()
					r.AuctionOpenedAt = r.opened.UTC().Format(time.RFC3339Nano)
					r.AuctionBlock = au.StartBlock
					cr.Opened++
				}
			}
		}
		cr.Secs = time.Since(start).Seconds()
		cr.Ledger, _ = e.rpc.LatestLedger()
		res.Cycles = append(res.Cycles, cr)
		if cr.Fills > res.MaxFillsOneCycle {
			res.MaxFillsOneCycle = cr.Fills
		}
		if cr.Opened > res.MaxOpenedOneCycle {
			res.MaxOpenedOneCycle = cr.Opened
		}
		if cr.Tasks > 0 || cr.Fills > 0 || n%6 == 0 {
			logf("cycle %d: %.1fs ledger=%d tasks=%d opened=%d fills=%d", n, cr.Secs, cr.Ledger, cr.Tasks, cr.Opened, cr.Fills)
		}

		done := 0
		for _, r := range res.Results {
			if !r.filled.IsZero() {
				done++
			}
		}
		res.Liquidated = done
		if done == len(res.Results) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout: %d of %d liquidated", done, len(res.Results))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// appendNote keeps the distinct notes, in order, bounded.
func appendNote(notes []string, n string) []string {
	// Collapse the per-cycle ratio in "not profitable yet (x < y)".
	if i := strings.Index(n, "not profitable yet"); i >= 0 {
		n = "not profitable yet"
	}
	for _, x := range notes {
		if x == n {
			return notes
		}
	}
	if len(notes) >= 12 {
		return notes
	}
	return append(notes, n)
}

func summarize(r *runResult) {
	logf("──────── results ────────")
	var d2f, det, react, lat []float64
	for _, b := range r.Results {
		if b.FilledAt == "" {
			logf("%s: NOT filled; notes %v", short(b.Address), b.Notes)
			continue
		}
		det = append(det, b.DetectionSecs)
		d2f = append(d2f, b.DetectToFillSecs)
		react = append(react, b.ReactionSecs)
		lat = append(lat, float64(b.ExecuteLatencyMs)/1000)
		logf("%s: detect %.1fs, detect→fill %.1fs (auction age %d blocks), reaction %.1fs, execute %.1fs, fee %d stroops, profit %d",
			short(b.Address), b.DetectionSecs, b.DetectToFillSecs, b.AuctionAgeBlocks, b.ReactionSecs,
			float64(b.ExecuteLatencyMs)/1000, b.FeeStroops, b.Profit)
	}
	logf("liquidated %d/%d; max fills in one cycle %d; max auctions opened in one cycle %d",
		r.Liquidated, r.Borrowers, r.MaxFillsOneCycle, r.MaxOpenedOneCycle)
	logf("detection median %.1fs; detect→fill median %.1fs; reaction median %.1fs; execute median %.1fs",
		median(det), median(d2f), median(react), median(lat))
	logf("operator XLM spent %d stroops (execute %d, auction-open etc %d); keeper USDC earned %d",
		r.OperatorXLMSpent, r.ExecuteFeesTotal, r.AuctionFeesTotal, r.OperatorUSDCEarned)
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func writeResult(path string, r *runResult) {
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	b, _ := json.MarshalIndent(r, "", "  ")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		logf("write %s: %v", path, err)
		return
	}
	logf("results written to %s", path)
}

func short(a string) string {
	if len(a) < 10 {
		return a
	}
	return a[:4] + ".." + a[len(a)-4:]
}
