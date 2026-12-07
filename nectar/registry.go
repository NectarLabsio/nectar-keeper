package nectar

import (
	"fmt"

	"github.com/stellar/go/keypair"
	"github.com/stellar/go/xdr"

	"github.com/nectarlabsio/nectar-keeper/soroban"
)

// OperatorRegistry error codes (nectar-contracts contracts/operator-registry).
const regErrAlreadyRegistered uint32 = 3

// Registry is an OperatorRegistry client bound to one contract.
type Registry struct {
	RPC        *soroban.Client
	Passphrase string
	HorizonURL string
	ID         string
}

// IsActive reports whether the operator is registered, bonded and not exiting
// or deactivated. NectarPool.execute refuses inactive operators.
func (r *Registry) IsActive(operator string) (bool, error) {
	a, err := soroban.ScvAddress(operator)
	if err != nil {
		return false, err
	}
	sim, err := r.RPC.SimulateRead(r.Passphrase, r.ID, "is_active", a)
	if err != nil {
		return false, fmt.Errorf("is_active: %w", err)
	}
	if sim.Error != "" {
		return false, fmt.Errorf("is_active: %s", sim.Error)
	}
	if len(sim.Results) == 0 {
		return false, fmt.Errorf("is_active: empty result")
	}
	return decodeBool(sim.Results[0].XDR)
}

// Register bonds the operator. bond is in USDC base units and must be at least
// the registry's min_bond; the operator needs that much USDC. Already
// registered is not an error.
func (r *Registry) Register(kp *keypair.Full, name string, bond int64) error {
	a, err := soroban.ScvAddress(kp.Address())
	if err != nil {
		return err
	}
	_, err = r.RPC.InvokeWithRetry(r.HorizonURL, kp, r.Passphrase, r.ID, "register",
		soroban.DefaultRetry(), a, soroban.ScvString(name), soroban.ScvI128(bond))
	if err != nil {
		if code, ok := soroban.ParseContractCode(err.Error()); ok && code == regErrAlreadyRegistered {
			return nil
		}
		return fmt.Errorf("registry register: %w", err)
	}
	return nil
}

func decodeBool(b64 string) (bool, error) {
	var v xdr.ScVal
	if err := xdr.SafeUnmarshalBase64(b64, &v); err != nil {
		return false, err
	}
	b, ok := v.GetB()
	if !ok {
		return false, fmt.Errorf("not a bool")
	}
	return b, nil
}

func decodeScVal(b64 string) (xdr.ScVal, error) {
	var v xdr.ScVal
	err := xdr.SafeUnmarshalBase64(b64, &v)
	return v, err
}
