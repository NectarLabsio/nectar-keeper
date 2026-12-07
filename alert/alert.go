// Package alert is the keeper's built-in alerter: a handful of rules evaluated
// against a health snapshot, sent as one JSON POST to a webhook.
//
// The payload carries the message under "text" (Slack, Mattermost, Telegram
// sendMessage), "content" (Discord) and structured fields for generic
// receivers, so one URL works with any of them. Telegram also needs a chat id
// (Config.TelegramChatID).
//
// Rate limiting is two-level: each alert re-notifies at most once per
// Cooldown while it keeps firing (and sends one "resolved" when it clears), and
// the whole alerter sends at most MaxPerHour messages, so a flapping RPC cannot
// flood a channel.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Severity of an alert.
type Severity string

const (
	Critical Severity = "critical"
	Warning  Severity = "warning"
	Resolved Severity = "resolved"
)

// Config tunes the rules and the delivery.
type Config struct {
	WebhookURL     string
	TelegramChatID string
	Keeper         string // instance name, prefixed to every message

	Cooldown   time.Duration // re-notify interval for an alert that stays firing
	MaxPerHour int           // global cap on messages per rolling hour

	StaleAfter       time.Duration // no successful cycle for this long → alert
	MinXLM           float64       // operator XLM below this → alert (0 disables)
	ExecFailures     int           // consecutive failed executes → alert
	RPCFailures      int           // consecutive failed RPC calls → alert
	NotifyOnResolved bool

	// OnSendError, when set, is told about failed deliveries (for logging).
	OnSendError func(m Message, err error)
}

// Snapshot is the keeper state the rules look at.
type Snapshot struct {
	Now         time.Time
	Started     time.Time // process start: staleness baseline before the first success
	LastSuccess time.Time // last successful cycle (zero = none yet)

	XLMBalance float64 // whole XLM
	XLMKnown   bool    // false until a balance read succeeds

	ConsecutiveExecFailures int
	LastExecError           string

	PoolPaused     bool
	BreakerTripped []string // collateral addresses whose breaker is tripped

	ConsecutiveRPCFailures int
	LastRPCError           string
}

// Message is one notification.
type Message struct {
	Key      string    `json:"alert"`
	Severity Severity  `json:"severity"`
	Summary  string    `json:"summary"`
	Keeper   string    `json:"keeper,omitempty"`
	Time     time.Time `json:"ts"`
}

// Sender delivers a message. The default posts JSON to Config.WebhookURL.
type Sender func(ctx context.Context, m Message) error

type ruleState struct {
	firing   bool
	lastSent time.Time
	summary  string
	severity Severity
}

// Alerter evaluates rules and sends notifications. Safe for concurrent use.
type Alerter struct {
	cfg  Config
	send Sender

	mu     sync.Mutex
	state  map[string]*ruleState
	sentAt []time.Time // send times within the last hour (global cap)
	sent   int
	drops  int
}

// New returns an Alerter. With an empty WebhookURL and no custom sender it
// still evaluates (Active() reports which alerts fire) but sends nothing.
func New(cfg Config, send Sender) *Alerter {
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 30 * time.Minute
	}
	if cfg.MaxPerHour <= 0 {
		cfg.MaxPerHour = 20
	}
	if cfg.ExecFailures <= 0 {
		cfg.ExecFailures = 3
	}
	if cfg.RPCFailures <= 0 {
		cfg.RPCFailures = 5
	}
	a := &Alerter{cfg: cfg, send: send, state: map[string]*ruleState{}}
	if a.send == nil && cfg.WebhookURL != "" {
		a.send = WebhookSender(cfg.WebhookURL, cfg.TelegramChatID, &http.Client{Timeout: 10 * time.Second})
	}
	return a
}

type finding struct {
	key      string
	severity Severity
	summary  string
}

// rules returns every alert that should be firing for the snapshot.
func (a *Alerter) rules(s Snapshot) []finding {
	var out []finding
	if a.cfg.StaleAfter > 0 {
		base := s.LastSuccess
		if base.IsZero() {
			base = s.Started
		}
		if !base.IsZero() {
			if age := s.Now.Sub(base); age > a.cfg.StaleAfter {
				what := "no successful cycle"
				if s.LastSuccess.IsZero() {
					what = "no successful cycle since start"
				}
				out = append(out, finding{"stale_cycle", Critical,
					fmt.Sprintf("%s for %s (threshold %s)", what, age.Round(time.Second), a.cfg.StaleAfter)})
			}
		}
	}
	if a.cfg.MinXLM > 0 && s.XLMKnown && s.XLMBalance < a.cfg.MinXLM {
		out = append(out, finding{"low_xlm", Warning,
			fmt.Sprintf("operator XLM balance %.2f below %.2f: fees will start failing", s.XLMBalance, a.cfg.MinXLM)})
	}
	if s.ConsecutiveExecFailures >= a.cfg.ExecFailures {
		msg := fmt.Sprintf("%d consecutive execute failures", s.ConsecutiveExecFailures)
		if s.LastExecError != "" {
			msg += ": " + truncate(s.LastExecError, 200)
		}
		out = append(out, finding{"execute_failures", Critical, msg})
	}
	if s.PoolPaused {
		out = append(out, finding{"pool_paused", Warning, "NectarPool is paused by the guardian: no executions"})
	}
	for _, c := range s.BreakerTripped {
		out = append(out, finding{"breaker:" + c, Warning,
			fmt.Sprintf("circuit breaker tripped for collateral %s: executions refused (CollateralPaused)", c)})
	}
	if s.ConsecutiveRPCFailures >= a.cfg.RPCFailures {
		msg := fmt.Sprintf("RPC down: %d consecutive failed calls", s.ConsecutiveRPCFailures)
		if s.LastRPCError != "" {
			msg += ": " + truncate(s.LastRPCError, 200)
		}
		out = append(out, finding{"rpc_down", Critical, msg})
	}
	return out
}

// Evaluate applies the rules to the snapshot and sends what the rate limits
// allow. It returns the messages it sent (or attempted).
func (a *Alerter) Evaluate(ctx context.Context, s Snapshot) []Message {
	if s.Now.IsZero() {
		s.Now = time.Now()
	}
	found := a.rules(s)

	a.mu.Lock()
	var toSend []Message
	firingNow := map[string]bool{}
	for _, f := range found {
		firingNow[f.key] = true
		st := a.state[f.key]
		if st == nil {
			st = &ruleState{}
			a.state[f.key] = st
		}
		due := !st.firing || s.Now.Sub(st.lastSent) >= a.cfg.Cooldown
		st.firing, st.summary, st.severity = true, f.summary, f.severity
		if due && a.allowLocked(s.Now) {
			st.lastSent = s.Now
			toSend = append(toSend, Message{Key: f.key, Severity: f.severity, Summary: f.summary, Keeper: a.cfg.Keeper, Time: s.Now})
		}
	}
	keys := make([]string, 0, len(a.state))
	for k := range a.state {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		st := a.state[k]
		if !st.firing || firingNow[k] {
			continue
		}
		st.firing = false
		// Only announce recovery for alerts that were actually announced.
		if a.cfg.NotifyOnResolved && !st.lastSent.IsZero() && a.allowLocked(s.Now) {
			toSend = append(toSend, Message{Key: k, Severity: Resolved, Summary: "resolved: " + st.summary, Keeper: a.cfg.Keeper, Time: s.Now})
		}
		st.lastSent = time.Time{}
	}
	send := a.send
	a.mu.Unlock()

	if send != nil {
		for _, m := range toSend {
			if err := send(ctx, m); err != nil && a.cfg.OnSendError != nil {
				a.cfg.OnSendError(m, err)
			}
		}
	}
	return toSend
}

// allowLocked applies the global per-hour cap. Caller holds a.mu.
func (a *Alerter) allowLocked(now time.Time) bool {
	cut := now.Add(-time.Hour)
	i := 0
	for i < len(a.sentAt) && !a.sentAt[i].After(cut) {
		i++
	}
	a.sentAt = a.sentAt[i:]
	if len(a.sentAt) >= a.cfg.MaxPerHour {
		a.drops++
		return false
	}
	a.sentAt = append(a.sentAt, now)
	a.sent++
	return true
}

// Active returns the keys of alerts currently firing, sorted.
func (a *Alerter) Active() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for k, st := range a.state {
		if st.firing {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Stats returns how many messages were sent and how many the global cap
// dropped.
func (a *Alerter) Stats() (sent, dropped int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sent, a.drops
}

// Enabled reports whether messages are delivered anywhere.
func (a *Alerter) Enabled() bool { return a.send != nil }

// Text renders a message as one line for chat receivers.
func (m Message) Text() string {
	icon := map[Severity]string{Critical: "[CRITICAL]", Warning: "[WARNING]", Resolved: "[RESOLVED]"}[m.Severity]
	who := ""
	if m.Keeper != "" {
		who = " " + m.Keeper + ":"
	}
	return fmt.Sprintf("%s nectar-keeper%s %s", icon, who, m.Summary)
}

// WebhookSender posts {text, content, alert, severity, summary, keeper, ts}
// (plus chat_id when set) to url. Non-2xx responses are errors.
func WebhookSender(url, chatID string, hc *http.Client) Sender {
	return func(ctx context.Context, m Message) error {
		body := map[string]any{
			"text":     m.Text(),
			"content":  m.Text(),
			"alert":    m.Key,
			"severity": m.Severity,
			"summary":  m.Summary,
			"keeper":   m.Keeper,
			"ts":       m.Time.UTC().Format(time.RFC3339),
		}
		if chatID != "" {
			body["chat_id"] = chatID
		}
		b, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("webhook returned %d", resp.StatusCode)
		}
		return nil
	}
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
