package main

import "testing"

func TestMaxResultBytes(t *testing.T) {
	for mb, want := range map[int]int64{1: 16 << 20, 16: 16 << 20, 64: 64 << 20, 256: 256 << 20, 4096: 256 << 20} {
		if got := maxResultBytes(mb); got != want {
			t.Errorf("maxResultBytes(%d) = %d, want %d", mb, got, want)
		}
	}
}
