package main

import "testing"

func TestParseMemSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"1024", 1024, true},
		{"1KiB", 1 << 10, true},
		{"2MiB", 2 << 20, true},
		{"3GiB", 3 << 30, true},
		{"1.5GiB", 3 << 29, true},
		{"512MB", 512 << 20, true},
		{"0", 0, true},
		{"", 0, false},
		{"abc", 0, false},
		{"12XiB", 0, false},
	}
	for _, c := range cases {
		got, err := parseMemSize(c.in)
		if c.ok {
			if err != nil {
				t.Errorf("parseMemSize(%q) unexpected error: %v", c.in, err)
				continue
			}
			// 1.5GiB truncates to an int; compare within one byte.
			if got < c.want-1 || got > c.want+1 {
				t.Errorf("parseMemSize(%q) = %d, want %d", c.in, got, c.want)
			}
		} else if err == nil {
			t.Errorf("parseMemSize(%q) = %d, want error", c.in, got)
		}
	}
}
