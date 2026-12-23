package dbctx

import "testing"

func TestVector(t *testing.T) {
	for _, tc := range []struct {
		v    []float32
		want Vector
	}{
		{[]float32{0.1, -2, 1e-7}, "[0.1,-2,1e-07]"},
		{[]float32{3}, "[3]"},
	} {
		if got := NewVector(tc.v); got != tc.want {
			t.Errorf("NewVector(%v) = %s，期望 %s", tc.v, got, tc.want)
		}
	}
	mustPanic(t, "pdbgen: t: column c needs a vector with 3 dimensions, got 2", func() { ColumnVector("t", "c", 3, []float32{1, 2}) })
}
