package main

import (
	"os"
	"testing"
)

func TestEnvOr_Fallback(t *testing.T) {
	os.Unsetenv("TEST_VAR_MISSING")
	got := envOr("TEST_VAR_MISSING", "default")
	if got != "default" {
		t.Fatalf("expected 'default', got %q", got)
	}
}

func TestEnvOr_Set(t *testing.T) {
	os.Setenv("TEST_VAR_SET", "hello")
	defer os.Unsetenv("TEST_VAR_SET")
	got := envOr("TEST_VAR_SET", "default")
	if got != "hello" {
		t.Fatalf("expected 'hello', got %q", got)
	}
}

func TestNectarLines_Parsed(t *testing.T) {
	setRequiredEnvs(t)
	t.Setenv("NECTAR_POOL", "CDWWZE7LC77RFBTRAU3DIIAHTOHTC7R47LEGEVO4KMPSXEFBSRUT6XKK")
	t.Setenv("NECTAR_LINES", "1, 7")
	t.Setenv("OPERATOR_BOND", "10000000000")
	cfg := LoadConfig()
	if len(cfg.LineIDs) != 2 || cfg.LineIDs[0] != 1 || cfg.LineIDs[1] != 7 {
		t.Fatalf("lines %v", cfg.LineIDs)
	}
	if cfg.OperatorBond != 10_000_000_000 {
		t.Fatalf("bond %d", cfg.OperatorBond)
	}
}

func TestNectarPool_DefaultsObserveOnly(t *testing.T) {
	setRequiredEnvs(t)
	cfg := LoadConfig()
	if cfg.NectarPool != "" || len(cfg.LineIDs) != 0 || cfg.OperatorBond != 0 {
		t.Fatalf("want observe-only defaults, got pool %q lines %v bond %d", cfg.NectarPool, cfg.LineIDs, cfg.OperatorBond)
	}
}

func TestPollIntervalDefault(t *testing.T) {
	setRequiredEnvs(t)
	os.Unsetenv("POLL_INTERVAL")

	cfg := LoadConfig()
	if cfg.PollInterval != 10 {
		t.Fatalf("expected default 10, got %d", cfg.PollInterval)
	}
}

func TestMinProfitDefault(t *testing.T) {
	setRequiredEnvs(t)
	os.Unsetenv("MIN_PROFIT")

	cfg := LoadConfig()
	if cfg.MinProfit != 1.02 {
		t.Fatalf("expected default 1.02, got %f", cfg.MinProfit)
	}
}

func TestSlippageBpsDefault(t *testing.T) {
	setRequiredEnvs(t)
	os.Unsetenv("SLIPPAGE_BPS")

	cfg := LoadConfig()
	if cfg.SlippageBps != 100 {
		t.Fatalf("expected default 100, got %d", cfg.SlippageBps)
	}
}

func TestSlippageBpsCustom(t *testing.T) {
	setRequiredEnvs(t)
	os.Setenv("SLIPPAGE_BPS", "250")
	defer os.Unsetenv("SLIPPAGE_BPS")

	cfg := LoadConfig()
	if cfg.SlippageBps != 250 {
		t.Fatalf("expected 250, got %d", cfg.SlippageBps)
	}
}

func TestDriftBpsDefault(t *testing.T) {
	setRequiredEnvs(t)
	os.Unsetenv("DEFINDEX_DRIFT_BPS")

	cfg := LoadConfig()
	if cfg.DriftBps != 500 {
		t.Fatalf("expected default 500, got %d", cfg.DriftBps)
	}
}

// setRequiredEnvs sets the minimum env vars so LoadConfig doesn't os.Exit.
func setRequiredEnvs(t *testing.T) {
	t.Helper()
	pairs := map[string]string{
		"KEEPER_SECRET":     "SABC123FAKE",
		"REGISTRY_CONTRACT": "CABC123FAKE",
		"BLEND_POOL":        "CGHI789FAKE",
		"POLL_INTERVAL":     "10",
		"MIN_PROFIT":        "1.02",
	}
	for k, v := range pairs {
		os.Setenv(k, v)
		t.Cleanup(func() { os.Unsetenv(k) })
	}
}

func TestParseBlendPools_MultiWithModes(t *testing.T) {
	const a = "CCEBVDYM32YNYCVNRXQKDFFPISJJCV557CDZEIRBEE4NCV4KHPQ44HGF"
	const b = "CBIELTK6YBZJU5UP2WWQEUCYKLPU6AUNZ2BQ4WWFEIE3USCIHMXQDAMA"
	pools := parseBlendPools(a+":monitor, "+b+":active", "")
	if len(pools) != 2 {
		t.Fatalf("expected 2 pools, got %d", len(pools))
	}
	if pools[0].Addr != a || !pools[0].Monitor {
		t.Errorf("pool 0: got %+v want %s monitor", pools[0], a)
	}
	if pools[1].Addr != b || pools[1].Monitor {
		t.Errorf("pool 1: got %+v want %s active", pools[1], b)
	}
}

func TestParseBlendPools_DefaultModeIsActive(t *testing.T) {
	const a = "CCEBVDYM32YNYCVNRXQKDFFPISJJCV557CDZEIRBEE4NCV4KHPQ44HGF"
	pools := parseBlendPools(a, "")
	if len(pools) != 1 || pools[0].Monitor {
		t.Fatalf("bare address must default to active, got %+v", pools)
	}
}

func TestParseBlendPools_FallbackToLegacySingle(t *testing.T) {
	const a = "CCEBVDYM32YNYCVNRXQKDFFPISJJCV557CDZEIRBEE4NCV4KHPQ44HGF"
	pools := parseBlendPools("", a)
	if len(pools) != 1 || pools[0].Addr != a || pools[0].Monitor {
		t.Fatalf("BLEND_POOL fallback broken: %+v", pools)
	}
}

func TestParseBlendPools_EmptyBoth(t *testing.T) {
	if pools := parseBlendPools("", ""); pools != nil {
		t.Fatalf("expected nil, got %+v", pools)
	}
}

func TestParseBlendPools_DedupesKeepingFirst(t *testing.T) {
	const a = "CCEBVDYM32YNYCVNRXQKDFFPISJJCV557CDZEIRBEE4NCV4KHPQ44HGF"
	pools := parseBlendPools(a+":monitor,"+a+":active", "")
	if len(pools) != 1 || !pools[0].Monitor {
		t.Fatalf("dedupe must keep first entry, got %+v", pools)
	}
}

func TestParseBlendPools_ThirdFieldPoolUsdc(t *testing.T) {
	const pool = "CCEBVDYM32YNYCVNRXQKDFFPISJJCV557CDZEIRBEE4NCV4KHPQ44HGF"
	const poolUsdc = "CAQCFVLOBK5GIULPNZRGATJJMIZL5BSP7X5YJVMGCPTUEPFM4AVSRCJU"
	pools := parseBlendPools(pool+":active:"+poolUsdc, "")
	if len(pools) != 1 {
		t.Fatalf("expected 1 pool, got %d", len(pools))
	}
	if pools[0].PoolUsdc != poolUsdc || pools[0].Monitor {
		t.Fatalf("third field not parsed: %+v", pools[0])
	}
}

func TestAPIPortFallback(t *testing.T) {
	t.Setenv("API_PORT", "")
	t.Setenv("PORT", "")
	if got := apiPort(); got != "8080" {
		t.Fatalf("default: %q", got)
	}
	t.Setenv("PORT", "9000")
	if got := apiPort(); got != "9000" {
		t.Fatalf("PORT fallback: %q", got)
	}
	t.Setenv("API_PORT", "7000")
	if got := apiPort(); got != "7000" {
		t.Fatalf("API_PORT wins: %q", got)
	}
}
