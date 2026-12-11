//go:build darwin

package runner

import "testing"

func TestDarwinMemoryPressureLevel(t *testing.T) {
	for _, tc := range []struct {
		value uint32
		want  MemoryPressureLevel
	}{
		{1, MemoryPressureNormal},
		{2, MemoryPressureWarn},
		{4, MemoryPressureCritical},
		{0, ""},
	} {
		if got := darwinMemoryPressureLevel(tc.value); got != tc.want {
			t.Errorf("Darwin pressure %d mapped to %q, want %q", tc.value, got, tc.want)
		}
	}
}
