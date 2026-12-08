package soroban

import (
	"regexp"
	"strconv"

	"github.com/stellar/go/strkey"
	"github.com/stellar/go/xdr"
)

var (
	// Canonical Soroban contract-error rendering, e.g. "Error(Contract, #4)".
	contractCodeRe = regexp.MustCompile(`Error\(Contract,\s*#(\d+)\)`)
	// Fallback: a bare "#N" code token when the canonical form is absent.
	looseCodeRe = regexp.MustCompile(`#(\d+)\b`)
)

// ParseContractCode extracts the numeric contract error code from a Soroban
// error message (simulate/invoke). It prefers the canonical
// "Error(Contract, #N)" form and falls back to a bare "#N" token, returning
// (code, true) on success. Callers match on the integer code against named
// constants rather than substring-scanning free text — which is both robust
// against incidental matches (a "#42" id, a base64 result blob) and far harder
// for an adversarial RPC to spoof than a variant-name substring.
func ParseContractCode(msg string) (uint32, bool) {
	if m := contractCodeRe.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.ParseUint(m[1], 10, 32); err == nil {
			return uint32(n), true
		}
	}
	if m := looseCodeRe.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.ParseUint(m[1], 10, 32); err == nil {
			return uint32(n), true
		}
	}
	return 0, false
}

// originRe matches the " @C…" origin tag SimulateResult.ErrorWithOrigin
// appends to a simulation error.
var originRe = regexp.MustCompile(`@(C[A-Z2-7]{55})\b`)

// ErrorOrigin returns the contract that raised the first error in a failed
// simulation, read from its base64 DiagnosticEvent XDRs: the first event whose
// first topic is the symbol "error" and which carries a contract id. Contract
// error codes overlap between contracts (the executor's #5 OracleUnavailable
// vs the pool's #5 Paused), and a cross-contract failure propagates the
// callee's code unchanged, so the code alone does not say whose error it is.
// Returns "" when no event names an origin or the events are unreadable.
func ErrorOrigin(events []string) string {
	for _, raw := range events {
		var ev xdr.DiagnosticEvent
		if err := xdr.SafeUnmarshalBase64(raw, &ev); err != nil {
			continue
		}
		ce := ev.Event
		if ce.ContractId == nil || ce.Body.V0 == nil || len(ce.Body.V0.Topics) == 0 {
			continue
		}
		if sym, ok := ce.Body.V0.Topics[0].GetSym(); !ok || string(sym) != "error" {
			continue
		}
		id, err := strkey.Encode(strkey.VersionByteContract, ce.ContractId[:])
		if err != nil {
			continue
		}
		return id
	}
	return ""
}

// ErrorWithOrigin renders the simulation error with the originating contract
// appended as " @C…" when the diagnostic events name one, mirroring the app.
// Returns "" when the simulation did not fail.
func (s *SimulateResult) ErrorWithOrigin() string {
	if s == nil || s.Error == "" {
		return ""
	}
	if o := ErrorOrigin(s.Events); o != "" {
		return s.Error + " @" + o
	}
	return s.Error
}

// ParseErrorOrigin returns the contract named by an " @C…" origin tag in an
// error message (see ErrorWithOrigin), or "" when there is none.
func ParseErrorOrigin(msg string) string {
	if m := originRe.FindStringSubmatch(msg); m != nil {
		return m[1]
	}
	return ""
}
