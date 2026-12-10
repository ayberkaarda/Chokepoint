package stats

import (
	"math"
	"testing"
	"time"
)

func TestHistogramQuantilesAndMerge(t *testing.T) {
	var a, b Histogram
	if a.Quantile(0.99) != 0 || a.Count() != 0 || a.Max() != 0 {
		t.Fatal("empty histogram must report zeros")
	}
	for i := 1; i <= 1000; i++ {
		d := time.Duration(i) * time.Millisecond
		if i%2 == 0 {
			a.Record(d)
		} else {
			b.Record(d)
		}
	}
	a.Merge(&b)
	a.Merge(nil)
	if a.Count() != 1000 {
		t.Fatalf("count = %d, want 1000", a.Count())
	}
	if a.Max() != time.Second {
		t.Fatalf("max = %v, want 1s", a.Max())
	}
	for _, c := range []struct {
		q    float64
		want time.Duration
	}{{0.5, 500 * time.Millisecond}, {0.95, 950 * time.Millisecond}, {0.99, 990 * time.Millisecond}} {
		got := a.Quantile(c.q)
		if rel := math.Abs(float64(got-c.want)) / float64(c.want); rel > 1.0/64 {
			t.Errorf("q%.2f = %v, want %v within 1/64", c.q, got, c.want)
		}
	}
	if a.Quantile(1) > a.Max() {
		t.Error("a quantile must not exceed the exact max")
	}
	a.Record(-time.Second)
	if a.Count() != 1001 {
		t.Error("a negative latency must be recorded as zero")
	}
	a.Reset()
	if a.Count() != 0 || a.Max() != 0 {
		t.Error("Reset must empty the histogram")
	}
}
