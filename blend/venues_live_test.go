//go:build live

// Read-only check that the keeper's Blend reader works unchanged on the Blend v2
// forks proposed as extra liquidation venues (nectar-contracts #48, keeper #17):
// Templar Precept and BLNT V3 on mainnet. It loads each pool (config, reserves,
// oracle prices), indexes borrowers from the RPC's retained events, probes their
// positions and computes health factors. Simulations only; nothing is signed.
//
//	go test -tags live ./blend -run LiveVenues -v
package blend

import (
	"os"
	"sort"
	"testing"

	"github.com/nectarlabsio/nectar-keeper/soroban"
)

const mainnetPass = "Public Global Stellar Network ; September 2015"

var venuePools = []struct{ name, addr string }{
	{"blend-v2 fixed", "CAJJZSGMMM3PD7N33TAPHGBUGTB43OC73HVIK2L2G6BNGGGYOSSYBXBD"},
	{"precept earnusdc", "CB3EELUOCAXATRGECNKX4YBOMJ7G3GMDC6C2DFVJ6VLPFO35FHGBBULJ"},
	{"precept dejaaa", "CBH2ITLUBJ7H5A4ZZOWCUJ6LSXSDVN3LAMKVJ3JWIQ6TT5YCYVNA2LDH"},
	{"blnt fixed", "CACSQWCMKG45TUHCQ3LXHOB7YEEJH4W376ZHQPXH2IZ3TE4NJHFZMCY7"},
	{"blnt yieldblent", "CAUTPSQDAJEUV5XEU3EXFVYRGDJLEJGVTFJCFZCSPTDCREAMZ573VF4D"},
}

func TestLiveVenues(t *testing.T) {
	url := os.Getenv("MAINNET_RPC")
	if url == "" {
		url = "https://rpc.lightsail.network"
	}
	rpc := soroban.NewClient(url)
	for _, v := range venuePools {
		t.Run(v.name, func(t *testing.T) {
			ps, err := LoadPool(rpc, mainnetPass, v.addr)
			if err != nil {
				t.Fatalf("LoadPool: %v", err)
			}
			priced := 0
			for _, r := range ps.Reserves {
				if r.OraclePrice > 0 {
					priced++
				}
			}
			t.Logf("status %d, oracle %s (decimals %d), reserves %d (%d priced)", ps.Status, ps.OracleAddr, ps.OracleDecimals, len(ps.Reserves), priced)
			if len(ps.Reserves) == 0 || ps.OracleDecimals == 0 {
				t.Fatalf("pool did not parse: %+v", ps)
			}

			ix := NewBorrowerIndex("")
			exclude := map[string]bool{v.addr: true}
			for a := range ps.Reserves {
				exclude[a] = true
			}
			st, err := ix.Sync(rpc, v.addr, exclude)
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			addrs := ix.ToProbe(v.addr, nil)
			t.Logf("events %d over ledgers %d-%d, candidates %d", st.Events, st.FromLedger, st.ToLedger, len(addrs))
			if len(addrs) > 40 {
				addrs = addrs[:40]
			}
			var hfs []float64
			for _, p := range ProbePositions(rpc, mainnetPass, v.addr, addrs) {
				if p.Err != nil {
					t.Errorf("position %s: %v", p.Address, p.Err)
					continue
				}
				if p.Pos != nil && p.Pos.HasDebt() {
					hfs = append(hfs, CalcHealthFactor(*p.Pos, ps))
				}
			}
			sort.Float64s(hfs)
			if len(hfs) > 5 {
				hfs = hfs[:5]
			}
			t.Logf("debtors probed with health factors (lowest first): %v", hfs)
		})
	}
}
