package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseIOAcceleratorAppleM4(t *testing.T) {
	// Real `ioreg -r -d 1 -w 0 -c IOAccelerator` on a Mac mini M4 (macOS 27.2),
	// trimmed to the lines the parser reads.
	raw, err := os.ReadFile(filepath.Join("testdata", "ioreg", "apple-m4.txt"))
	if err != nil {
		t.Fatal(err)
	}
	g := parseIOAccelerator(string(raw), "Apple M4", 17179869184)
	if g == nil {
		t.Fatal("no GPU")
	}
	if g.Name != "Apple M4 (10-core GPU)" {
		t.Errorf("name = %q", g.Name)
	}
	wantF(t, "util", g.UtilPct, f64(0))
	// "In use system memory", not its "(driver)" twin (0) or "Alloc system memory".
	wantU(t, "used", g.MemUsedBytes, u64(82280448))
	wantU(t, "total", g.MemTotalBytes, u64(17179869184))
	wantF(t, "temp", g.TempC, nil)
}

func TestParseIOAcceleratorVariants(t *testing.T) {
	stats := `      "PerformanceStatistics" = {"Device Utilization %"=37,"Alloc system memory"=900,"In use system memory"=500}`

	t.Run("model as data", func(t *testing.T) {
		g := parseIOAccelerator(stats+"\n      \"model\" = <\"Apple M2\">\n", "cpu", 1000)
		if g.Name != "Apple M2" {
			t.Fatalf("name = %q", g.Name)
		}
		wantF(t, "util", g.UtilPct, f64(37))
		wantU(t, "used", g.MemUsedBytes, u64(500))
	})

	t.Run("model as string", func(t *testing.T) {
		g := parseIOAccelerator(stats+"\n      \"model\" = \"Apple M2\"\n      \"gpu-core-count\" = 8\n", "cpu", 1000)
		if g.Name != "Apple M2 (8-core GPU)" {
			t.Fatalf("name = %q", g.Name)
		}
	})

	t.Run("only alloc memory", func(t *testing.T) {
		g := parseIOAccelerator(`"PerformanceStatistics" = {"In use system memory (driver)"=0,"Alloc system memory"=900}`, "Apple M1", 1000)
		wantU(t, "used", g.MemUsedBytes, u64(900))
		wantU(t, "total", g.MemTotalBytes, u64(1000))
	})

	t.Run("no PerformanceStatistics", func(t *testing.T) {
		g := parseIOAccelerator("+-o AGXAcceleratorG13G  <class AGXAcceleratorG13G>\n    {\n      \"model\" = \"Apple M1\"\n    }\n", "Apple M1", 1000)
		if g == nil || g.Name != "Apple M1" {
			t.Fatalf("g = %+v", g)
		}
		wantF(t, "util", g.UtilPct, nil)
		wantU(t, "used", g.MemUsedBytes, nil)
		wantU(t, "total", g.MemTotalBytes, nil) // no in-use figure, so no total either
	})

	t.Run("no model falls back to the CPU", func(t *testing.T) {
		if g := parseIOAccelerator(stats, "  Apple M3 Pro ", 0); g.Name != "Apple M3 Pro" || g.MemTotalBytes != nil {
			t.Fatalf("g = %+v", g)
		}
		if g := parseIOAccelerator(stats, "", 0); g.Name != "Apple GPU" {
			t.Fatalf("name = %q", g.Name)
		}
	})

	t.Run("empty output is no GPU", func(t *testing.T) {
		for _, text := range []string{"", "\n\n", "   "} {
			if g := parseIOAccelerator(text, "Apple M2", 1000); g != nil {
				t.Fatalf("%q gave %+v", text, g)
			}
		}
	})

	t.Run("single long line survives", func(t *testing.T) {
		long := strings.Repeat(`"Pad"=1,`, 40)
		g := parseIOAccelerator(`"PerformanceStatistics" = {`+long+`"Device Utilization %"=91}`, "Apple M2", 0)
		wantF(t, "util", g.UtilPct, f64(91))
	})
}
