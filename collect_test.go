package jsonpath

import "testing"

func TestSliceBuilder(t *testing.T) {
	for _, initial := range []int{0, 1, 4} {
		for _, n := range []int{0, 1, 2, 3, 5, 31, 255, 256, 257, 1024, 5000} {
			var b sliceBuilder[int]
			b.initial = initial
			for i := range n {
				b.add(i)
			}
			if got := b.len(); got != n {
				t.Fatalf("initial %d, n %d: len = %d", initial, n, got)
			}
			got := b.finish()
			if len(got) != n {
				t.Fatalf("initial %d, n %d: finish length = %d", initial, n, len(got))
			}
			if n == 0 && got != nil {
				t.Fatalf("initial %d, n 0: finish = %v, want nil", initial, got)
			}
			for i, v := range got {
				if v != i {
					t.Fatalf("initial %d, n %d: finish[%d] = %d", initial, n, i, v)
				}
			}
			if n > builderSwitchLimit && cap(got) != n {
				t.Errorf("initial %d, n %d: finish capacity = %d, want exact %d", initial, n, cap(got), n)
			}
		}
	}
}
