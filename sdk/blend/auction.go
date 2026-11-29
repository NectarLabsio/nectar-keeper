package blend

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/stellar/go/xdr"

	"github.com/nectarlabsio/nectar-keeper/sdk/soroban"
)

// AuctionType matches Blend v2's on-chain enum for auction storage.
// The mapping to RequestType (used by submit() to fill) is:
//
//	UserLiquidation (0) → RequestType 6 (FillUserLiquidationAuction)
//	BadDebtAuction  (1) → RequestType 7 (FillBadDebtAuction)
//	InterestAuction (2) → RequestType 8 (FillInterestAuction)
type AuctionType uint64

const (
	AuctionUserLiquidation AuctionType = 0
	AuctionBadDebt         AuctionType = 1
	AuctionInterest        AuctionType = 2
)

// AllAuctionTypes is the canonical scan order for DetectAuctions.
var AllAuctionTypes = []AuctionType{
	AuctionUserLiquidation,
	AuctionBadDebt,
	AuctionInterest,
}

// requestTypeFor returns the Blend submit() request_type that fills the given
// auction kind. Blend's Request.request_type is u32 on-chain.
func (t AuctionType) requestType() uint32 {
	switch t {
	case AuctionUserLiquidation:
		return 6
	case AuctionBadDebt:
		return 7
	case AuctionInterest:
		return 8
	default:
		return 6
	}
}

// String pretty-prints the auction kind for log lines.
func (t AuctionType) String() string {
	switch t {
	case AuctionUserLiquidation:
		return "user_liquidation"
	case AuctionBadDebt:
		return "bad_debt"
	case AuctionInterest:
		return "interest"
	default:
		return fmt.Sprintf("unknown(%d)", uint64(t))
	}
}

type Auction struct {
	User       string
	Type       AuctionType
	StartBlock int64
	Lot        map[string]*big.Int
	Bid        map[string]*big.Int
}

var ErrAlreadyFilled = errors.New("auction already filled by another keeper")

// NOTE: CreateAuction and the standalone fill entry points (FillAuction /
// FillUserLiquidationAuction / FillBadDebtAuction / FillInterestAuction /
// FillByType) were DELETED as wrong-as-implemented against Blend v2
// (verified from blend-contracts-v2 @ ba22b48 — see the reference keeper's
// docs/FACTS.md):
//   - CreateAuction called `new_liquidation_auction`, which does not exist in
//     v2 (the entry point is `new_auction(auction_type, user, bid, lot,
//     percent)` with percent a whole number 1..=100 chosen to land the
//     post-liquidation health factor in [1.03, 1.15] — a fixed percent
//     reverts on most positions).
//   - The fills submitted `amount: i128(0)`, but for request types 6/7/8 the
//     amount is a fill PERCENT 1..=100 and 0 panics BadRequest.
//   - A bare fill is unsafe even when encoded correctly: user-liquidation and
//     bad-debt fills move NO tokens — the filler assumes dToken debt — so the
//     fill must atomically repay (and unwind) in ONE health-checked submit;
//     an interest fill requires pre-held, pre-approved backstop LP tokens.
// The verified implementations live in the reference keeper
// (github.com/Nectar-Network/nectar, keeper/blend): FillAndUnwind for user
// liquidations, FillBadDebtAndRepay / FillBadDebtFree for bad debt; interest
// auctions are detection-only (deferred). This SDK currently provides auction
// DETECTION and valuation; a safe fill API will be ported, not improvised.

// GetAuctionByType fetches an auction of the given kind for the user/address.
// Returns (nil, nil) when no such auction exists (clean miss).
func GetAuctionByType(rpc *soroban.Client, passphrase, poolAddr, user string, kind AuctionType) (*Auction, error) {
	userVal, err := soroban.ScvAddress(user)
	if err != nil {
		return nil, err
	}
	auctType := soroban.ScvU64(uint64(kind))

	sim, err := rpc.SimulateRead(passphrase, poolAddr, "get_auction", auctType, userVal)
	if err != nil {
		return nil, err
	}
	if sim.Error != "" {
		if isNotFound(sim.Error) {
			return nil, nil
		}
		return nil, fmt.Errorf("get_auction: %s", sim.Error)
	}
	if len(sim.Results) == 0 {
		return nil, nil
	}
	var val xdr.ScVal
	if err := xdr.SafeUnmarshalBase64(sim.Results[0].XDR, &val); err != nil {
		return nil, err
	}
	a := parseAuction(val, user)
	a.Type = kind
	return a, nil
}

// GetAuction is the legacy single-type lookup, kept for backward compat. It
// only checks for user-liquidation auctions; new code should prefer
// GetAuctionByType or DetectAuctions.
func GetAuction(rpc *soroban.Client, passphrase, poolAddr, user string) (*Auction, error) {
	return GetAuctionByType(rpc, passphrase, poolAddr, user, AuctionUserLiquidation)
}

// DetectAuctions scans all three auction kinds for the given address and
// returns whichever (if any) currently exist. RPC errors on any single kind
// are wrapped and returned, but a clean "not found" on one kind doesn't stop
// the scan.
func DetectAuctions(rpc *soroban.Client, passphrase, poolAddr, user string) ([]*Auction, error) {
	out := make([]*Auction, 0, 3)
	for _, kind := range AllAuctionTypes {
		a, err := GetAuctionByType(rpc, passphrase, poolAddr, user, kind)
		if err != nil {
			return out, fmt.Errorf("detect %s: %w", kind, err)
		}
		if a != nil {
			out = append(out, a)
		}
	}
	return out, nil
}

// AuctionPhase describes which scaling phase a Blend Dutch auction is in.
type AuctionPhase int

const (
	PhaseLotScaling AuctionPhase = iota // 0–200: lot grows 0→100 %, bid stays 100 %
	PhaseBidScaling                     // 200–400: lot stays 100 %, bid shrinks 100→0 %
	PhaseExpired                        // > 400: lot 100 %, bid 0 %
)

// PhaseAt reports the auction phase and the scaled lot/bid percentages.
// Block boundaries are inclusive on the lower side (elapsed=200 → phase 2 at
// the boundary, with lotPct=1.0 and bidPct=1.0).
func PhaseAt(elapsed int64) (AuctionPhase, float64, float64) {
	if elapsed < 0 {
		elapsed = 0
	}
	switch {
	case elapsed <= 200:
		return PhaseLotScaling, float64(elapsed) / 200.0, 1.0
	case elapsed <= 400:
		return PhaseBidScaling, 1.0, float64(400-elapsed) / 200.0
	default:
		return PhaseExpired, 1.0, 0.0
	}
}

// Profitability computes lot_value/bid_cost for a Blend Dutch auction at
// currentBlock. The auction follows Blend v2's two-phase Dutch model: the
// "fair price" point is at elapsed=200 where both legs are at 100 %. The
// formula shape is shared, but it only prices POOL-RESERVE legs: a bad-debt
// auction's lot and an interest auction's bid are the backstop LP token
// (never a pool reserve), so this reports 0 for those kinds — deliberately
// never a green light for an auction whose LP leg it cannot value.
//
// Pricing: with oracle prices loaded, legs are valued in USD. On a fully
// unpriced pool (no oracle) every asset is valued at parity, i.e. a pure
// amount ratio. If the bid contains an asset that cannot be valued while
// others can, the cost is unknown and Profitability returns 0 — an unknown
// cost is never treated as free money.
func Profitability(auction Auction, pool *PoolState, currentBlock int64) float64 {
	elapsed := currentBlock - auction.StartBlock
	_, lotPct, bidPct := PhaseAt(elapsed)

	var lotVal, bidVal float64
	unpricedBid := false
	for asset, amt := range auction.Lot {
		r, ok := pool.Reserves[asset]
		if !ok || amt == nil {
			continue
		}
		p := effectivePrice(pool, r)
		if p <= 0 {
			continue // unpriced lot asset adds no value — conservative
		}
		f, _ := new(big.Float).SetInt(amt).Float64()
		lotVal += (f / scalar) * lotPct * p
	}
	for asset, amt := range auction.Bid {
		if amt == nil || amt.Sign() <= 0 {
			continue
		}
		r, ok := pool.Reserves[asset]
		p := 0.0
		if ok {
			p = effectivePrice(pool, r)
		}
		if p <= 0 {
			unpricedBid = true
			continue
		}
		f, _ := new(big.Float).SetInt(amt).Float64()
		bidVal += (f / scalar) * bidPct * p
	}
	if unpricedBid {
		return 0
	}
	if bidVal == 0 {
		return math.Inf(1)
	}
	return lotVal / bidVal
}

// BidValueUSD totals the bid leg's USD value at the current scaling. On a
// fully unpriced pool assets are valued at parity (see Profitability).
func BidValueUSD(auction Auction, pool *PoolState, currentBlock int64) float64 {
	elapsed := currentBlock - auction.StartBlock
	_, _, bidPct := PhaseAt(elapsed)
	var v float64
	for asset, amt := range auction.Bid {
		r, ok := pool.Reserves[asset]
		if !ok || amt == nil {
			continue
		}
		p := effectivePrice(pool, r)
		if p <= 0 {
			continue
		}
		f, _ := new(big.Float).SetInt(amt).Float64()
		v += (f / scalar) * bidPct * p
	}
	return v
}

func parseAuction(val xdr.ScVal, user string) *Auction {
	a := &Auction{User: user, Lot: make(map[string]*big.Int), Bid: make(map[string]*big.Int)}
	if val.Type != xdr.ScValTypeScvMap || val.Map == nil || *val.Map == nil {
		return a
	}
	for _, entry := range **val.Map {
		switch scSymbol(entry.Key) {
		case "block":
			if entry.Val.Type == xdr.ScValTypeScvU32 && entry.Val.U32 != nil {
				a.StartBlock = int64(*entry.Val.U32)
			}
		case "lot":
			a.Lot = parseAssetMap(entry.Val)
		case "bid":
			a.Bid = parseAssetMap(entry.Val)
		}
	}
	return a
}

func parseAssetMap(val xdr.ScVal) map[string]*big.Int {
	m := make(map[string]*big.Int)
	if val.Type != xdr.ScValTypeScvMap || val.Map == nil || *val.Map == nil {
		return m
	}
	for _, e := range **val.Map {
		if e.Key.Type != xdr.ScValTypeScvAddress || e.Key.Address == nil {
			continue
		}
		asset, err := soroban.ParseAddress(*e.Key.Address)
		if err != nil {
			continue
		}
		if amt := scI128(e.Val); amt != nil {
			m[asset] = amt
		}
	}
	return m
}

// Blend pool contract error codes. Matched on the parsed Error(Contract, #N)
// integer code rather than a loose substring, so a "#42" id or a base64 result
// blob can't accidentally match and an adversarial RPC message is far harder to
// spoof. The variant-name checks remain only as a fallback for RPCs that surface
// the name when no numeric code is present. (Codes inferred from Blend v2's
// PoolError ordering; the structural matching itself is the fix.)
const (
	blendErrAuctionNotFound uint32 = 4 // auction absent: never created, or already filled/consumed
	blendErrAuctionExists   uint32 = 5 // creating an auction that already exists
)

func isNotFound(s string) bool {
	if code, ok := soroban.ParseContractCode(s); ok {
		return code == blendErrAuctionNotFound
	}
	return contains(s, "AuctionNotFound") || contains(s, "NotFound")
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
