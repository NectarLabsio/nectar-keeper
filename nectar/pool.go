// Package nectar is the keeper's client for the Nectar v2 contracts: the
// NectarPool commitment lines and `execute`, and the OperatorRegistry.
//
// In v2 the keeper never holds depositor capital. It calls
// NectarPool.execute(line, operator, amount, params); in one transaction the
// pool funds the line's executor, the executor fills the Blend auction and
// sells the collateral, and the pool checks its own balance came back with a
// profit. A keeper that sends bad params can only make its own call fail.
package nectar

import (
	"errors"
	"fmt"
	"math/big"
	"sort"

	"github.com/stellar/go/keypair"
	"github.com/stellar/go/xdr"

	"github.com/nectarlabsio/nectar-keeper/soroban"
)

// NectarPool contract errors (nectar-contracts contracts/nectar-pool/src/errors.rs).
var poolErrors = map[uint32]string{
	1: "InvalidConfig", 2: "InvalidAmount", 4: "MathOverflow", 5: "Paused",
	11: "Illiquid", 15: "NotConfigured", 17: "NoDexFeed", 18: "CollateralPaused",
	19: "OracleUnavailable", 20: "Unauthorized", 22: "LineNotFound", 24: "Reentrant",
	25: "LineInactive", 26: "PremiumExhausted", 27: "LineCapExceeded",
	28: "OperatorInactive", 29: "NotProfitable", 31: "BufferBreached",
}

// BlendLiquidationExecutor contract errors
// (nectar-contracts contracts/blend-liquidation-executor/src/lib.rs).
var executorErrors = map[uint32]string{
	1: "InvalidConfig", 2: "InvalidParams", 3: "PoolNotAllowed", 4: "NoRoute",
	5: "OracleUnavailable", 6: "MathOverflow",
}

// Executor error codes the keeper acts on.
const ExecInvalidParams uint32 = 2

// ContractError is a contract error code found in an RPC error string, with
// the contract that raised it when the simulation's diagnostic events named
// one (soroban.ErrorWithOrigin's " @C…" tag).
type ContractError struct {
	Code   uint32
	Origin string // "" when unknown
}

// ParseError extracts the contract error from msg, if any.
func ParseError(msg string) (ContractError, bool) {
	code, ok := soroban.ParseContractCode(msg)
	if !ok {
		return ContractError{}, false
	}
	return ContractError{Code: code, Origin: soroban.ParseErrorOrigin(msg)}, true
}

// FromExecutor reports whether the error is executorID's code `code`.
func (e ContractError) FromExecutor(executorID string, code uint32) bool {
	return e.Code == code && e.Origin != "" && e.Origin == executorID
}

// ErrorName names the contract error found in an RPC error string, or returns
// "" when there is none. Codes overlap between contracts, so the name is taken
// from the table of the contract that raised it: the pool's names bare
// ("Paused"), the executor's prefixed ("executor:NoRoute"), and any other
// contract as "C…xxxx#N". With no origin tag (no diagnostic events) the code
// is read against the pool, the contract the keeper called.
func ErrorName(msg, poolID, executorID string) string {
	e, ok := ParseError(msg)
	if !ok {
		return ""
	}
	switch {
	case e.Origin == "" || e.Origin == poolID:
		if n, ok := poolErrors[e.Code]; ok {
			return n
		}
		return fmt.Sprintf("#%d", e.Code)
	case e.Origin == executorID:
		if n, ok := executorErrors[e.Code]; ok {
			return "executor:" + n
		}
		return fmt.Sprintf("executor:#%d", e.Code)
	default:
		return fmt.Sprintf("%s…%s#%d", e.Origin[:4], e.Origin[len(e.Origin)-4:], e.Code)
	}
}

// Line is the subset of a NectarPool commitment line the keeper acts on.
type Line struct {
	ID          uint64
	Market      string // Blend pool whose liquidations the line serves
	Collateral  string
	Executor    string
	NotionalCap int64
	PerExecCap  int64
	Used        int64
	Active      bool
	Expiry      uint64
	Executions  uint64
	TotalProfit int64
}

// Headroom is the most one execution may draw right now.
func (l *Line) Headroom() int64 {
	h := l.NotionalCap - l.Used
	if l.PerExecCap < h {
		h = l.PerExecCap
	}
	if h < 0 {
		return 0
	}
	return h
}

// FillParams mirrors BlendLiquidationExecutor's FillParams. The executor
// decodes it from XDR, so it is encoded as a #[contracttype] struct: an ScMap
// with symbol keys in sorted order.
type FillParams struct {
	BlendPool  string
	User       string
	FillPct    uint32
	Collateral string
	Repay      int64
	Deadline   uint64
}

// Encode returns the XDR bytes the executor expects in `run(params)`.
func (p FillParams) Encode() ([]byte, error) {
	if p.FillPct == 0 || p.FillPct > 100 {
		return nil, fmt.Errorf("fill_pct %d out of range 1..100", p.FillPct)
	}
	if p.Repay <= 0 {
		return nil, errors.New("repay must be positive")
	}
	vals := map[string]xdr.ScVal{
		"fill_pct": soroban.ScvU32(p.FillPct),
		"repay":    soroban.ScvI128(p.Repay),
		"deadline": soroban.ScvU64(p.Deadline),
	}
	for k, a := range map[string]string{"blend_pool": p.BlendPool, "user": p.User, "collateral": p.Collateral} {
		v, err := soroban.ScvAddress(a)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		vals[k] = v
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	m := make(xdr.ScMap, 0, len(keys))
	for _, k := range keys {
		m = append(m, xdr.ScMapEntry{Key: soroban.ScvSymbol(k), Val: vals[k]})
	}
	mp := &m
	return xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &mp}.MarshalBinary()
}

// Pool is a NectarPool client bound to one contract.
type Pool struct {
	RPC        *soroban.Client
	Passphrase string
	HorizonURL string
	ID         string
}

func (p *Pool) read(fn string, args ...xdr.ScVal) (xdr.ScVal, error) {
	sim, err := p.RPC.SimulateRead(p.Passphrase, p.ID, fn, args...)
	if err != nil {
		return xdr.ScVal{}, fmt.Errorf("%s: %w", fn, err)
	}
	if sim.Error != "" {
		return xdr.ScVal{}, fmt.Errorf("%s: %s", fn, sim.ErrorWithOrigin())
	}
	if len(sim.Results) == 0 {
		return xdr.ScVal{}, fmt.Errorf("%s: empty simulation result", fn)
	}
	var v xdr.ScVal
	if err := xdr.SafeUnmarshalBase64(sim.Results[0].XDR, &v); err != nil {
		return xdr.ScVal{}, fmt.Errorf("%s: decode: %w", fn, err)
	}
	return v, nil
}

// Paused reports the pool's guardian pause flag.
func (p *Pool) Paused() (bool, error) {
	v, err := p.read("paused")
	if err != nil {
		return false, err
	}
	b, ok := v.GetB()
	if !ok {
		return false, errors.New("paused: not a bool")
	}
	return b, nil
}

// CollateralPaused reports whether the circuit breaker for a collateral is
// tripped. While it is, execute refuses lines on that collateral
// (CollateralPaused).
func (p *Pool) CollateralPaused(collateral string) (bool, error) {
	a, err := soroban.ScvAddress(collateral)
	if err != nil {
		return false, err
	}
	v, err := p.read("collateral_paused", a)
	if err != nil {
		return false, err
	}
	b, ok := v.GetB()
	if !ok {
		return false, errors.New("collateral_paused: not a bool")
	}
	return b, nil
}

// TokenBalance reads a SEP-41 token balance (e.g. the USDC or native XLM
// SAC) for holder, in base units.
func TokenBalance(rpc *soroban.Client, passphrase, token, holder string) (*big.Int, error) {
	a, err := soroban.ScvAddress(holder)
	if err != nil {
		return nil, err
	}
	sim, err := rpc.SimulateRead(passphrase, token, "balance", a)
	if err != nil {
		return nil, fmt.Errorf("balance: %w", err)
	}
	if sim.Error != "" {
		return nil, fmt.Errorf("balance: %s", sim.Error)
	}
	if len(sim.Results) == 0 {
		return nil, errors.New("balance: empty simulation result")
	}
	var v xdr.ScVal
	if err := xdr.SafeUnmarshalBase64(sim.Results[0].XDR, &v); err != nil {
		return nil, fmt.Errorf("balance: decode: %w", err)
	}
	return i128Big(v)
}

// I128 reads a no-argument i128 getter (total_assets, junior_total_assets, ...).
func (p *Pool) I128(fn string) (*big.Int, error) {
	v, err := p.read(fn)
	if err != nil {
		return nil, err
	}
	return i128Big(v)
}

// Line reads one commitment line.
func (p *Pool) Line(id uint64) (*Line, error) {
	v, err := p.read("line", soroban.ScvU64(id))
	if err != nil {
		return nil, err
	}
	return parseLine(v)
}

// SimulateExecute dry-runs `execute` and returns the profit the pool would
// realize. A refusal comes back as an error naming the pool error when there
// is one (see ErrorName).
func (p *Pool) SimulateExecute(lineID uint64, operator string, amount int64, params []byte) (int64, error) {
	args, err := executeArgs(lineID, operator, amount, params)
	if err != nil {
		return 0, err
	}
	v, err := p.read("execute", args...)
	if err != nil {
		return 0, err
	}
	n, err := i128Big(v)
	if err != nil {
		return 0, err
	}
	if !n.IsInt64() {
		return 0, errors.New("execute: profit exceeds int64")
	}
	return n.Int64(), nil
}

// Execute submits `execute` signed by the operator and waits for it to land.
func (p *Pool) Execute(kp *keypair.Full, lineID uint64, amount int64, params []byte) (*soroban.TxResult, error) {
	args, err := executeArgs(lineID, kp.Address(), amount, params)
	if err != nil {
		return nil, err
	}
	return p.RPC.Invoke(p.HorizonURL, kp, p.Passphrase, p.ID, "execute", args...)
}

func executeArgs(lineID uint64, operator string, amount int64, params []byte) ([]xdr.ScVal, error) {
	op, err := soroban.ScvAddress(operator)
	if err != nil {
		return nil, err
	}
	b := xdr.ScBytes(params)
	return []xdr.ScVal{soroban.ScvU64(lineID), op, soroban.ScvI128(amount), {Type: xdr.ScValTypeScvBytes, Bytes: &b}}, nil
}

func parseLine(v xdr.ScVal) (*Line, error) {
	m, ok := v.GetMap()
	if !ok || m == nil {
		return nil, errors.New("line: not a map")
	}
	f := fields(*m)
	l := &Line{}
	var err error
	if l.ID, err = u64(f["id"]); err != nil {
		return nil, fmt.Errorf("line.id: %w", err)
	}
	if b, ok := f["active"].GetB(); ok {
		l.Active = b
	} else {
		return nil, errors.New("line.active: not a bool")
	}
	if l.Used, err = i128(f["used"]); err != nil {
		return nil, fmt.Errorf("line.used: %w", err)
	}
	l.Executions, _ = u64(f["executions"])
	l.TotalProfit, _ = i128(f["total_profit"])
	pm, ok := f["params"].GetMap()
	if !ok || pm == nil {
		return nil, errors.New("line.params: not a map")
	}
	pf := fields(*pm)
	for k, dst := range map[string]*string{"market": &l.Market, "collateral": &l.Collateral, "executor": &l.Executor} {
		a, ok := pf[k].GetAddress()
		if !ok {
			return nil, fmt.Errorf("line.params.%s: not an address", k)
		}
		if *dst, err = soroban.ParseAddress(a); err != nil {
			return nil, fmt.Errorf("line.params.%s: %w", k, err)
		}
	}
	if l.NotionalCap, err = i128(pf["notional_cap"]); err != nil {
		return nil, fmt.Errorf("line.params.notional_cap: %w", err)
	}
	if l.PerExecCap, err = i128(pf["per_exec_cap"]); err != nil {
		return nil, fmt.Errorf("line.params.per_exec_cap: %w", err)
	}
	if l.Expiry, err = u64(pf["expiry"]); err != nil {
		return nil, fmt.Errorf("line.params.expiry: %w", err)
	}
	return l, nil
}

func fields(m xdr.ScMap) map[string]xdr.ScVal {
	out := make(map[string]xdr.ScVal, len(m))
	for _, e := range m {
		if s, ok := e.Key.GetSym(); ok {
			out[string(s)] = e.Val
		}
	}
	return out
}

func u64(v xdr.ScVal) (uint64, error) {
	n, ok := v.GetU64()
	if !ok {
		return 0, errors.New("not a u64")
	}
	return uint64(n), nil
}

func i128Big(v xdr.ScVal) (*big.Int, error) {
	p, ok := v.GetI128()
	if !ok {
		return nil, errors.New("not an i128")
	}
	n := new(big.Int).SetInt64(int64(p.Hi))
	n.Lsh(n, 64)
	return n.Or(n, new(big.Int).SetUint64(uint64(p.Lo))), nil
}

func i128(v xdr.ScVal) (int64, error) {
	n, err := i128Big(v)
	if err != nil {
		return 0, err
	}
	if !n.IsInt64() {
		return 0, errors.New("i128 exceeds int64")
	}
	return n.Int64(), nil
}

// DecodeFillParams is the inverse of FillParams.Encode (used by tests and
// logs).
func DecodeFillParams(b []byte) (FillParams, error) {
	var v xdr.ScVal
	if err := v.UnmarshalBinary(b); err != nil {
		return FillParams{}, err
	}
	m, ok := v.GetMap()
	if !ok || m == nil {
		return FillParams{}, errors.New("fill params: not a map")
	}
	f := fields(*m)
	var p FillParams
	for k, dst := range map[string]*string{"blend_pool": &p.BlendPool, "user": &p.User, "collateral": &p.Collateral} {
		a, ok := f[k].GetAddress()
		if !ok {
			return FillParams{}, fmt.Errorf("fill params: %s not an address", k)
		}
		s, err := soroban.ParseAddress(a)
		if err != nil {
			return FillParams{}, err
		}
		*dst = s
	}
	pct, ok := f["fill_pct"].GetU32()
	if !ok {
		return FillParams{}, errors.New("fill params: fill_pct")
	}
	p.FillPct = uint32(pct)
	var err error
	if p.Repay, err = i128(f["repay"]); err != nil {
		return FillParams{}, err
	}
	if p.Deadline, err = u64(f["deadline"]); err != nil {
		return FillParams{}, err
	}
	return p, nil
}
