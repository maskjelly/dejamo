package view

import (
	"sort"
	"testing"
	"time"
)

// TestCtimeMarkCost measures what establishing the mark adds to Materialize.
func TestCtimeMarkCost(t *testing.T) {
	dir := t.TempDir()
	const n = 200
	ds := make([]time.Duration, n)
	for i := range ds {
		start := time.Now()
		if _, err := ctimeMark(dir); err != nil {
			t.Fatal(err)
		}
		ds[i] = time.Since(start)
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	t.Logf("ctimeMark over %d runs: median %v, p90 %v, max %v", n, ds[n/2], ds[n*9/10], ds[n-1])
	if ds[n/2] > 10*time.Millisecond {
		t.Errorf("median %v exceeds 10ms", ds[n/2])
	}
}
