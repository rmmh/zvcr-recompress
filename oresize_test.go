package main

import (
	"math"
	"testing"
)

func TestParseOreSizeRange(t *testing.T) {
	cases := []struct {
		in      string
		lo, hi  int
		wantErr bool
	}{
		{"64", 64, 64, false},
		{"60-", 60, math.MaxInt, false},
		{"-80", 0, 80, false},
		{"30-80", 30, 80, false},
		{" 30 - 80 ", 30, 80, false},
		{"-", 0, math.MaxInt, false},
		{"80-30", 0, 0, true},
		{"abc", 0, 0, true},
		{"30-x", 0, 0, true},
	}
	for _, c := range cases {
		lo, hi, err := parseOreSizeRange(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseOreSizeRange(%q): expected error, got %d-%d", c.in, lo, hi)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseOreSizeRange(%q): unexpected error %v", c.in, err)
			continue
		}
		if lo != c.lo || hi != c.hi {
			t.Errorf("parseOreSizeRange(%q) = %d,%d; want %d,%d", c.in, lo, hi, c.lo, c.hi)
		}
	}
}
