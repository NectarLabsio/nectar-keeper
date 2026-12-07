// Package metrics is a small, dependency-free Prometheus text-format registry:
// counters, gauges and histograms, each optionally labelled. It covers what the
// keeper exposes on /metrics without pulling client_golang (and its transitive
// dependency tree) into a static binary that runs with signing keys.
//
// All operations are safe for concurrent use.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type kind string

const (
	kindCounter   kind = "counter"
	kindGauge     kind = "gauge"
	kindHistogram kind = "histogram"
)

// Registry holds metric families in registration order.
type Registry struct {
	mu       sync.Mutex
	families []*family
	names    map[string]bool
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{names: map[string]bool{}} }

type family struct {
	name    string
	help    string
	kind    kind
	labels  []string
	buckets []float64      // histograms only
	fn      func() float64 // func-backed counters/gauges: read at scrape time

	mu     sync.Mutex
	series map[string]*series // key: joined label values
}

type series struct {
	labelValues []string
	value       float64   // counter / gauge
	counts      []uint64  // histogram: per-bucket (non-cumulative)
	sum         float64   // histogram
	count       uint64    // histogram
	bounds      []float64 // histogram (shared with family)
}

func (r *Registry) register(name, help string, k kind, buckets []float64, labels []string) *family {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names[name] {
		panic("metrics: duplicate metric " + name)
	}
	r.names[name] = true
	f := &family{name: name, help: help, kind: k, labels: labels, buckets: buckets, series: map[string]*series{}}
	r.families = append(r.families, f)
	return f
}

func (f *family) get(values []string) *series {
	if len(values) != len(f.labels) {
		panic(fmt.Sprintf("metrics: %s wants %d label values, got %d", f.name, len(f.labels), len(values)))
	}
	key := strings.Join(values, "\xff")
	s, ok := f.series[key]
	if !ok {
		s = &series{labelValues: append([]string(nil), values...)}
		if f.kind == kindHistogram {
			s.bounds = f.buckets
			s.counts = make([]uint64, len(f.buckets))
		}
		f.series[key] = s
	}
	return s
}

// ── Counter ──────────────────────────────────────────────────────────────────

// CounterVec is a counter family with labels.
type CounterVec struct{ f *family }

// Counter is a single unlabelled counter.
type Counter struct{ v *CounterVec }

// NewCounter registers an unlabelled counter.
func (r *Registry) NewCounter(name, help string) *Counter {
	return &Counter{v: r.NewCounterVec(name, help)}
}

// NewCounterVec registers a labelled counter family.
func (r *Registry) NewCounterVec(name, help string, labels ...string) *CounterVec {
	return &CounterVec{f: r.register(name, help, kindCounter, nil, labels)}
}

// Add increases the counter for the given label values. Negative deltas are
// ignored: counters only go up.
func (c *CounterVec) Add(delta float64, labelValues ...string) {
	if delta < 0 || math.IsNaN(delta) {
		return
	}
	c.f.mu.Lock()
	c.f.get(labelValues).value += delta
	c.f.mu.Unlock()
}

// Inc adds one.
func (c *CounterVec) Inc(labelValues ...string) { c.Add(1, labelValues...) }

// Value returns the current value for the label values (0 if never touched).
func (c *CounterVec) Value(labelValues ...string) float64 {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	return c.f.get(labelValues).value
}

func (c *Counter) Add(delta float64) { c.v.Add(delta) }
func (c *Counter) Inc()              { c.v.Add(1) }
func (c *Counter) Value() float64    { return c.v.Value() }

// NewCounterFunc registers an unlabelled counter whose value is read from fn
// at scrape time (for counters kept elsewhere, e.g. in atomics).
func (r *Registry) NewCounterFunc(name, help string, fn func() float64) {
	r.register(name, help, kindCounter, nil, nil).fn = fn
}

// NewGaugeFunc registers an unlabelled gauge whose value is read from fn at
// scrape time.
func (r *Registry) NewGaugeFunc(name, help string, fn func() float64) {
	r.register(name, help, kindGauge, nil, nil).fn = fn
}

// ── Gauge ────────────────────────────────────────────────────────────────────

// GaugeVec is a gauge family with labels.
type GaugeVec struct{ f *family }

// Gauge is a single unlabelled gauge.
type Gauge struct{ v *GaugeVec }

// NewGauge registers an unlabelled gauge.
func (r *Registry) NewGauge(name, help string) *Gauge {
	return &Gauge{v: r.NewGaugeVec(name, help)}
}

// NewGaugeVec registers a labelled gauge family.
func (r *Registry) NewGaugeVec(name, help string, labels ...string) *GaugeVec {
	return &GaugeVec{f: r.register(name, help, kindGauge, nil, labels)}
}

func (g *GaugeVec) Set(v float64, labelValues ...string) {
	g.f.mu.Lock()
	g.f.get(labelValues).value = v
	g.f.mu.Unlock()
}

func (g *GaugeVec) Add(d float64, labelValues ...string) {
	g.f.mu.Lock()
	g.f.get(labelValues).value += d
	g.f.mu.Unlock()
}

func (g *GaugeVec) Value(labelValues ...string) float64 {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()
	return g.f.get(labelValues).value
}

// Reset drops every series, for families whose label set is rebuilt from
// scratch (e.g. one series per configured line).
func (g *GaugeVec) Reset() {
	g.f.mu.Lock()
	g.f.series = map[string]*series{}
	g.f.mu.Unlock()
}

func (g *Gauge) Set(v float64)  { g.v.Set(v) }
func (g *Gauge) Add(d float64)  { g.v.Add(d) }
func (g *Gauge) Value() float64 { return g.v.Value() }

// SetBool sets 1 for true, 0 for false.
func (g *Gauge) SetBool(b bool) { g.v.Set(b2f(b)) }

// SetBool sets 1 for true, 0 for false.
func (g *GaugeVec) SetBool(b bool, labelValues ...string) { g.Set(b2f(b), labelValues...) }

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// ── Histogram ────────────────────────────────────────────────────────────────

// DefaultLatencyBuckets suit RPC round-trips and transaction confirmation, in
// seconds.
var DefaultLatencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// HistogramVec is a histogram family with labels.
type HistogramVec struct{ f *family }

// Histogram is a single unlabelled histogram.
type Histogram struct{ v *HistogramVec }

// NewHistogram registers an unlabelled histogram.
func (r *Registry) NewHistogram(name, help string, buckets []float64) *Histogram {
	return &Histogram{v: r.NewHistogramVec(name, help, buckets)}
}

// NewHistogramVec registers a labelled histogram family. Buckets are upper
// bounds and are sorted; +Inf is implicit.
func (r *Registry) NewHistogramVec(name, help string, buckets []float64, labels ...string) *HistogramVec {
	b := append([]float64(nil), buckets...)
	sort.Float64s(b)
	return &HistogramVec{f: r.register(name, help, kindHistogram, b, labels)}
}

// Observe records one sample.
func (h *HistogramVec) Observe(v float64, labelValues ...string) {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	s := h.f.get(labelValues)
	for i, ub := range s.bounds {
		if v <= ub {
			s.counts[i]++
			break
		}
	}
	s.sum += v
	s.count++
}

// Count returns how many samples were observed for the label values.
func (h *HistogramVec) Count(labelValues ...string) uint64 {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	return h.f.get(labelValues).count
}

func (h *Histogram) Observe(v float64) { h.v.Observe(v) }
func (h *Histogram) Count() uint64     { return h.v.Count() }

// ── Exposition ───────────────────────────────────────────────────────────────

// WriteText writes every family in the Prometheus text exposition format
// (version 0.0.4). Families with labels but no series yet are written with
// HELP/TYPE only.
func (r *Registry) WriteText(w io.Writer) error {
	r.mu.Lock()
	fams := append([]*family(nil), r.families...)
	r.mu.Unlock()
	var b strings.Builder
	for _, f := range fams {
		f.mu.Lock()
		fmt.Fprintf(&b, "# HELP %s %s\n", f.name, escapeHelp(f.help))
		fmt.Fprintf(&b, "# TYPE %s %s\n", f.name, f.kind)
		keys := make([]string, 0, len(f.series))
		for k := range f.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if f.fn != nil {
			fmt.Fprintf(&b, "%s %s\n", f.name, fmtFloat(f.fn()))
			f.mu.Unlock()
			continue
		}
		if len(f.labels) == 0 && len(keys) == 0 && f.kind != kindHistogram {
			// Unlabelled counters/gauges always render, even at zero.
			fmt.Fprintf(&b, "%s 0\n", f.name)
		}
		for _, k := range keys {
			s := f.series[k]
			switch f.kind {
			case kindHistogram:
				var cum uint64
				for i, ub := range s.bounds {
					cum += s.counts[i]
					fmt.Fprintf(&b, "%s_bucket%s %d\n", f.name, labelStr(f.labels, s.labelValues, "le", fmtFloat(ub)), cum)
				}
				fmt.Fprintf(&b, "%s_bucket%s %d\n", f.name, labelStr(f.labels, s.labelValues, "le", "+Inf"), s.count)
				fmt.Fprintf(&b, "%s_sum%s %s\n", f.name, labelStr(f.labels, s.labelValues, "", ""), fmtFloat(s.sum))
				fmt.Fprintf(&b, "%s_count%s %d\n", f.name, labelStr(f.labels, s.labelValues, "", ""), s.count)
			default:
				fmt.Fprintf(&b, "%s%s %s\n", f.name, labelStr(f.labels, s.labelValues, "", ""), fmtFloat(s.value))
			}
		}
		f.mu.Unlock()
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func labelStr(names, values []string, extraName, extraValue string) string {
	if len(names) == 0 && extraName == "" {
		return ""
	}
	parts := make([]string, 0, len(names)+1)
	for i, n := range names {
		parts = append(parts, n+`="`+escapeLabel(values[i])+`"`)
	}
	if extraName != "" {
		parts = append(parts, extraName+`="`+extraValue+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func escapeLabel(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return strings.ReplaceAll(s, "\n", `\n`)
}

func escapeHelp(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, "\n", `\n`)
}

func fmtFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}
