package naming

import "testing"

func TestSearchable(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{"empty", "", false},
		{"spaces", "  ", false},
		{"Unknown", "Unknown", false},
		{"unknown", "unknown", false},
		{"UNKNOWN", "UNKNOWN", false},
		{"MASK", "MASK", true},
		{"  MASK  ", "  MASK  ", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Searchable(tt.input); got != tt.want {
				t.Errorf("Searchable(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}
