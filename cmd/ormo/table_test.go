package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestTableAlignment(t *testing.T) {
	table := newTable("NAME", "CPU", "GROUP")
	table.add("東京", "3%", "Lab")
	table.add("Cafe\u0301", "100%", "—")
	var out bytes.Buffer
	if err := table.write(&out, 1); err != nil {
		t.Fatal(err)
	}
	want := "NAME │  CPU │ GROUP\n─────┼──────┼──────\n東京 │   3% │ Lab\nCafe\u0301 │ 100% │ —\n"
	if out.String() != want {
		t.Errorf("unexpected table:\n%s", out.String())
	}
}

func TestTableFitsNarrowTerminal(t *testing.T) {
	table := newTable("NAME", "CPU")
	table.add("Mac Mini 東京 lab", "100%")
	var out bytes.Buffer
	if err := table.render(&out, 16, []int{1}, false); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if uniseg.StringWidth(line) > 16 {
			t.Fatalf("line exceeds terminal: %q", line)
		}
	}
	if !strings.Contains(out.String(), "…") || !strings.Contains(out.String(), "100%") {
		t.Fatalf("unexpected compact table: %q", out.String())
	}
	out.Reset()
	if err := table.write(&out, 1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Mac Mini 東京 lab") {
		t.Fatal("piped table clipped the machine name")
	}
}

func TestStatusColorOnlyAffectsStatusCells(t *testing.T) {
	table := newTable("NAME", "STATUS")
	table.addRow(1, "online", "offline")
	table.addRow(1, "offline", "online")
	table.addRow(1, "new", "pending")
	var colored, plain bytes.Buffer
	if err := table.render(&colored, 80, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := table.write(&plain); err != nil {
		t.Fatal(err)
	}
	want := "NAME    │ STATUS\n────────┼────────\nonline  │ \x1b[31moffline\x1b[39m\noffline │ \x1b[32monline\x1b[39m\nnew     │ \x1b[38;5;166mpending\x1b[39m\n"
	if colored.String() != want {
		t.Errorf("unexpected colors: %q", colored.String())
	}
	stripped := strings.NewReplacer("\x1b[31m", "", "\x1b[32m", "", "\x1b[38;5;166m", "", "\x1b[39m", "").Replace(want)
	if plain.String() != stripped {
		t.Errorf("piped table mismatch: %q", plain.String())
	}
}
