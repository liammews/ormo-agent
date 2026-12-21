package main

// Linux GPU reading from sysfs (AMD amdgpu, Intel i915 and xe). Untagged so the
// parsing and the utilisation maths are tested by `go test` on any OS; only
// collect_linux.go calls it at run time.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxGPUs = 8

// errLspciMissing means lspci isn't installed, so a fallback name is final. Any
// other lookup error (a timeout, say) is treated as transient and retried later.
var errLspciMissing = errors.New("lspci not installed")

// gpuTracker holds the GPU state that lives between heartbeats: Intel idle
// counters, cached names, and the injectable clock and lspci lookup tests use.
// One per Collector, so tests never share it.
type gpuTracker struct {
	mu    sync.Mutex
	now   func() time.Time
	lspci func(ctx context.Context, slot string) (string, error)
	names map[string]string
	idle  map[string]*idleCounter
}

// idleCounter is one Intel GT's last idle-residency reading.
type idleCounter struct {
	idleMs     uint64
	at         time.Time
	seenMoving bool
}

func newGPUTracker() *gpuTracker {
	return &gpuTracker{
		now:   time.Now, // carries a monotonic reading, so Sub ignores wall-clock jumps
		lspci: runLspci,
		names: map[string]string{},
		idle:  map[string]*idleCounter{},
	}
}

func runLspci(ctx context.Context, slot string) (string, error) {
	path, err := exec.LookPath("lspci")
	if err != nil || path == "" {
		return "", errLspciMissing
	}
	cctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	raw, err := exec.CommandContext(cctx, path, "-s", slot).Output()
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// drmCard is one GPU under /sys/class/drm: cardDir is class/drm/cardN, devDir its
// device/ (the PCI device).
type drmCard struct {
	cardDir string
	devDir  string
	driver  string
	slot    string
	num     int
}

// readDRMCards lists the amdgpu, i915 and xe GPUs under sysRoot, one per PCI device.
// NVIDIA cards are skipped (nvidia-smi reports those), as are SR-IOV virtual
// functions, which would count the same silicon twice.
func readDRMCards(sysRoot string) []drmCard {
	drmDir := filepath.Join(sysRoot, "class", "drm")
	entries, err := os.ReadDir(drmDir)
	if err != nil {
		return nil
	}
	var cards []drmCard
	for _, e := range entries {
		num, ok := cardNumber(e.Name())
		if !ok {
			continue // connectors (card0-HDMI-A-1), renderD128, version
		}
		cardDir := filepath.Join(drmDir, e.Name())
		devDir := filepath.Join(cardDir, "device")
		raw, err := os.ReadFile(filepath.Join(devDir, "uevent"))
		if err != nil {
			continue
		}
		uevent := string(raw)
		driver := parseUeventField(uevent, "DRIVER")
		vendor := strings.ToLower(readTrimmed(filepath.Join(devDir, "vendor")))
		if vendor == "0x10de" || driver == "nvidia" || driver == "nouveau" {
			continue
		}
		switch driver {
		case "amdgpu", "i915", "xe":
		default:
			continue
		}
		if _, err := os.Lstat(filepath.Join(devDir, "physfn")); err == nil {
			continue
		}
		cards = append(cards, drmCard{
			cardDir: cardDir,
			devDir:  devDir,
			driver:  driver,
			slot:    parseUeventField(uevent, "PCI_SLOT_NAME"),
			num:     num,
		})
	}
	sort.SliceStable(cards, func(i, j int) bool { return cards[i].num < cards[j].num })

	seen := map[string]bool{}
	out := cards[:0]
	for _, c := range cards {
		key := c.slot
		if key == "" {
			key = c.devDir
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	return out
}

// cardNumber accepts exactly "card<digits>".
func cardNumber(name string) (int, bool) {
	digits, ok := strings.CutPrefix(name, "card")
	if !ok || digits == "" {
		return 0, false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil
}

// readSysfsGPUs reads AMD GPUs, then Intel ones, each largest VRAM first, so the
// primary GPU stays what older agents reported. NVIDIA GPUs come from nvidia-smi.
func (t *gpuTracker) readSysfsGPUs(ctx context.Context, sysRoot string) []GPUSample {
	var amd, intel []GPUSample
	live := map[string]bool{}
	for _, card := range readDRMCards(sysRoot) {
		switch card.driver {
		case "amdgpu":
			amd = append(amd, t.readAMDCard(ctx, card))
		case "i915", "xe":
			intel = append(intel, t.readIntelCard(ctx, card, live))
		}
	}
	t.pruneIdle(live)
	byVRAM := func(s []GPUSample) {
		sort.SliceStable(s, func(i, j int) bool { return memTotal(s[i]) > memTotal(s[j]) })
	}
	byVRAM(amd)
	byVRAM(intel)
	out := append(amd, intel...)
	if len(out) > maxGPUs {
		out = out[:maxGPUs]
	}
	return out
}

func memTotal(g GPUSample) uint64 {
	if g.MemTotalBytes == nil {
		return 0
	}
	return *g.MemTotalBytes
}

func (t *gpuTracker) readAMDCard(ctx context.Context, card drmCard) GPUSample {
	dir := card.devDir
	sample := GPUSample{Name: t.resolveName(ctx, card, "AMD", "AMD Radeon GPU")}

	if util, ok := readFloatFile(filepath.Join(dir, "gpu_busy_percent")); ok {
		val := clampPct(util)
		sample.UtilPct = &val
	}
	if used, ok := readUintFile(filepath.Join(dir, "mem_info_vram_used")); ok {
		sample.MemUsedBytes = &used
	}
	if total, ok := readUintFile(filepath.Join(dir, "mem_info_vram_total")); ok && total > 0 {
		sample.MemTotalBytes = &total
	}

	hwmons, _ := filepath.Glob(filepath.Join(dir, "hwmon", "hwmon*"))
	for _, hw := range hwmons {
		if sample.TempC == nil {
			if milliC, ok := readFloatFile(filepath.Join(hw, "temp1_input")); ok && milliC > 0 && milliC < 130000 {
				v := round2(milliC / 1000.0)
				sample.TempC = &v
			}
		}
		// On an APU (Ryzen with Radeon graphics) amdgpu's power reading is the PPT,
		// the whole package's power, CPU cores included, not the GPU's alone. It is
		// reported as-is; the ingest side labels it.
		if sample.PowerW == nil {
			if microW, ok := readFloatFile(filepath.Join(hw, "power1_average")); ok && microW >= 0 {
				v := round2(microW / 1_000_000.0)
				sample.PowerW = &v
			} else if microW, ok := readFloatFile(filepath.Join(hw, "power1_input")); ok && microW >= 0 {
				v := round2(microW / 1_000_000.0)
				sample.PowerW = &v
			}
		}
	}
	return sample
}

// readIntelCard reads an i915 or xe GPU. Utilisation is "GPU awake %": the share
// of time since the last heartbeat that the GPU wasn't in its idle state (RC6 on
// i915, gt-idle on xe), from counters any user can read. Power is left out: Intel
// only exposes it through root-only RAPL or perf counters. Memory and temperature
// are only read on xe discrete cards (Arc); integrated GPUs share system RAM.
func (t *gpuTracker) readIntelCard(ctx context.Context, card drmCard, live map[string]bool) GPUSample {
	sample := GPUSample{Name: t.resolveName(ctx, card, "Intel", "Intel Graphics")}

	if busy, ok := t.intelBusy(card, live); ok {
		sample.UtilPct = &busy
	}
	if card.driver == "xe" {
		if total := xeVRAMTotal(card.devDir); total > 0 {
			sample.MemTotalBytes = &total
			if temp, ok := xePackageTemp(card.devDir); ok {
				sample.TempC = &temp
			}
		}
	}
	return sample
}

// intelIdleCounters lists a card's per-GT idle-residency files, in milliseconds.
func intelIdleCounters(card drmCard) []string {
	if card.driver == "xe" {
		files, _ := filepath.Glob(filepath.Join(card.devDir, "tile*", "gt*", "gtidle", "idle_residency_ms"))
		return files
	}
	files, _ := filepath.Glob(filepath.Join(card.cardDir, "gt", "gt*", "rc6_residency_ms"))
	if len(files) == 0 {
		// Older kernels only have the card-wide counter.
		if p := filepath.Join(card.cardDir, "power", "rc6_residency_ms"); fileExists(p) {
			files = []string{p}
		}
	}
	return files
}

// intelBusy is the busiest GT's awake %, or false when no GT has a usable reading yet.
func (t *gpuTracker) intelBusy(card drmCard, live map[string]bool) (float64, bool) {
	now := t.now()
	best, found := 0.0, false
	for _, path := range intelIdleCounters(card) {
		idleMs, ok := readUintFile(path)
		if !ok {
			continue
		}
		rel, err := filepath.Rel(card.cardDir, path)
		if err != nil {
			rel = path
		}
		slot := card.slot
		if slot == "" {
			slot = card.devDir
		}
		key := slot + ":" + rel
		live[key] = true
		if busy, ok := t.observeIdle(key, idleMs, now); ok {
			if !found || busy > best {
				best = busy
			}
			found = true
		}
	}
	return best, found
}

// observeIdle records one idle-residency reading and returns the awake % since the
// previous one: 100 - idle time / wall time. It returns false on the first reading,
// when the counter went backwards (driver reload; the baseline restarts), when no
// time has passed, and until the counter has been seen to move at all: a counter
// stuck at its first value looks exactly like a GPU that's 100% busy, and some
// firmware never updates it, so a GT must prove it counts before it's believed.
func (t *gpuTracker) observeIdle(key string, idleMs uint64, now time.Time) (float64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, ok := t.idle[key]
	if !ok {
		t.idle[key] = &idleCounter{idleMs: idleMs, at: now}
		return 0, false
	}
	if idleMs < prev.idleMs {
		prev.idleMs, prev.at = idleMs, now
		return 0, false
	}
	wall := now.Sub(prev.at)
	if wall <= 0 {
		return 0, false
	}
	deltaIdle := idleMs - prev.idleMs
	if deltaIdle > 0 {
		prev.seenMoving = true
	}
	// Advance even when the reading isn't used, so a GT that started busy and has
	// since gone idle is judged on the latest interval only.
	prev.idleMs, prev.at = idleMs, now
	if !prev.seenMoving {
		return 0, false
	}
	wallMs := float64(wall) / float64(time.Millisecond)
	// Idle longer than wall time (a suspend in between) clamps to 0%.
	return clampPct(100 - float64(deltaIdle)/wallMs*100), true
}

// pruneIdle forgets counters for GTs that weren't read this time (a card removed).
func (t *gpuTracker) pruneIdle(live map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k := range t.idle {
		if !live[k] {
			delete(t.idle, k)
		}
	}
}

// xeVRAMTotal sums an xe card's per-tile VRAM. Integrated GPUs have none, so 0.
func xeVRAMTotal(devDir string) uint64 {
	var total uint64
	tiles, _ := filepath.Glob(filepath.Join(devDir, "tile*"))
	for _, tile := range tiles {
		if v, ok := readUintFile(filepath.Join(tile, "memory", "physical_vram_size_bytes")); ok {
			total += v
		} else if v, ok := readUintFile(filepath.Join(tile, "physical_vram_size_bytes")); ok {
			total += v
		}
	}
	return total
}

// xePackageTemp reads the "pkg" sensor of an xe card's hwmon, in °C. The first
// sensor is often VRAM, so labels decide; temp1 is only used when there are none.
func xePackageTemp(devDir string) (float64, bool) {
	hwmons, _ := filepath.Glob(filepath.Join(devDir, "hwmon", "hwmon*"))
	for _, hw := range hwmons {
		if readTrimmed(filepath.Join(hw, "name")) != "xe" {
			continue
		}
		labels, _ := filepath.Glob(filepath.Join(hw, "temp*_label"))
		var input string
		if len(labels) == 0 {
			input = filepath.Join(hw, "temp1_input")
		}
		for _, l := range labels {
			if strings.EqualFold(readTrimmed(l), "pkg") {
				input = strings.TrimSuffix(l, "_label") + "_input"
				break
			}
		}
		if input == "" {
			continue
		}
		if milliC, ok := readFloatFile(input); ok && milliC > 0 && milliC <= 130000 {
			return round2(milliC / 1000.0), true
		}
	}
	return 0, false
}

// resolveName names a card from product_name (AMD) or lspci, caching the answer.
// A fallback name is only cached when lspci isn't installed or had nothing to say,
// never after a timeout, so a slow first boot doesn't stick the card with it.
func (t *gpuTracker) resolveName(ctx context.Context, card drmCard, vendor, fallback string) string {
	key := card.slot
	if key == "" {
		key = card.devDir
	}
	t.mu.Lock()
	cached, ok := t.names[key]
	t.mu.Unlock()
	if ok {
		return cached
	}

	name, final := "", true
	if card.driver == "amdgpu" {
		name = readTrimmed(filepath.Join(card.devDir, "product_name"))
	}
	if name == "" && card.slot != "" {
		raw, err := t.lspci(ctx, card.slot)
		switch {
		case err == nil:
			name = parseLspciGPUName(raw, vendor)
		case !errors.Is(err, errLspciMissing):
			final = false
		}
	}
	if name == "" {
		name = fallback
		if !final {
			return name
		}
	}
	t.mu.Lock()
	t.names[key] = name
	t.mu.Unlock()
	return name
}

// lspciVendors shortens lspci's vendor names in the unbracketed fallback.
var lspciVendors = strings.NewReplacer(
	"Advanced Micro Devices, Inc. [AMD/ATI]", "AMD",
	"Advanced Micro Devices, Inc.", "AMD",
	"Intel Corporation", "Intel",
)

// parseLspciGPUName turns an `lspci -s <slot>` line into a GPU name, e.g.
// "03:00.0 VGA compatible controller: Advanced Micro Devices, Inc. [AMD/ATI] Navi 32 [Radeon RX 7700 XT / 7800 XT] (rev c8)"
// gives "AMD Radeon RX 7700 XT / 7800 XT". vendor ("AMD", "Intel") prefixes the
// marketing name in brackets unless it already starts with it.
func parseLspciGPUName(line, vendor string) string {
	line = strings.TrimSpace(line)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if line == "" {
		return ""
	}
	// Everything after the class ("VGA compatible controller: "). Splitting on ": "
	// rather than ":" copes with PCI domains such as "0001:00:02.0".
	desc := line
	if _, rest, ok := strings.Cut(line, ": "); ok {
		desc = strings.TrimSpace(rest)
	}
	desc = stripRev(desc)

	lastOpen := strings.LastIndex(desc, "[")
	lastClose := strings.LastIndex(desc, "]")
	if lastOpen >= 0 && lastClose > lastOpen {
		inner := strings.TrimSpace(desc[lastOpen+1 : lastClose])
		if inner != "" && !strings.EqualFold(inner, "AMD/ATI") {
			if vendor == "" || strings.HasPrefix(strings.ToLower(inner), strings.ToLower(vendor)) {
				return inner
			}
			return vendor + " " + inner
		}
	}
	return strings.TrimSpace(lspciVendors.Replace(desc))
}

// stripRev drops a trailing " (rev xx)".
func stripRev(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, " (rev "); i >= 0 && strings.HasSuffix(s, ")") {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func parseUeventField(uevent, key string) string {
	prefix := key + "="
	for _, line := range strings.Split(uevent, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func readTrimmed(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readUintFile(path string) (uint64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readFloatFile(path string) (float64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
