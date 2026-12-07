//go:build live

// Read-only checks against the v2 testnet deployment (nectar-contracts
// docs/TESTNET.md). Simulations only; nothing is signed or sent. The testnet
// mock oracles must carry fresh prices, or the pool refuses every execution
// with OracleUnavailable first and the test skips.
//
//	go test -tags live ./nectar -run Live -v
package nectar

import (
	"testing"

	"github.com/stellar/go/keypair"

	"github.com/nectarlabsio/nectar-keeper/soroban"
)

const (
	liveRPC      = "https://soroban-testnet.stellar.org:443"
	livePass     = "Test SDF Network ; September 2015"
	livePool     = "CDWWZE7LC77RFBTRAU3DIIAHTOHTC7R47LEGEVO4KMPSXEFBSRUT6XKK"
	liveRegistry = "CB6U4TRNAMODI5NUP2ZMQNIMCA24VC2YT3ROI4ADYERI4QGWIC24U25L"
	liveBlend    = "CCOF7FHC7L7RCB2SAILUA4RINWHRXXKUA4DCWHI74Z43LUW5QXSP4BMC"
)

func TestLiveTestnet(t *testing.T) {
	rpc := soroban.NewClient(liveRPC)
	p := &Pool{RPC: rpc, Passphrase: livePass, ID: livePool}

	l, err := p.Line(1)
	if err != nil {
		t.Fatalf("line: %v", err)
	}
	t.Logf("line %+v headroom %d", *l, l.Headroom())
	if l.Market != liveBlend || l.NotionalCap != 250_000_000_000 || l.PerExecCap != 50_000_000_000 {
		t.Fatalf("unexpected house line %+v", *l)
	}
	paused, err := p.Paused()
	if err != nil {
		t.Fatal(err)
	}
	senior, err := p.I128("total_assets")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("paused %v senior %s", paused, senior)

	// An unregistered operator: the pool's own checks must refuse it
	// (OperatorInactive) before the executor ever runs.
	stranger := keypair.MustRandom().Address()
	reg := &Registry{RPC: rpc, Passphrase: livePass, ID: liveRegistry}
	if active, err := reg.IsActive(stranger); err != nil || active {
		t.Fatalf("stranger active=%v err=%v", active, err)
	}
	params, _ := FillParams{BlendPool: liveBlend, User: stranger, FillPct: 1, Collateral: l.Collateral, Repay: 1, Deadline: 0}.Encode()
	_, err = p.SimulateExecute(1, stranger, 1, params)
	t.Logf("stranger preflight: %v", err)
	if ErrorName(errString(err)) == "OracleUnavailable" {
		t.Skip("testnet oracle prices are stale: the pool refuses executions before checking the operator")
	}
	if ErrorName(errString(err)) != "OperatorInactive" {
		t.Fatalf("want OperatorInactive, got %v", err)
	}

	// The registered testnet operator passes every pool check; the executor
	// then rejects the expired deadline (#2).
	ops, err := operators(rpc)
	if err != nil || len(ops) == 0 {
		t.Fatalf("operators: %v %v", ops, err)
	}
	_, err = p.SimulateExecute(1, ops[0], 1, params)
	t.Logf("operator %s preflight: %v", ops[0], err)
	if code, ok := soroban.ParseContractCode(errString(err)); !ok || code != 2 {
		t.Fatalf("want executor InvalidParams (#2), got %v", err)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func operators(rpc *soroban.Client) ([]string, error) {
	sim, err := rpc.SimulateRead(livePass, liveRegistry, "operators")
	if err != nil {
		return nil, err
	}
	v, err := decodeScVal(sim.Results[0].XDR)
	if err != nil {
		return nil, err
	}
	vec, _ := v.GetVec()
	var out []string
	for _, e := range *vec {
		a, _ := e.GetAddress()
		s, _ := soroban.ParseAddress(a)
		out = append(out, s)
	}
	return out, nil
}
