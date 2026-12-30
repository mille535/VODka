package library

import "testing"

func TestCountryFromTitle(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{"4K-DE - Frisco King (2026) (US)", "US"},
		{"Frisco King (2026) (DE)", "DE"},
		{"4K-DE - Frisco King (2026)", "DE"},
		{"FHD-US - Some Movie (2020)", "US"},
		{"DE - Some Movie (2020)", "DE"},
		{"US: Some Movie (2020)", "US"},
		{"Some Movie (2020)", ""},
		{"Some Movie (2020) (HD)", ""},
		{"Up (2009)", ""},
		{"4k-de - Lowercase Tag (2021)", "DE"},
		{"(DE) Some Movie", ""},
	}
	for _, c := range cases {
		if got := countryFromTitle(c.title); got != c.want {
			t.Errorf("countryFromTitle(%q) = %q, want %q", c.title, got, c.want)
		}
	}
}
