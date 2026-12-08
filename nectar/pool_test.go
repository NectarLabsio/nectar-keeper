package nectar

import (
	"testing"

	"github.com/stellar/go/keypair"
	"github.com/stellar/go/xdr"

	"github.com/nectarlabsio/nectar-keeper/soroban"
)

func addr(t *testing.T) string {
	t.Helper()
	return keypair.MustRandom().Address()
}

func TestFillParamsEncodeSortedStruct(t *testing.T) {
	p := FillParams{BlendPool: addr(t), User: addr(t), FillPct: 100, Collateral: addr(t), Repay: 6_018_000_000, Deadline: 1_800_000_000}
	b, err := p.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var v xdr.ScVal
	if err := v.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
	m, ok := v.GetMap()
	if !ok {
		t.Fatal("not a map")
	}
	want := []string{"blend_pool", "collateral", "deadline", "fill_pct", "repay", "user"}
	if len(*m) != len(want) {
		t.Fatalf("got %d fields", len(*m))
	}
	for i, e := range *m {
		if s, _ := e.Key.GetSym(); string(s) != want[i] {
			t.Fatalf("key %d = %s, want %s (soroban requires sorted keys)", i, s, want[i])
		}
	}
	f := fields(*m)
	if r, _ := i128(f["repay"]); r != p.Repay {
		t.Fatalf("repay %d", r)
	}
	if n, _ := f["fill_pct"].GetU32(); uint32(n) != 100 {
		t.Fatalf("fill_pct %d", n)
	}
	a, _ := f["user"].GetAddress()
	if s, _ := soroban.ParseAddress(a); s != p.User {
		t.Fatalf("user %s", s)
	}
}

func TestFillParamsRejectsBadInput(t *testing.T) {
	base := FillParams{BlendPool: addr(t), User: addr(t), FillPct: 50, Collateral: addr(t), Repay: 1, Deadline: 1}
	for name, mut := range map[string]func(*FillParams){
		"pct 0":    func(p *FillParams) { p.FillPct = 0 },
		"pct 101":  func(p *FillParams) { p.FillPct = 101 },
		"repay 0":  func(p *FillParams) { p.Repay = 0 },
		"bad addr": func(p *FillParams) { p.User = "nope" },
	} {
		p := base
		mut(&p)
		if _, err := p.Encode(); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func sym(k string, v xdr.ScVal) xdr.ScMapEntry {
	return xdr.ScMapEntry{Key: soroban.ScvSymbol(k), Val: v}
}

func mapVal(es ...xdr.ScMapEntry) xdr.ScVal {
	m := xdr.ScMap(es)
	mp := &m
	return xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &mp}
}

func TestParseLine(t *testing.T) {
	market, coll, exec := addr(t), addr(t), addr(t)
	a := func(s string) xdr.ScVal { v, _ := soroban.ScvAddress(s); return v }
	b := true
	params := mapVal(
		sym("collateral", a(coll)), sym("executor", a(exec)), sym("expiry", soroban.ScvU64(9_999)),
		sym("market", a(market)), sym("notional_cap", soroban.ScvI128(250_000_000_000)),
		sym("per_exec_cap", soroban.ScvI128(50_000_000_000)),
	)
	v := mapVal(
		sym("active", xdr.ScVal{Type: xdr.ScValTypeScvBool, B: &b}), sym("executions", soroban.ScvU64(3)),
		sym("id", soroban.ScvU64(1)), sym("params", params), sym("total_profit", soroban.ScvI128(1_419_300_000)),
		sym("used", soroban.ScvI128(240_000_000_000)),
	)
	l, err := parseLine(v)
	if err != nil {
		t.Fatal(err)
	}
	if l.ID != 1 || !l.Active || l.Market != market || l.Collateral != coll || l.Executor != exec || l.Expiry != 9_999 || l.Executions != 3 {
		t.Fatalf("%+v", l)
	}
	// Notional left (10K) is below the per-execution cap (50K).
	if h := l.Headroom(); h != 10_000_000_000 {
		t.Fatalf("headroom %d", h)
	}
	l.Used = l.NotionalCap + 1
	if l.Headroom() != 0 {
		t.Fatal("over-used line must have zero headroom")
	}
}

func TestErrorName(t *testing.T) {
	const (
		pool = "CAAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQC526"
		exec = "CABAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAFNSZ"
		usdc = "CABQGAYDAMBQGAYDAMBQGAYDAMBQGAYDAMBQGAYDAMBQGAYDAMBQGCK3"
	)
	cases := map[string]string{
		// No origin tag: read against the pool, the contract called.
		"HostError: Error(Contract, #18)": "CollateralPaused",
		"HostError: Error(Contract, #29)": "NotProfitable",
		"HostError: Error(Contract, #77)": "#77",
		"connection refused":              "",
		// Issue #9: executor #5/#4 are OracleUnavailable/NoRoute, not the
		// pool's Paused/MathOverflow.
		"execute: HostError: Error(Contract, #5) @" + exec:  "executor:OracleUnavailable",
		"execute: HostError: Error(Contract, #4) @" + exec:  "executor:NoRoute",
		"execute: HostError: Error(Contract, #9) @" + exec:  "executor:#9",
		"execute: HostError: Error(Contract, #5) @" + pool:  "Paused",
		"execute: HostError: Error(Contract, #10) @" + usdc: "CABQ…GCK3#10",
	}
	for in, want := range cases {
		if got := ErrorName(in, pool, exec); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestContractError_FromExecutor(t *testing.T) {
	const exec = "CABAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAFNSZ"
	e, ok := ParseError("HostError: Error(Contract, #2) @" + exec)
	if !ok || e.Code != 2 || e.Origin != exec || !e.FromExecutor(exec, ExecInvalidParams) {
		t.Fatalf("%+v %v", e, ok)
	}
	if e, _ := ParseError("HostError: Error(Contract, #2)"); e.FromExecutor(exec, ExecInvalidParams) {
		t.Fatal("unknown origin is not the executor")
	}
}
