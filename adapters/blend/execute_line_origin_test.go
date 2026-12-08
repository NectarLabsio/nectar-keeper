package blend

import (
	"errors"
	"strings"
	"testing"
)

// Issue #9: contract error codes overlap, so a refusal is named after the
// contract the diagnostic events say raised it.
const (
	tPoolC = "CAAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQC526"
	tExecC = "CABAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAEAQCAIBAFNSZ"
)

func originAdapter(t *testing.T, h *lineHarness) *Adapter {
	t.Helper()
	h.line.Executor = tExecC
	h.install(t)
	a := lineAdapter(t)
	a.cfg.Pool.ID = tPoolC
	return a
}

func TestExecuteLine_ExecutorErrorNamedByOrigin(t *testing.T) {
	for code, want := range map[string]string{"#5": "executor:OracleUnavailable", "#4": "executor:NoRoute"} {
		h := newLineHarness()
		h.simErr = errors.New("execute: HostError: Error(Contract, " + code + ") @" + tExecC)
		a := originAdapter(t, h)
		res, _ := a.Execute(nil, mustKPExec(t), mkTask())
		if res.Success || len(h.submits) != 0 || !strings.Contains(res.Note, want) || res.Refusal != want {
			t.Fatalf("%s: note %q refusal %q, want %q", code, res.Note, res.Refusal, want)
		}
		if strings.Contains(res.Note, "Paused") || strings.Contains(res.Note, "MathOverflow") {
			t.Fatalf("%s: executor error shown under a pool name: %q", code, res.Note)
		}
	}
}

func TestExecuteLine_PoolErrorWithOriginKeepsPoolName(t *testing.T) {
	h := newLineHarness()
	h.simErr = errors.New("execute: HostError: Error(Contract, #5) @" + tPoolC)
	a := originAdapter(t, h)
	res, _ := a.Execute(nil, mustKPExec(t), mkTask())
	if res.Refusal != "Paused" {
		t.Fatalf("refusal %q note %q", res.Refusal, res.Note)
	}
}

// The preflight's "go" signal is the executor's InvalidParams (#2); the
// pool's #2 (InvalidAmount) is a refusal.
func TestPreflight_InvalidParamsMustBeExecutors(t *testing.T) {
	h := newLineHarness()
	h.auction = nil
	h.preErr = errors.New("execute: HostError: Error(Contract, #2) @" + tExecC)
	a := originAdapter(t, h)
	if _, _ = a.Execute(nil, mustKPExec(t), mkTask()); len(h.created) != 1 {
		t.Fatalf("executor #2 must pass the preflight: created %d", len(h.created))
	}

	h = newLineHarness()
	h.auction = nil
	h.preErr = errors.New("execute: HostError: Error(Contract, #2) @" + tPoolC)
	a = originAdapter(t, h)
	res, _ := a.Execute(nil, mustKPExec(t), mkTask())
	if len(h.created) != 0 || res.Refusal != "InvalidAmount" {
		t.Fatalf("pool #2 must refuse: created %d refusal %q note %q", len(h.created), res.Refusal, res.Note)
	}
}
