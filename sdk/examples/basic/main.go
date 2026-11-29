// Command basic runs a minimal Nectar keeper against a Blend pool. With the
// current SDK the bundled Blend adapter DETECTS and values liquidations but
// does not execute fills (Execute is a stub — see adapters/blend); use the
// reference keeper for live filling.
//
// Configure via environment (KEEPER_SECRET, REGISTRY_CONTRACT, VAULT_CONTRACT,
// BLEND_POOL, USDC_CONTRACT) then:
//
//	go run ./examples/basic
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"

	sdk "github.com/nectarlabsio/nectar-keeper/sdk"
	"github.com/nectarlabsio/nectar-keeper/sdk/adapters/blend"
)

func main() {
	cfg := sdk.LoadConfig()
	k, err := sdk.NewKeeper(cfg)
	if err != nil {
		log.Fatal(err)
	}

	// nil DEX client: seized collateral is returned only when it is already
	// USDC. See the multi-pool example to enable Soroswap/Phoenix conversion.
	k.AddAdapter(blend.NewAdapter(blend.Config{
		PoolAddr:   cfg.BlendPool,
		MinProfit:  cfg.MinProfit,
		HorizonURL: cfg.HorizonURL,
		Passphrase: cfg.Passphrase,
		UsdcAddr:   cfg.UsdcAddr,
	}, nil))

	// Stop cleanly on Ctrl-C / SIGTERM: the current cycle finishes first so no
	// task is abandoned with vault capital outstanding.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := k.RunContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}
