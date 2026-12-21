package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"
)

// fakeClock is a monotonic clock tests move by hand.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// testTracker has a hand-moved clock and canned lspci lines, keyed by PCI slot.
func testTracker(lspci map[string]string) (*gpuTracker, *fakeClock) {
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	t := newGPUTracker()
	t.now = clock.now
	t.lspci = func(_ context.Context, slot string) (string, error) {
		if line, ok := lspci[slot]; ok {
			return line, nil
		}
		return "", errLspciMissing
	}
	return t, clock
}

// sysFixture copies testdata/sysfs/<name> somewhere its counters can be changed.
func sysFixture(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("testdata", "sysfs", name))); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeCounter(t *testing.T, root, rel string, v uint64) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, rel), []byte(strconv.FormatUint(v, 10)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func cardNames(cards []drmCard) []string {
	var out []string
	for _, c := range cards {
		out = append(out, filepath.Base(c.cardDir)+"/"+c.driver)
	}
	return out
}

func f64(v float64) *float64 { return &v }
func u64(v uint64) *uint64   { return &v }

func ptrStr[T any](p *T) string {
	if p == nil {
		return "nil"
	}
	b, _ := json.Marshal(*p)
	return string(b)
}

func wantF(t *testing.T, field string, got *float64, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Errorf("%s = %s, want %s", field, ptrStr(got), ptrStr(want))
	}
}

func wantU(t *testing.T, field string, got *uint64, want *uint64) {
	t.Helper()
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Errorf("%s = %s, want %s", field, ptrStr(got), ptrStr(want))
	}
}

func TestReadDRMCards(t *testing.T) {
	cases := []struct {
		fixture string
		want    []string
	}{
		// card1-HDMI-A-1, renderD128 and version aren't cards.
		{"amd", []string{"card0/amdgpu", "card1/amdgpu"}},
		// nvidia and nouveau are left to nvidia-smi.
		{"mixed-nvidia-intel", []string{"card1/i915"}},
		// The SR-IOV virtual function is the same silicon again.
		{"sriov", []string{"card0/i915"}},
		// DRIVER=xen-drmfront is not xe.
		{"xen", nil},
		// One PCI device, two card nodes.
		{"dup", []string{"card0/amdgpu"}},
		{"intel-arc-xe", []string{"card0/xe"}},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			got := cardNames(readDRMCards(filepath.Join("testdata", "sysfs", tc.fixture)))
			if len(got) != len(tc.want) {
				t.Fatalf("cards = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("cards = %v, want %v", got, tc.want)
				}
			}
		})
	}
	if got := readDRMCards(filepath.Join(t.TempDir(), "missing")); got != nil {
		t.Errorf("missing sysfs gave %v", got)
	}
}

func TestCardNumber(t *testing.T) {
	for name, want := range map[string]int{"card0": 0, "card12": 12} {
		if n, ok := cardNumber(name); !ok || n != want {
			t.Errorf("cardNumber(%q) = %d, %v", name, n, ok)
		}
	}
	for _, name := range []string{"card", "card0-HDMI-A-1", "card1-DP-2", "renderD128", "version", "cardx", "Card0"} {
		if _, ok := cardNumber(name); ok {
			t.Errorf("cardNumber(%q) accepted", name)
		}
	}
}

func TestAMDFixture(t *testing.T) {
	tr, _ := testTracker(map[string]string{
		"0000:0e:00.0": "0e:00.0 VGA compatible controller: Advanced Micro Devices, Inc. [AMD/ATI] Raphael (rev cb)\n",
	})
	gpus := tr.readSysfsGPUs(context.Background(), filepath.Join("testdata", "sysfs", "amd"))
	if len(gpus) != 2 {
		t.Fatalf("got %d GPUs, want 2", len(gpus))
	}
	dgpu, apu := gpus[0], gpus[1] // largest VRAM first
	if dgpu.Name != "AMD Radeon RX 7800 XT" || apu.Name != "AMD Raphael" {
		t.Fatalf("names = %q, %q", dgpu.Name, apu.Name)
	}
	wantF(t, "dGPU util", dgpu.UtilPct, f64(42))
	wantF(t, "dGPU temp", dgpu.TempC, f64(51))
	wantF(t, "dGPU power", dgpu.PowerW, f64(63))
	wantU(t, "dGPU used", dgpu.MemUsedBytes, u64(1073741824))
	wantU(t, "dGPU total", dgpu.MemTotalBytes, u64(17163091968))
	wantF(t, "APU util", apu.UtilPct, f64(3))
	wantF(t, "APU temp", apu.TempC, f64(46))
	// PPT: the whole package, reported as-is.
	wantF(t, "APU power", apu.PowerW, f64(18))
	wantU(t, "APU total", apu.MemTotalBytes, u64(536870912))
}

func TestIntelN100ReadsGT0NotCardWideCounter(t *testing.T) {
	root := sysFixture(t, "intel-n100-i915")
	tr, clock := testTracker(map[string]string{
		"0000:00:02.0": "00:02.0 VGA compatible controller: Intel Corporation Alder Lake-N [UHD Graphics]\n",
	})
	ctx := context.Background()

	first := tr.readSysfsGPUs(ctx, root)
	if len(first) != 1 || first[0].Name != "Intel UHD Graphics" {
		t.Fatalf("first = %+v", first)
	}
	wantF(t, "first util", first[0].UtilPct, nil) // nothing to compare against yet

	// 2 s later gt0 has been idle for 1.5 s: awake 25%. The card-wide counter
	// hasn't moved (it would say 100%), and must not be read.
	clock.advance(2 * time.Second)
	writeCounter(t, root, "class/drm/card0/gt/gt0/rc6_residency_ms", 2500)
	g := tr.readSysfsGPUs(ctx, root)[0]
	wantF(t, "util", g.UtilPct, f64(25))
	wantF(t, "temp", g.TempC, nil)
	wantF(t, "power", g.PowerW, nil)
	wantU(t, "used", g.MemUsedBytes, nil)
	wantU(t, "total", g.MemTotalBytes, nil)

	var keys []string
	for k := range tr.idle {
		keys = append(keys, k)
	}
	if len(keys) != 1 || keys[0] != "0000:00:02.0:gt/gt0/rc6_residency_ms" {
		t.Fatalf("idle keys = %v", keys)
	}
}

func TestIntelI915LegacyCounter(t *testing.T) {
	root := sysFixture(t, "intel-i915-legacy")
	tr, clock := testTracker(nil)
	ctx := context.Background()
	if g := tr.readSysfsGPUs(ctx, root)[0]; g.Name != "Intel Graphics" || g.UtilPct != nil {
		t.Fatalf("first = %+v", g)
	}
	clock.advance(time.Second)
	writeCounter(t, root, "class/drm/card0/power/rc6_residency_ms", 5900)
	wantF(t, "util", tr.readSysfsGPUs(ctx, root)[0].UtilPct, f64(10))
}

func TestIntelMeteorLakeMultiGT(t *testing.T) {
	root := sysFixture(t, "intel-mtl-i915")
	tr, clock := testTracker(map[string]string{
		"0000:00:02.0": "00:02.0 VGA compatible controller: Intel Corporation Meteor Lake-P [Intel Arc Graphics] (rev 08)\n",
	})
	ctx := context.Background()
	gt0, gt1 := "class/drm/card1/gt/gt0/rc6_residency_ms", "class/drm/card1/gt/gt1/rc6_residency_ms"
	step := func(d0, d1 uint64, idle0, idle1 *uint64) *float64 {
		clock.advance(time.Second)
		*idle0 += d0
		*idle1 += d1
		writeCounter(t, root, gt0, *idle0)
		writeCounter(t, root, gt1, *idle1)
		return tr.readSysfsGPUs(ctx, root)[0].UtilPct
	}
	var i0, i1 uint64

	if g := tr.readSysfsGPUs(ctx, root)[0]; g.Name != "Intel Arc Graphics" {
		t.Fatalf("name = %q", g.Name)
	}
	// gt0 moving (50% awake), gt1 stuck at 0: gt1 hasn't proved it counts, so gt0 alone.
	wantF(t, "gt0 moving, gt1 stuck", step(500, 0, &i0, &i1), f64(50))
	// gt0 fully idle, gt1 starts counting (80% awake): the busiest GT wins.
	wantF(t, "gt0 idle, gt1 active", step(1000, 200, &i0, &i1), f64(80))
	// gt1 has now proved it counts, so a still counter means fully awake.
	wantF(t, "gt1 flat out", step(1000, 0, &i0, &i1), f64(100))
	if len(tr.idle) != 2 {
		t.Fatalf("want one counter per GT, got %v", tr.idle)
	}
}

func TestIntelArcXe(t *testing.T) {
	root := sysFixture(t, "intel-arc-xe")
	tr, clock := testTracker(map[string]string{
		"0000:03:00.0": "03:00.0 VGA compatible controller: Intel Corporation DG2 [Arc A380] (rev 05)\n",
	})
	ctx := context.Background()
	g := tr.readSysfsGPUs(ctx, root)[0]
	if g.Name != "Intel Arc A380" {
		t.Fatalf("name = %q", g.Name)
	}
	wantU(t, "total", g.MemTotalBytes, u64(6442450944)) // both tiles, both layouts
	wantU(t, "used", g.MemUsedBytes, nil)               // never used VRAM
	wantF(t, "temp", g.TempC, f64(55))                  // pkg, not vram or acpitz
	wantF(t, "power", g.PowerW, nil)
	wantF(t, "util", g.UtilPct, nil)

	clock.advance(4 * time.Second)
	writeCounter(t, root, "class/drm/card0/device/tile0/gt0/gtidle/idle_residency_ms", 4100) // 0% awake
	writeCounter(t, root, "class/drm/card0/device/tile1/gt1/gtidle/idle_residency_ms", 3100) // 25% awake
	wantF(t, "util", tr.readSysfsGPUs(ctx, root)[0].UtilPct, f64(25))
}

func TestIntelIntegratedXe(t *testing.T) {
	root := sysFixture(t, "intel-igpu-xe")
	tr, clock := testTracker(nil)
	ctx := context.Background()
	tr.readSysfsGPUs(ctx, root)
	clock.advance(time.Second)
	writeCounter(t, root, "class/drm/card0/device/tile0/gt0/gtidle/idle_residency_ms", 400)
	g := tr.readSysfsGPUs(ctx, root)[0]
	wantF(t, "util", g.UtilPct, f64(70))
	wantU(t, "total", g.MemTotalBytes, nil)
	wantF(t, "temp", g.TempC, nil)
}

func TestMixedNvidiaIntel(t *testing.T) {
	tr, _ := testTracker(nil)
	gpus := tr.readSysfsGPUs(context.Background(), filepath.Join("testdata", "sysfs", "mixed-nvidia-intel"))
	if len(gpus) != 1 || gpus[0].Name != "Intel Graphics" {
		t.Fatalf("gpus = %+v", gpus)
	}
}

func TestSysfsOrderAMDThenIntel(t *testing.T) {
	// AMD's two cards plus an Arc A380 as card7: AMD first even though the Arc has
	// more VRAM than the APU.
	root := sysFixture(t, "amd")
	arc := filepath.Join("testdata", "sysfs", "intel-arc-xe", "class", "drm", "card0")
	if err := os.CopyFS(filepath.Join(root, "class", "drm", "card7"), os.DirFS(arc)); err != nil {
		t.Fatal(err)
	}
	uevent := "DRIVER=xe\nPCI_SLOT_NAME=0000:07:00.0\n" // its own PCI slot, so not deduped
	if err := os.WriteFile(filepath.Join(root, "class", "drm", "card7", "device", "uevent"), []byte(uevent), 0o644); err != nil {
		t.Fatal(err)
	}
	tr, _ := testTracker(nil)
	gpus := tr.readSysfsGPUs(context.Background(), root)
	var names []string
	for _, g := range gpus {
		names = append(names, g.Name)
	}
	want := []string{"AMD Radeon RX 7800 XT", "AMD Radeon GPU", "Intel Graphics"}
	if len(names) != len(want) || names[0] != want[0] || names[1] != want[1] || names[2] != want[2] {
		t.Fatalf("order = %v, want %v", names, want)
	}
}

func TestObserveIdle(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	at := func(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

	t.Run("startup flat out, later idle", func(t *testing.T) {
		tr, _ := testTracker(nil)
		if _, ok := tr.observeIdle("k", 1000, at(0)); ok {
			t.Fatal("first reading used")
		}
		// Busy for 10 s: the counter doesn't move, which can't be told apart from a
		// stuck counter, so nothing is reported, but the baseline still moves on.
		if _, ok := tr.observeIdle("k", 1000, at(10)); ok {
			t.Fatal("unproven counter used")
		}
		// Then 1 s with 0.9 s idle: 10% awake for that second, not averaged with the
		// 10 busy seconds before it.
		busy, ok := tr.observeIdle("k", 1900, at(11))
		if !ok || busy != 10 {
			t.Fatalf("busy = %v, %v; want 10", busy, ok)
		}
	})

	t.Run("counter goes backwards", func(t *testing.T) {
		tr, _ := testTracker(nil)
		tr.observeIdle("k", 5000, at(0))
		tr.observeIdle("k", 5500, at(1))
		if _, ok := tr.observeIdle("k", 100, at(2)); ok {
			t.Fatal("regression used")
		}
		busy, ok := tr.observeIdle("k", 600, at(3)) // new baseline: 0.5 s idle of 1 s
		if !ok || busy != 50 {
			t.Fatalf("busy = %v, %v; want 50", busy, ok)
		}
	})

	t.Run("idle longer than wall time (suspend)", func(t *testing.T) {
		tr, _ := testTracker(nil)
		tr.observeIdle("k", 0, at(0))
		busy, ok := tr.observeIdle("k", 60_000, at(1))
		if !ok || busy != 0 {
			t.Fatalf("busy = %v, %v; want 0", busy, ok)
		}
	})

	t.Run("no time passed", func(t *testing.T) {
		tr, _ := testTracker(nil)
		tr.observeIdle("k", 0, at(5))
		if _, ok := tr.observeIdle("k", 10, at(5)); ok {
			t.Fatal("zero wall time used")
		}
		if _, ok := tr.observeIdle("k", 20, at(4)); ok {
			t.Fatal("negative wall time used")
		}
	})

	t.Run("pruned when the card goes", func(t *testing.T) {
		tr, _ := testTracker(nil)
		tr.observeIdle("a", 0, at(0))
		tr.observeIdle("b", 0, at(0))
		tr.pruneIdle(map[string]bool{"b": true})
		if _, ok := tr.idle["a"]; ok || len(tr.idle) != 1 {
			t.Fatalf("idle = %v", tr.idle)
		}
	})
}

func TestResolveNameCaching(t *testing.T) {
	card := drmCard{driver: "i915", slot: "0000:00:02.0", devDir: "/nonexistent"}
	ctx := context.Background()

	tr, _ := testTracker(nil)
	calls := 0
	tr.lspci = func(context.Context, string) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("signal: killed") // timed out
		}
		return "00:02.0 VGA compatible controller: Intel Corporation Alder Lake-N [UHD Graphics]", nil
	}
	if got := tr.resolveName(ctx, card, "Intel", "Intel Graphics"); got != "Intel Graphics" {
		t.Fatalf("after timeout = %q", got)
	}
	if got := tr.resolveName(ctx, card, "Intel", "Intel Graphics"); got != "Intel UHD Graphics" {
		t.Fatalf("retry = %q", got)
	}
	tr.resolveName(ctx, card, "Intel", "Intel Graphics")
	if calls != 2 {
		t.Fatalf("lspci ran %d times, want 2 (then cached)", calls)
	}

	// No lspci at all: the fallback is final.
	tr2, _ := testTracker(nil)
	calls = 0
	tr2.lspci = func(context.Context, string) (string, error) { calls++; return "", errLspciMissing }
	tr2.resolveName(ctx, card, "Intel", "Intel Graphics")
	tr2.resolveName(ctx, card, "Intel", "Intel Graphics")
	if calls != 1 {
		t.Fatalf("lspci ran %d times, want 1", calls)
	}
}

func TestParseLspciGPUName(t *testing.T) {
	cases := []struct{ line, vendor, want string }{
		{"00:02.0 VGA compatible controller: Intel Corporation Alder Lake-N [UHD Graphics]", "Intel", "Intel UHD Graphics"},
		{"03:00.0 VGA compatible controller: Intel Corporation DG2 [Arc A380] (rev 05)", "Intel", "Intel Arc A380"},
		{"00:02.0 VGA compatible controller: Intel Corporation Meteor Lake-P [Intel Arc Graphics] (rev 08)", "Intel", "Intel Arc Graphics"},
		{"00:02.0 VGA compatible controller: Intel Corporation UHD Graphics 630 (Desktop) (rev 00)", "Intel", "Intel UHD Graphics 630 (Desktop)"},
		{"0001:00:02.0 VGA compatible controller: Intel Corporation HD Graphics 530 (rev 06)", "Intel", "Intel HD Graphics 530"},
		{"0001:00:02.0 Display controller: Intel Corporation Raptor Lake-S GT1 [UHD Graphics 770] (rev 04)", "Intel", "Intel UHD Graphics 770"},
		{"0e:00.0 VGA compatible controller: Advanced Micro Devices, Inc. [AMD/ATI] Raphael (rev c5)", "AMD", "AMD Raphael"},
		{"03:00.0 VGA compatible controller: Advanced Micro Devices, Inc. [AMD/ATI] Navi 32 [Radeon RX 7700 XT / 7800 XT] (rev c8)", "AMD", "AMD Radeon RX 7700 XT / 7800 XT"},
		{"03:00.0 Display controller: Advanced Micro Devices, Inc. [AMD/ATI] Aqua Vanjaram [Instinct MI300X]", "AMD", "AMD Instinct MI300X"},
		{"", "Intel", ""},
	}
	for _, tc := range cases {
		if got := parseLspciGPUName(tc.line, tc.vendor); got != tc.want {
			t.Errorf("parseLspciGPUName(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestParseUeventFieldIsExact(t *testing.T) {
	uevent := "DRIVER=xen-drmfront\nPCI_SLOT_NAME=0000:00:02.0\n"
	if got := parseUeventField(uevent, "DRIVER"); got != "xen-drmfront" {
		t.Fatalf("DRIVER = %q", got)
	}
	if got := parseUeventField(uevent, "PCI"); got != "" {
		t.Fatalf("partial key matched: %q", got)
	}
}

// TestLiveSysfsGPUs reads this machine's real /sys/class/drm. Opt in with
// ORMO_LIVE_GPU=1; it only logs what it finds and checks it's well-formed.
func TestLiveSysfsGPUs(t *testing.T) {
	if os.Getenv("ORMO_LIVE_GPU") == "" {
		t.Skip("set ORMO_LIVE_GPU=1 to read this machine's GPUs")
	}
	c := &Collector{}
	ctx := context.Background()
	c.gpuState().readSysfsGPUs(ctx, "/sys")
	time.Sleep(1500 * time.Millisecond)
	gpus := sanitiseGPUs(c.gpuState().readSysfsGPUs(ctx, "/sys"))
	for _, g := range gpus {
		b, err := json.Marshal(g)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s", b)
	}
	cards := cardNames(readDRMCards("/sys"))
	sort.Strings(cards)
	t.Logf("cards: %v", cards)
	if len(gpus) != len(cards) {
		t.Fatalf("%d GPUs for %d cards", len(gpus), len(cards))
	}
}
