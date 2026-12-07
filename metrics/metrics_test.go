package metrics

import (
	"math"
	"strings"
	"sync"
	"testing"
)

func render(t *testing.T, r *Registry) string {
	t.Helper()
	var b strings.Builder
	if err := r.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestCounterAndGaugeExposition(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("x_total", "things")
	g := r.NewGauge("y", "level")
	cv := r.NewCounterVec("z_total", "by kind", "kind")
	c.Inc()
	c.Add(2)
	c.Add(-5) // ignored
	g.Set(1.5)
	cv.Inc("b")
	cv.Add(3, "a")

	out := render(t, r)
	for _, want := range []string{
		"# HELP x_total things\n# TYPE x_total counter\nx_total 3\n",
		"# TYPE y gauge\ny 1.5\n",
		"z_total{kind=\"a\"} 3\nz_total{kind=\"b\"} 1\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestUntouchedUnlabelledRendersZero(t *testing.T) {
	r := NewRegistry()
	r.NewCounter("never_total", "n")
	r.NewCounterVec("vec_total", "v", "l")
	out := render(t, r)
	if !strings.Contains(out, "never_total 0\n") {
		t.Fatalf("unlabelled counter should render 0:\n%s", out)
	}
	if strings.Contains(out, "vec_total{") || strings.Contains(out, "vec_total 0") {
		t.Fatalf("empty vec should render no samples:\n%s", out)
	}
}

func TestHistogram(t *testing.T) {
	r := NewRegistry()
	h := r.NewHistogramVec("lat_seconds", "latency", []float64{1, 0.1}, "method")
	h.Observe(0.05, "get")
	h.Observe(0.5, "get")
	h.Observe(5, "get")
	out := render(t, r)
	for _, want := range []string{
		`lat_seconds_bucket{method="get",le="0.1"} 1`,
		`lat_seconds_bucket{method="get",le="1"} 2`,
		`lat_seconds_bucket{method="get",le="+Inf"} 3`,
		`lat_seconds_sum{method="get"} 5.55`,
		`lat_seconds_count{method="get"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if h.Count("get") != 3 {
		t.Fatalf("count %d", h.Count("get"))
	}
}

func TestLabelEscaping(t *testing.T) {
	r := NewRegistry()
	g := r.NewGaugeVec("e", "esc", "v")
	g.Set(1, "a\"b\\c\nd")
	if out := render(t, r); !strings.Contains(out, `e{v="a\"b\\c\nd"} 1`) {
		t.Fatalf("bad escaping:\n%s", out)
	}
}

func TestGaugeResetAndBool(t *testing.T) {
	r := NewRegistry()
	g := r.NewGaugeVec("line", "l", "id")
	g.SetBool(true, "1")
	g.Set(2, "2")
	g.Reset()
	g.Set(3, "3")
	out := render(t, r)
	if strings.Contains(out, `id="1"`) || !strings.Contains(out, `line{id="3"} 3`) {
		t.Fatalf("reset failed:\n%s", out)
	}
	if fmtFloat(math.Inf(1)) != "+Inf" || fmtFloat(math.NaN()) != "NaN" {
		t.Fatal("special floats")
	}
}

func TestDuplicatePanics(t *testing.T) {
	r := NewRegistry()
	r.NewCounter("d", "d")
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on duplicate name")
		}
	}()
	r.NewGauge("d", "d")
}

func TestWrongLabelCountPanics(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounterVec("c_total", "c", "a", "b")
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on label arity mismatch")
		}
	}()
	c.Inc("only-one")
}

// Concurrent writers and a concurrent scraper: run with -race.
func TestConcurrentUse(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounterVec("c_total", "c", "k")
	h := r.NewHistogram("h", "h", DefaultLatencyBuckets)
	g := r.NewGauge("g", "g")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				c.Inc([]string{"a", "b", "c"}[j%3])
				h.Observe(float64(j) / 100)
				g.Add(1)
			}
		}(i)
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				_ = r.WriteText(&strings.Builder{})
			}
		}
	}()
	wg.Wait()
	close(done)
	total := c.Value("a") + c.Value("b") + c.Value("c")
	if total != 16*500 || h.Count() != 16*500 || g.Value() != 16*500 {
		t.Fatalf("lost updates: counter %v hist %d gauge %v", total, h.Count(), g.Value())
	}
}

func TestFuncMetrics(t *testing.T) {
	r := NewRegistry()
	n := 1.0
	r.NewCounterFunc("f_total", "f", func() float64 { return n })
	r.NewGaugeFunc("g", "g", func() float64 { return n * 2 })
	n = 7
	out := render(t, r)
	if !strings.Contains(out, "# TYPE f_total counter\nf_total 7\n") || !strings.Contains(out, "g 14\n") {
		t.Fatalf("func metrics read at scrape time:\n%s", out)
	}
}
