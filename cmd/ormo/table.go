package main

import (
	"io"
	"os"
	"slices"
	"strings"

	"github.com/rivo/uniseg"
	"golang.org/x/term"
)

// Headers are always visible. Numeric columns keep their full width, while long
// text cells can be shortened to fit the terminal. Pipes retain the full values.
type textTable struct {
	headers []string
	rows    []tableRow
}

type tableRow struct {
	cells        []string
	statusColumn int // -1 for ordinary rows
}

func newTable(headers ...string) *textTable { return &textTable{headers: headers} }

func (t *textTable) add(cells ...string) {
	t.addRow(-1, cells...)
}

func (t *textTable) addRow(statusColumn int, cells ...string) {
	for i := range cells {
		cells[i] = terminalText(cells[i])
	}
	t.rows = append(t.rows, tableRow{cells: cells, statusColumn: statusColumn})
}

func (t *textTable) write(out io.Writer, rightAligned ...int) error {
	width := 0
	color := false
	if f, ok := out.(interface{ Fd() uintptr }); ok {
		fd := int(f.Fd())
		width, _, _ = term.GetSize(fd)
		color = term.IsTerminal(fd) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	}
	return t.render(out, width, rightAligned, color)
}

func (t *textTable) render(out io.Writer, limit int, rightAligned []int, color bool) error {
	widths := make([]int, len(t.headers))
	minimum := make([]int, len(t.headers))
	divider, crossing := " │ ", "─┼─"
	total := 3 * (len(widths) - 1)
	for col, header := range t.headers {
		minimum[col] = uniseg.StringWidth(header)
		widths[col] = minimum[col]
		for _, row := range t.rows {
			widths[col] = max(widths[col], uniseg.StringWidth(row.cells[col]))
		}
		if slices.Contains(rightAligned, col) {
			minimum[col] = widths[col]
		}
		if limit > 0 {
			widths[col] = max(minimum[col], min(widths[col], limit))
		}
		total += widths[col]
	}
	// Reclaim decorative padding before shortening names on a narrow terminal.
	if limit > 0 && total > limit {
		divider, crossing = "│", "┼"
		total -= 2 * (len(widths) - 1)
	}
	for limit > 0 && total > limit {
		widest := -1
		for i, width := range widths {
			if width > minimum[i] && (widest < 0 || width > widths[widest]) {
				widest = i
			}
		}
		if widest == -1 {
			break
		}
		widths[widest]--
		total--
	}

	var b strings.Builder
	line := func(cells []string, statusColumn int) {
		for i, cell := range cells {
			if i > 0 {
				b.WriteString(divider)
			}
			cell = fitCell(cell, widths[i])
			padding := strings.Repeat(" ", widths[i]-uniseg.StringWidth(cell))
			right := slices.Contains(rightAligned, i)
			if right {
				b.WriteString(padding)
			}
			if color && i == statusColumn {
				switch cells[i] {
				case "online", "healthy", "recovered":
					cell = "\x1b[32m" + cell + "\x1b[39m"
				case "offline", "critical", "unhealthy":
					cell = "\x1b[31m" + cell + "\x1b[39m"
				case "pending", "warning", "starting":
					cell = "\x1b[38;5;166m" + cell + "\x1b[39m" // Burnt orange.
				}
			}
			b.WriteString(cell)
			if !right && i < len(cells)-1 {
				b.WriteString(padding)
			}
		}
		b.WriteByte('\n')
	}
	line(t.headers, -1)
	for i, width := range widths {
		if i > 0 {
			b.WriteString(crossing)
		}
		b.WriteString(strings.Repeat("─", width))
	}
	b.WriteByte('\n')
	for _, row := range t.rows {
		line(row.cells, row.statusColumn)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func fitCell(value string, width int) string {
	if uniseg.StringWidth(value) <= width {
		return value
	}
	used, end := 0, 0
	clusters := uniseg.NewGraphemes(value)
	for clusters.Next() {
		used += clusters.Width()
		if used >= width {
			break
		}
		_, end = clusters.Positions()
	}
	return value[:end] + "…"
}
