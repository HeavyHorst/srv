package format

import "strings"
import "testing"

func TestBarWide(t *testing.T) {
	tests := []struct {
		width int
		used  int64
		total int64
		want  string
	}{
		{10, 0, 100, "[░░░░░░░░░░]"},
		{10, 50, 100, "[█████░░░░░]"},
		{10, 100, 100, "[██████████]"},
		{10, 0, 0, "[░░░░░░░░░░]"},
		{20, 50, 100, "[██████████░░░░░░░░░░]"},
	}
	for _, tt := range tests {
		got := BarWide(tt.width, tt.used, tt.total)
		if !strings.Contains(got, tt.want) {
			t.Errorf("BarWide(%d, %d, %d) = %q, want containing %q", tt.width, tt.used, tt.total, got, tt.want)
		}
	}
}

func TestParseOptionalSizeTreatsEveryZeroAsOff(t *testing.T) {
	for value, want := range map[string]int64{"": 0, " ": 0, "0": 0, "0B": 0, "0G": 0, "00gib": 0, "64G": 64 << 30, "7": 7} {
		if got, err := ParseOptionalSize(value, 1); err != nil || got != want {
			t.Errorf("ParseOptionalSize(%q) = %d, %v; want %d", value, got, err, want)
		}
	}
	for _, value := range []string{"G", "-1", "0X", "1.5G"} {
		if got, err := ParseOptionalSize(value, 1); err == nil {
			t.Errorf("ParseOptionalSize(%q) = %d; want an error", value, got)
		}
	}
	// A required size stays positive.
	for _, value := range []string{"", "0", "0G"} {
		if got, err := ParseSize(value, 1); err == nil {
			t.Errorf("ParseSize(%q) = %d; want an error", value, got)
		}
	}
}
