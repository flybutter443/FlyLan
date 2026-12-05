package main

import (
	"os"
	"regexp"
	"strconv"
	"testing"
)

// The console page takes its radii from the kernel's shape scale
// (var(--fb-radius-*, fallback), kernel >= 0.8.7-pre.2); a raw px radius on
// or next to the scale fails here. Thin bars and dots (< 6px) may stay literal.
func TestConsolePageRadiusScale(t *testing.T) {
	b, err := os.ReadFile("../../packages/fly.lan/ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`border-radius\s*:\s*(\d+)px\s*(?:!important)?\s*[;}"'\x60\n]`).FindAllSubmatch(b, -1) {
		if v, _ := strconv.Atoi(string(m[1])); v >= 6 {
			t.Errorf("raw radius %dpx: use var(--fb-radius-*, %dpx)", v, v)
		}
	}
	if m := regexp.MustCompile(`var\(--fb-radius-[a-z]+\)`).Find(b); m != nil {
		t.Errorf("%s has no fallback for older kernels", m)
	}
}
