package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

func TestSanitiseGPUsDropsImpossibleReadings(t *testing.T) {
	in := []GPUSample{
		{Name: "nan", UtilPct: f64(math.NaN()), TempC: f64(math.NaN()), PowerW: f64(math.NaN())},
		{Name: "inf", UtilPct: f64(math.Inf(1)), TempC: f64(math.Inf(-1)), PowerW: f64(math.Inf(1))},
		{Name: "range", UtilPct: f64(140), TempC: f64(250), PowerW: f64(-3)},
		{Name: "low", UtilPct: f64(-5), TempC: f64(-60), PowerW: f64(5001)},
		{Name: "edges", UtilPct: f64(100), TempC: f64(-50), PowerW: f64(5000)},
		{Name: "ok", UtilPct: f64(12.345), TempC: f64(61.999), PowerW: f64(42.004),
			MemUsedBytes: u64(1 << 30), MemTotalBytes: u64(maxSafeInteger)},
		{Name: "huge", MemUsedBytes: u64(maxSafeInteger + 1), MemTotalBytes: u64(math.MaxUint64)},
	}
	out := sanitiseGPUs(in)
	if len(out) != len(in) {
		t.Fatalf("len = %d", len(out))
	}
	check := func(i int, util, temp, power *float64, used, total *uint64) {
		t.Helper()
		g := out[i]
		wantF(t, g.Name+" util", g.UtilPct, util)
		wantF(t, g.Name+" temp", g.TempC, temp)
		wantF(t, g.Name+" power", g.PowerW, power)
		wantU(t, g.Name+" used", g.MemUsedBytes, used)
		wantU(t, g.Name+" total", g.MemTotalBytes, total)
	}
	check(0, nil, nil, nil, nil, nil)
	check(1, nil, nil, nil, nil, nil)
	check(2, f64(100), nil, nil, nil, nil)
	check(3, f64(0), nil, nil, nil, nil)
	check(4, f64(100), f64(-50), f64(5000), nil, nil)
	check(5, f64(12.35), f64(62), f64(42), u64(1<<30), u64(maxSafeInteger))
	check(6, nil, nil, nil, nil, nil)

	if _, err := json.Marshal(HeartbeatPayload{GPU: primaryGPU(out), GPUs: out}); err != nil {
		t.Fatalf("marshal: %v", err)
	}
}

func TestSanitiseGPUsCopies(t *testing.T) {
	util, used := 50.0, uint64(7)
	in := []GPUSample{{Name: " A ", UtilPct: &util, MemUsedBytes: &used}}
	out := sanitiseGPUs(in)
	*out[0].UtilPct = 1
	*out[0].MemUsedBytes = 1
	if util != 50 || used != 7 || in[0].Name != " A " {
		t.Fatal("sanitiseGPUs changed its input")
	}
	if out[0].Name != "A" {
		t.Fatalf("name = %q", out[0].Name)
	}
	p := primaryGPU(out)
	*p.UtilPct = 99 // shares out[0]'s pointers, as before
	if p.Name != "A" {
		t.Fatalf("primary = %+v", p)
	}
}

func TestSanitiseGPUsCapsAtEight(t *testing.T) {
	in := make([]GPUSample, 11)
	for i := range in {
		in[i].Name = string(rune('a' + i))
	}
	out := sanitiseGPUs(in)
	if len(out) != maxGPUs || out[0].Name != "a" || out[7].Name != "h" {
		t.Fatalf("out = %+v", out)
	}
	if sanitiseGPUs(nil) != nil || primaryGPU(nil) != nil {
		t.Fatal("no GPUs should stay nil")
	}
}

func TestSanitiseGPUName(t *testing.T) {
	jsLen := func(s string) int { return len(utf16.Encode([]rune(s))) }
	cases := map[string]string{
		"":                  "GPU",
		"   \t\n":           "GPU",
		"  Intel Arc A380 ": "Intel Arc A380",
		"bad\xffbyte":       "bad�byte",
	}
	for in, want := range cases {
		if got := sanitiseGPUName(in); got != want {
			t.Errorf("sanitiseGPUName(%q) = %q, want %q", in, got, want)
		}
	}

	for _, unit := range []string{"a", "é", "显", "🎮"} {
		got := sanitiseGPUName(strings.Repeat(unit, 300))
		if !utf8.ValidString(got) || jsLen(got) > gpuNameMaxUTF16 || jsLen(got) < gpuNameMaxUTF16-1 {
			t.Errorf("%q x300: %d UTF-16 units, valid %v", unit, jsLen(got), utf8.ValidString(got))
		}
	}
	exact := strings.Repeat("x", gpuNameMaxUTF16)
	if sanitiseGPUName(exact) != exact {
		t.Error("a name at the limit was cut")
	}
}
