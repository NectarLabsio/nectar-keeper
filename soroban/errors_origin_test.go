package soroban

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stellar/go/strkey"
	"github.com/stellar/go/xdr"
)

func testContract(b byte) (string, xdr.ContractId) {
	var id xdr.ContractId
	for i := range id {
		id[i] = b
	}
	s, _ := strkey.Encode(strkey.VersionByteContract, id[:])
	return s, id
}

func diagEvent(t *testing.T, id *xdr.ContractId, topic string) string {
	t.Helper()
	sym := xdr.ScSymbol(topic)
	ev := xdr.DiagnosticEvent{Event: xdr.ContractEvent{
		ContractId: id,
		Type:       xdr.ContractEventTypeDiagnostic,
		Body: xdr.ContractEventBody{V0: &xdr.ContractEventV0{
			Topics: []xdr.ScVal{{Type: xdr.ScValTypeScvSymbol, Sym: &sym}},
			Data:   xdr.ScVal{Type: xdr.ScValTypeScvVoid},
		}},
	}}
	s, err := xdr.MarshalBase64(ev)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The first "error" event with a contract id is the origin: the executor
// raises first, then the pool's propagation event follows.
func TestErrorOrigin_FirstErrorEvent(t *testing.T) {
	exec, execID := testContract(1)
	_, poolID := testContract(2)
	events := []string{
		"not-xdr",
		diagEvent(t, &poolID, "fn_call"),
		diagEvent(t, nil, "error"),
		diagEvent(t, &execID, "error"),
		diagEvent(t, &poolID, "error"),
	}
	if got := ErrorOrigin(events); got != exec {
		t.Fatalf("origin %q want executor %q", got, exec)
	}
	if got := ErrorOrigin(nil); got != "" {
		t.Fatalf("no events: %q", got)
	}
}

func TestErrorWithOrigin_RoundTrip(t *testing.T) {
	exec, execID := testContract(1)
	sim := &SimulateResult{Error: "HostError: Error(Contract, #5)", Events: []string{diagEvent(t, &execID, "error")}}
	msg := sim.ErrorWithOrigin()
	if msg != "HostError: Error(Contract, #5) @"+exec {
		t.Fatalf("got %q", msg)
	}
	if ParseErrorOrigin("execute: "+msg) != exec {
		t.Fatal("origin not parsed back")
	}
	if code, ok := ParseContractCode(msg); !ok || code != 5 {
		t.Fatalf("code %d %v", code, ok)
	}
	if (&SimulateResult{Error: "boom"}).ErrorWithOrigin() != "boom" || (&SimulateResult{}).ErrorWithOrigin() != "" {
		t.Fatal("bare error / success mishandled")
	}
	if ParseErrorOrigin("HostError: Error(Contract, #5)") != "" {
		t.Fatal("untagged message has no origin")
	}
}

// An origin tag must not make a deterministic failure look retryable.
func TestIsRetryable_IgnoresOriginTag(t *testing.T) {
	tag := "C" + strings.Repeat("A", 20) + "EOF" + strings.Repeat("A", 32)
	if isRetryable(errFmt("HostError: Error(Contract, #5) @" + tag)) {
		t.Fatal("origin tag spelled eof and was treated as retryable")
	}
}

type errFmt string

func (e errFmt) Error() string { return string(e) }

func TestGetAccount_HTTPStatusAndSequence(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		want       int64
		errHas     string
	}{
		{"ok", `{"sequence":"123456789012"}`, 200, 123456789012, ""},
		{"not found", `{"status":404}`, 404, 0, "not found"},
		{"server error", `upstream down`, 503, 0, "http 503"},
		{"bad sequence", `{"sequence":"abc"}`, 200, 0, "bad sequence"},
		{"missing sequence", `{}`, 200, 0, "bad sequence"},
		{"bad json", `{`, 200, 0, "decode"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/accounts/GABC" {
					t.Errorf("path %q", r.URL.Path)
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			seq, err := NewClient("http://unused").GetAccount(srv.URL+"/", "GABC")
			if c.errHas == "" {
				if err != nil || seq != c.want {
					t.Fatalf("seq %d err %v", seq, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.errHas) || seq != 0 {
				t.Fatalf("seq %d err %v, want error containing %q", seq, err, c.errHas)
			}
		})
	}
}
