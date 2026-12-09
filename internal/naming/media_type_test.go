package naming

import "testing"

func TestResolveMediaType(t *testing.T) {
	tests := []struct {
		name       string
		classified string
		match      *Result
		want       string
	}{
		{"tv classification, movie match", "tv", &Result{IsTV: false}, "movie"},
		{"movie classification, tv match", "movie", &Result{IsTV: true}, "tv"},
		{"no match keeps tv heuristic", "tv", nil, "tv"},
		{"no match keeps movie heuristic", "movie", nil, "movie"},
		{"unknown without match stays unknown", "unknown", nil, "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveMediaType(tt.classified, tt.match); got != tt.want {
				t.Errorf("ResolveMediaType(%q, %+v) = %q, want %q", tt.classified, tt.match, got, tt.want)
			}
		})
	}
}
