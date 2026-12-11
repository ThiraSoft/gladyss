package main

import "testing"

func TestCoeursParDefaut(t *testing.T) {
	for total, voulu := range map[int]int{1: 1, 2: 2, 3: 2, 4: 2, 8: 4, 12: 6, 16: 8} {
		if got := coeursParDefaut(total); got != voulu {
			t.Errorf("coeursParDefaut(%d) = %d, voulu %d", total, got, voulu)
		}
	}
}

func TestNiceVoulu(t *testing.T) {
	for v, voulu := range map[string]int{"": 10, "0": 0, "5": 5, "40": 19, "-3": 10, "x": 10} {
		if got := niceVoulu(v); got != voulu {
			t.Errorf("niceVoulu(%q) = %d, voulu %d", v, got, voulu)
		}
	}
}
