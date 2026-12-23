package dbpool

import (
	"testing"
	"time"
)

// TestHistogram 桶是累计的，上界包含在桶里；比最大的上界还慢的只算在 Count 里。
func TestHistogram(t *testing.T) {
	var h histogram
	for _, d := range []time.Duration{0, time.Millisecond, time.Millisecond + 1, 10 * time.Second, time.Hour} {
		h.observe(d)
	}
	s := h.snapshot()
	last := s.Buckets[len(s.Buckets)-1]
	if s.Count != 5 || s.Buckets[0] != (Bucket{time.Millisecond, 2}) || s.Buckets[1].Count != 3 ||
		last != (Bucket{10 * time.Second, 4}) {
		t.Errorf("桶不对: %+v", s)
	}
	if want := time.Hour + 10*time.Second + 2*time.Millisecond + 1; s.Sum != want {
		t.Errorf("Sum 期望 %v，实际 %v", want, s.Sum)
	}
}
