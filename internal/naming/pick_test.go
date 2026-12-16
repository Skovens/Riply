package naming

import (
	"reflect"
	"testing"
)

// PickBest adopts the title the disc label accounts for, not the provider's
// raw top hit. Case: the real TMDb page-one order for the label
// MARVELS_THE_AVENGERS (probed live, 2026-12-16) — the junk mockumentary
// outranks the real film on the verbatim rung.
func TestPickBeatsJunkTopHit(t *testing.T) {
	results := []Result{
		{Provider: "tmdb", Title: "Marvel's Doctor Doom vs. The Avengers: Most Powerful Villain Yet!", Year: 2026},
		{Provider: "tmdb", Title: "Avengers: Infinity War", Year: 2018},
		{Provider: "tmdb", Title: "The Avengers", Year: 2012},
	}
	got, ok := PickBest(results, "MARVELS THE AVENGERS")
	if !ok || got.Title != "The Avengers" || got.Year != 2012 {
		t.Fatalf("PickBest = (%+v, %v), want The Avengers (2012)", got, ok)
	}
}

// Clean labels adopt the provider's top hit: no reordering when the label
// already matches.
func TestPickKeepsTopHitForCleanLabel(t *testing.T) {
	results := []Result{
		{Provider: "omdb", Title: "Gone Girl", Year: 2014},
		{Provider: "omdb", Title: "Gone Baby Gone", Year: 2007},
	}
	got, ok := PickBest(results, "GONE GIRL")
	if !ok || got.Title != "Gone Girl" {
		t.Fatalf("PickBest = (%+v, %v)", got, ok)
	}
}

// A single result is adopted unchanged.
func TestPickSingleResult(t *testing.T) {
	got, ok := PickBest([]Result{{Title: "Whatever"}}, "label")
	if !ok || got.Title != "Whatever" {
		t.Fatalf("PickBest = (%+v, %v)", got, ok)
	}
}

// Empty sets adopt nothing.
func TestPickEmpty(t *testing.T) {
	if _, ok := PickBest(nil, "label"); ok {
		t.Fatal("PickBest(nil) = ok")
	}
}

// tokenization: possessive split, punctuation split, case-fold.
func TestTitleTokens(t *testing.T) {
	got := titleTokens("Marvel's Doctor Doom vs. The Avengers: Most")
	want := []string{"marvel", "s", "doctor", "doom", "vs", "the", "avengers", "most"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("titleTokens = %q, want %q", got, want)
	}
}
