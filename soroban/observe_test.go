package soroban

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stellar/go/xdr"
)

func TestObserveSeesEveryCall(t *testing.T) {
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": -1, "message": "boom"}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"sequence": 42}})
	}))
	defer srv.Close()

	type obs struct {
		method string
		err    error
	}
	var mu sync.Mutex
	var seen []obs
	c := NewClient(srv.URL)
	c.Observe = func(m string, d time.Duration, err error) {
		if d < 0 {
			t.Errorf("negative duration")
		}
		mu.Lock()
		seen = append(seen, obs{m, err})
		mu.Unlock()
	}
	if l, err := c.LatestLedger(); err != nil || l != 42 {
		t.Fatalf("ledger %d err %v", l, err)
	}
	fail = true
	if _, err := c.LatestLedger(); err == nil {
		t.Fatal("expected error")
	}
	if len(seen) != 2 || seen[0].method != "getLatestLedger" || seen[0].err != nil || seen[1].err == nil {
		t.Fatalf("observations %+v", seen)
	}
}

func TestObserveHorizonError(t *testing.T) {
	var gotErr error
	var gotMethod string
	c := NewClient("http://127.0.0.1:1")
	c.Observe = func(m string, _ time.Duration, err error) { gotMethod, gotErr = m, err }
	if _, err := c.GetAccount("http://127.0.0.1:1", "GABC"); err == nil {
		t.Fatal("expected a connection error")
	}
	if gotMethod != "horizon_account" || gotErr == nil {
		t.Fatalf("observer saw %q %v", gotMethod, gotErr)
	}
}

func TestFeeCharged(t *testing.T) {
	r := xdr.TransactionResult{FeeCharged: 123456, Result: xdr.TransactionResultResult{Code: xdr.TransactionResultCodeTxSuccess, Results: &[]xdr.OperationResult{}}}
	b64, err := xdr.MarshalBase64(r)
	if err != nil {
		t.Fatal(err)
	}
	if fee, ok := FeeCharged(b64); !ok || fee != 123456 {
		t.Fatalf("fee %d ok %v", fee, ok)
	}
	if _, ok := FeeCharged(""); ok {
		t.Fatal("empty must not decode")
	}
	if _, ok := FeeCharged("not-xdr"); ok {
		t.Fatal("garbage must not decode")
	}
}
