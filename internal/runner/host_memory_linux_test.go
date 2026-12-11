//go:build linux

package runner

import "testing"

func TestParseLinuxMeminfo(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want HostMemory
	}{
		{
			name: "available memory includes reclaimable pages",
			data: "MemTotal: 16777216 kB\nMemFree: 1024 kB\nMemAvailable: 4194304 kB\n",
			want: HostMemory{TotalMB: 16384, AvailablePct: 25, PressureLevel: MemoryPressureNormal, Supported: true},
		},
		{
			name: "zero available",
			data: "MemAvailable: 0 kB\nMemTotal: 8388608 kB\n",
			want: HostMemory{TotalMB: 8192, AvailablePct: 0, PressureLevel: MemoryPressureNormal, Supported: true},
		},
		{
			name: "missing available",
			data: "MemTotal: 8388608 kB\nMemFree: 1024 kB\n",
			want: HostMemory{TotalMB: 8192},
		},
		{
			name: "invalid total",
			data: "MemTotal: unknown kB\nMemAvailable: 4194304 kB\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseLinuxMeminfo(tc.data); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
