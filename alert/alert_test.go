package alert

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type capture struct {
	mu   sync.Mutex
	msgs []Message
}

func (c *capture) send(_ context.Context, m Message) error {
	c.mu.Lock()
	c.msgs = append(c.msgs, m)
	c.mu.Unlock()
	return nil
}

func (c *capture) keys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, m := range c.msgs {
		out = append(out, string(m.Severity)+":"+m.Key)
	}
	return out
}

var t0 = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

func healthy(now time.Time) Snapshot {
	return Snapshot{Now: now, Started: t0, LastSuccess: now, XLMBalance: 100, XLMKnown: true}
}

func newTest(c *capture) *Alerter {
	return New(Config{
		Keeper: "k1", Cooldown: 10 * time.Minute, MaxPerHour: 100,
		StaleAfter: 5 * time.Minute, MinXLM: 20, ExecFailures: 3, RPCFailures: 5,
		NotifyOnResolved: true,
	}, c.send)
}

func TestHealthySendsNothing(t *testing.T) {
	c := &capture{}
	a := newTest(c)
	if got := a.Evaluate(context.Background(), healthy(t0)); len(got) != 0 {
		t.Fatalf("healthy snapshot alerted: %+v", got)
	}
}

func TestEachRuleFires(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Snapshot)
		key  string
		sev  Severity
	}{
		{"stale", func(s *Snapshot) { s.LastSuccess = s.Now.Add(-6 * time.Minute) }, "stale_cycle", Critical},
		{"stale since start", func(s *Snapshot) { s.LastSuccess = time.Time{}; s.Started = s.Now.Add(-10 * time.Minute) }, "stale_cycle", Critical},
		{"low xlm", func(s *Snapshot) { s.XLMBalance = 5 }, "low_xlm", Warning},
		{"exec failures", func(s *Snapshot) { s.ConsecutiveExecFailures = 3; s.LastExecError = "NotProfitable" }, "execute_failures", Critical},
		{"paused", func(s *Snapshot) { s.PoolPaused = true }, "pool_paused", Warning},
		{"breaker", func(s *Snapshot) { s.BreakerTripped = []string{"CXLM"} }, "breaker:CXLM", Warning},
		{"rpc down", func(s *Snapshot) { s.ConsecutiveRPCFailures = 5; s.LastRPCError = "timeout" }, "rpc_down", Critical},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &capture{}
			a := newTest(c)
			s := healthy(t0.Add(time.Hour))
			tc.mod(&s)
			got := a.Evaluate(context.Background(), s)
			if len(got) != 1 || got[0].Key != tc.key || got[0].Severity != tc.sev {
				t.Fatalf("got %+v, want one %s %s", got, tc.sev, tc.key)
			}
			if got[0].Keeper != "k1" || got[0].Summary == "" {
				t.Fatalf("message missing fields: %+v", got[0])
			}
		})
	}
}

func TestThresholdsNotReached(t *testing.T) {
	c := &capture{}
	a := newTest(c)
	s := healthy(t0.Add(time.Hour))
	s.ConsecutiveExecFailures = 2
	s.ConsecutiveRPCFailures = 4
	s.LastSuccess = s.Now.Add(-4 * time.Minute)
	s.XLMKnown = false
	s.XLMBalance = 0 // unknown balance must not alert
	if got := a.Evaluate(context.Background(), s); len(got) != 0 {
		t.Fatalf("below-threshold snapshot alerted: %+v", got)
	}
}

func TestCooldownAndResolve(t *testing.T) {
	c := &capture{}
	a := newTest(c)
	s := healthy(t0.Add(time.Hour))
	s.PoolPaused = true
	ctx := context.Background()

	a.Evaluate(ctx, s) // fires
	for i := 1; i <= 9; i++ {
		s.Now = s.Now.Add(time.Minute)
		s.LastSuccess = s.Now
		a.Evaluate(ctx, s) // inside cooldown: silent
	}
	s.Now = s.Now.Add(time.Minute) // 10 min after the first send
	s.LastSuccess = s.Now
	a.Evaluate(ctx, s) // re-notify
	s.PoolPaused = false
	s.Now = s.Now.Add(time.Minute)
	s.LastSuccess = s.Now
	a.Evaluate(ctx, s) // resolved
	a.Evaluate(ctx, s) // nothing more

	want := []string{"warning:pool_paused", "warning:pool_paused", "resolved:pool_paused"}
	if got := c.keys(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
	if len(a.Active()) != 0 {
		t.Fatalf("still active: %v", a.Active())
	}
}

func TestGlobalCap(t *testing.T) {
	c := &capture{}
	a := New(Config{Cooldown: time.Second, MaxPerHour: 3, RPCFailures: 1}, c.send)
	s := Snapshot{Now: t0, ConsecutiveRPCFailures: 1}
	for i := 0; i < 10; i++ {
		s.Now = s.Now.Add(time.Minute)
		a.Evaluate(context.Background(), s)
	}
	if n := len(c.keys()); n != 3 {
		t.Fatalf("cap allowed %d messages, want 3", n)
	}
	if sent, dropped := a.Stats(); sent != 3 || dropped != 7 {
		t.Fatalf("stats sent=%d dropped=%d", sent, dropped)
	}
	// After the hour rolls over, sending resumes.
	s.Now = s.Now.Add(time.Hour)
	a.Evaluate(context.Background(), s)
	if n := len(c.keys()); n != 4 {
		t.Fatalf("cap did not roll over: %d", n)
	}
}

func TestResolvedOnlyForAnnounced(t *testing.T) {
	c := &capture{}
	a := New(Config{Cooldown: time.Hour, MaxPerHour: 1, RPCFailures: 1, NotifyOnResolved: true}, c.send)
	ctx := context.Background()
	s := Snapshot{Now: t0, ConsecutiveRPCFailures: 1, PoolPaused: true}
	a.Evaluate(ctx, s) // only one of the two fits the cap
	s.ConsecutiveRPCFailures, s.PoolPaused = 0, false
	s.Now = s.Now.Add(2 * time.Hour)
	a.Evaluate(ctx, s)
	got := c.keys()
	if len(got) != 2 || !strings.HasPrefix(got[1], "resolved:") {
		t.Fatalf("got %v", got)
	}
}

func TestWebhookPayload(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content-type %q", r.Header.Get("Content-Type"))
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	a := New(Config{WebhookURL: srv.URL, TelegramChatID: "-100", Keeper: "kx", RPCFailures: 1}, nil)
	if !a.Enabled() {
		t.Fatal("webhook alerter should be enabled")
	}
	a.Evaluate(context.Background(), Snapshot{Now: t0, ConsecutiveRPCFailures: 1})
	for _, k := range []string{"text", "content", "alert", "severity", "summary", "keeper", "ts", "chat_id"} {
		if _, ok := body[k]; !ok {
			t.Fatalf("payload missing %q: %v", k, body)
		}
	}
	if !strings.Contains(body["text"].(string), "[CRITICAL] nectar-keeper kx: RPC down") {
		t.Fatalf("text %q", body["text"])
	}
}

func TestWebhookErrorReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	var gotErr error
	a := New(Config{WebhookURL: srv.URL, RPCFailures: 1, OnSendError: func(_ Message, err error) { gotErr = err }}, nil)
	a.Evaluate(context.Background(), Snapshot{Now: t0, ConsecutiveRPCFailures: 1})
	if gotErr == nil || !strings.Contains(gotErr.Error(), "400") {
		t.Fatalf("expected a 400 error, got %v", gotErr)
	}
}

func TestDisabledWithoutURL(t *testing.T) {
	a := New(Config{RPCFailures: 1}, nil)
	if a.Enabled() {
		t.Fatal("no URL should mean disabled")
	}
	got := a.Evaluate(context.Background(), Snapshot{Now: t0, ConsecutiveRPCFailures: 1})
	if len(got) != 1 || len(a.Active()) != 1 {
		t.Fatalf("rules must still evaluate: %v %v", got, a.Active())
	}
}

func TestConcurrentEvaluate(t *testing.T) {
	c := &capture{}
	a := New(Config{Cooldown: time.Minute, MaxPerHour: 1000, RPCFailures: 1}, func(ctx context.Context, m Message) error {
		if m.Key == "" {
			return errors.New("empty")
		}
		return c.send(ctx, m)
	})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				a.Evaluate(context.Background(), Snapshot{Now: t0.Add(time.Duration(i*50+j) * time.Second), ConsecutiveRPCFailures: j % 2})
				_ = a.Active()
			}
		}(i)
	}
	wg.Wait()
}
