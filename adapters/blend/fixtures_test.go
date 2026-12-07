package blend

// Shared fakes for the adapter tests: a balance table standing in for chain
// state, a scripted DEX, and the two-reserve sandbox pool.

import (
	"errors"
	"math/big"
	"testing"

	"github.com/stellar/go/keypair"

	"github.com/nectarlabsio/nectar-keeper/adapters"
	core "github.com/nectarlabsio/nectar-keeper/blend"
	"github.com/nectarlabsio/nectar-keeper/dex"
)

const (
	tUSDC = "CBIELTK6YBZJU5UP2WWQEUCYKLPU6AUNZ2BQ4WWFEIE3USCIHMXQDAMA"
	tXLM  = "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC"
	tPool = "CBUBTHATT25SGJWXYWL47XN2J372XAJWTNKZAIKVMBBW6SYOIF6PCK3V"
	tUser = "GCCTPHRTKMZMQEOH26GZGD3VQUYALUZZDWRP37ZC3QBDOXQHWQ2MNOIJ"

	feeXLM     = int64(10_000_000_000) // keeper's own 1000 XLM fee balance
	floatUSDC  = int64(50_000_000)     // keeper's own 5 USDC float
	settleDebt = int64(100_000_000)    // 10 USDC dTokens owed (DRate 1.0)
	settleNeed = int64(101_000_000)    // padded by drawBufferBps (1%)
	seizedXLM  = int64(1_000_000_000)  // 100 XLM seized collateral
)

// balTable is the fake chain state: token balances of the keeper.
type balTable struct {
	m    map[string]int64
	errs map[string]error // per-asset read failures
}

func newBalTable() *balTable {
	return &balTable{m: map[string]int64{tUSDC: floatUSDC, tXLM: feeXLM}, errs: map[string]error{}}
}
func (b *balTable) add(asset string, d int64) { b.m[asset] += d }

type fakeDex struct {
	bal     *balTable
	quoteFn func(from, to string, out int64) (int64, error)
	convFn  func(from, to string, out, maxIn int64) (*dex.SwapResult, error)
	swapFn  func(token string, amount, ref int64) (*dex.SwapResult, error)

	swapToCalls  []int64 // amounts passed to SwapToUSDC
	convertCalls []int64 // amountOut passed to ConvertExactOut
}

func (f *fakeDex) QuoteConvertIn(from, to string, amountOut int64) (int64, error) {
	panic("QuoteConvertIn not expected in these tests")
}
func (f *fakeDex) QuoteIn(from, to string, amountOut int64) (int64, error) {
	if f.quoteFn == nil {
		return 0, dex.ErrNoRoute
	}
	return f.quoteFn(from, to, amountOut)
}
func (f *fakeDex) ConvertExactOut(kp *keypair.Full, from, to string, amountOut, maxIn int64) (*dex.SwapResult, error) {
	f.convertCalls = append(f.convertCalls, amountOut)
	if f.convFn == nil {
		return nil, errors.New("no convert configured")
	}
	return f.convFn(from, to, amountOut, maxIn)
}
func (f *fakeDex) SwapToUSDC(kp *keypair.Full, token string, amount, ref int64) (*dex.SwapResult, error) {
	f.swapToCalls = append(f.swapToCalls, amount)
	if f.swapFn == nil {
		return nil, dex.ErrNoRoute
	}
	return f.swapFn(token, amount, ref)
}

// testPool builds the two-reserve pool the sandbox uses: USDC $1, XLM $0.10.
func testPool() *core.PoolState {
	return &core.PoolState{Reserves: map[string]*core.Reserve{
		tUSDC: {Asset: tUSDC, Index: 0, Decimals: 7, BRate: 1.0, DRate: 1.0, OraclePrice: 1.0},
		tXLM:  {Asset: tXLM, Index: 1, Decimals: 7, BRate: 1.0, DRate: 1.0, OraclePrice: 0.1},
	}}
}

func testAdapter(fd *fakeDex) *Adapter {
	a := NewAdapter(Config{
		PoolAddr:   tPool,
		MinProfit:  1.02,
		Passphrase: "test",
		UsdcAddr:   tUSDC,
	}, nil)
	if fd != nil {
		a.dex = fd
	}
	return a
}

func usdcAuction() *core.Auction {
	return &core.Auction{
		User:       tUser,
		Type:       core.AuctionUserLiquidation,
		StartBlock: 1000,
		Bid:        map[string]*big.Int{tUSDC: big.NewInt(settleDebt)},
		Lot:        map[string]*big.Int{tXLM: big.NewInt(seizedXLM)},
	}
}

func mkTask() adapters.Task {
	return adapters.Task{
		Protocol: "blend",
		Type:     "liquidation",
		Target:   tUser,
		Data:     taskData{pool: testPool(), bidAssets: []string{tUSDC}, lotAssets: []string{tXLM}},
	}
}

func mustKPExec(t *testing.T) *keypair.Full {
	t.Helper()
	kp, err := keypair.Random()
	if err != nil {
		t.Fatal(err)
	}
	return kp
}
