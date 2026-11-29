package blend

import (
	"testing"

	"github.com/nectarlabsio/nectar-keeper/sdk/adapters"
	"github.com/nectarlabsio/nectar-keeper/sdk/soroban"
)

func TestAdapter_Name(t *testing.T) {
	a := NewAdapter(Config{}, nil)
	if a.Name() != "blend" {
		t.Fatalf("expected blend, got %s", a.Name())
	}
}

// GetTasks with an empty pool returns no work without touching the network.
func TestAdapter_GetTasks_NoPool(t *testing.T) {
	a := NewAdapter(Config{}, nil)
	tasks, err := a.GetTasks(soroban.NewClient("http://invalid.local"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("expected no tasks, got %d", len(tasks))
	}
}

func TestAdapter_EstimateCapital(t *testing.T) {
	a := NewAdapter(Config{}, nil)
	got, err := a.EstimateCapital(adapters.Task{})
	if err != nil || got != 0 {
		t.Fatalf("expected (0,nil), got (%d,%v)", got, err)
	}
}

func TestPriorityFromHF(t *testing.T) {
	cases := []struct {
		hf   float64
		want int
	}{
		{0.4, 10}, {0.7, 7}, {0.9, 4}, {0.99, 1},
	}
	for _, c := range cases {
		if got := priorityFromHF(c.hf); got != c.want {
			t.Errorf("priorityFromHF(%.2f)=%d want %d", c.hf, got, c.want)
		}
	}
}

// Execute is a stub in this SDK version (see adapter.go): it must never
// error, never draw capital, and must say where the real implementation is.
func TestAdapter_Execute_IsHonestStub(t *testing.T) {
	a := NewAdapter(Config{PoolAddr: "CPOOL"}, nil)
	res, err := a.Execute(nil, nil, adapters.Task{Type: "liquidation", Target: "GUSER"}, nil)
	if err != nil {
		t.Fatalf("stub Execute must not error, got %v", err)
	}
	if res.Success || res.Drew != 0 || res.Proceeds != 0 {
		t.Fatalf("stub Execute must not report action: %+v", res)
	}
	if res.Note == "" {
		t.Fatal("stub Execute must explain itself in Note")
	}
}

// Adapter must satisfy the ProtocolAdapter interface.
var _ adapters.ProtocolAdapter = (*Adapter)(nil)
