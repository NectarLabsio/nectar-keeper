package blend

import "testing"

func TestDebtNeeds_ScalesByDRateAndPads(t *testing.T) {
	pool := testPool()
	pool.Reserves[tUSDC].DRate = 1.0500001
	auction := usdcAuction() // 100_000_000 dTokens
	legs, err := debtNeeds(pool, auction)
	if err != nil {
		t.Fatalf("debtNeeds: %v", err)
	}
	if len(legs) != 1 {
		t.Fatalf("legs: %v", legs)
	}
	// Exact product is 105_000_010; float64 representation may push the ceil
	// up one stroop, which is the conservative (over-fund) direction.
	if legs[0].debt < 105_000_010 || legs[0].debt > 105_000_011 {
		t.Fatalf("debt: got %d want 105000010..105000011 (never under)", legs[0].debt)
	}
	if legs[0].need != padBps(legs[0].debt, drawBufferBps) {
		t.Fatalf("need: got %d want %d", legs[0].need, padBps(legs[0].debt, drawBufferBps))
	}
	if legs[0].need <= legs[0].debt {
		t.Fatal("need must strictly exceed debt")
	}
}

func TestPadBps(t *testing.T) {
	cases := []struct {
		v    int64
		bps  int
		want int64
	}{
		{100_000_000, 100, 101_000_000},
		{1, 100, 2}, // rounds up
		{0, 100, 0}, // nothing to pad
		{100_000_000, 0, 100_000_000},
	}
	for _, c := range cases {
		if got := padBps(c.v, c.bps); got != c.want {
			t.Errorf("padBps(%d,%d)=%d want %d", c.v, c.bps, got, c.want)
		}
	}
}
