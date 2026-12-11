package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

type retryableRefresh struct{ error }

func (e retryableRefresh) Unwrap() error { return e.error }

func watchStatus(ctx context.Context, out io.Writer, interval time.Duration, refresh func() (statusSnapshot, error)) error {
	file, ok := out.(*os.File)
	interactive := ok && term.IsTerminal(int(file.Fd())) && os.Getenv("TERM") != "dumb"
	if interactive {
		defer io.WriteString(out, "\x1b[?25h\x1b[?1049l")
		if _, err := io.WriteString(out, "\x1b[?1049h\x1b[?25l"); err != nil {
			return err
		}
	}
	var last statusSnapshot
	var updated time.Time
	for ctx.Err() == nil {
		next, err := refresh()
		if ctx.Err() != nil {
			break
		}
		var transient retryableRefresh
		if err != nil && !errors.As(err, &transient) {
			return err
		}
		if err == nil {
			last = next
			updated = time.Now()
		}
		var message string
		switch {
		case updated.IsZero():
			message = "Waiting for first refresh"
		case err != nil:
			message = "STALE · Last updated " + updated.Format(time.TimeOnly)
		default:
			message = "Updated " + updated.Format(time.TimeOnly)
		}
		if err != nil {
			message += " · " + terminalText(err.Error())
		}
		message += fmt.Sprintf(" · Refresh every %s · Ctrl+C to exit", interval)
		if err := drawStatus(out, file, interactive, message, last, !updated.IsZero()); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
	return nil
}

func watchStatusJSON(ctx context.Context, out, errOut io.Writer, interval time.Duration, refresh func() (statusSnapshot, error)) error {
	for ctx.Err() == nil {
		next, err := refresh()
		if ctx.Err() != nil {
			break
		}
		var transient retryableRefresh
		if err != nil && !errors.As(err, &transient) {
			return err
		}
		if err != nil {
			if errOut != nil {
				fmt.Fprintf(errOut, "ormo: refresh failed (retrying in %s): %s\n", interval, terminalText(err.Error()))
			}
		} else {
			if err := next.writeJSON(out, true); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
	return nil
}

// Buffer the complete frame before replacing the previous one. Tables use the
// destination's descriptor to retain their normal width and colour handling.
type terminalFrame struct {
	strings.Builder
	fd uintptr
}

func (f *terminalFrame) Fd() uintptr { return f.fd }

func drawStatus(out io.Writer, file *os.File, interactive bool, message string, last statusSnapshot, hasSnapshot bool) error {
	if !interactive {
		if _, err := fmt.Fprintln(out, message); err != nil {
			return err
		}
		if hasSnapshot {
			if err := last.write(out); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintln(out)
		return err
	}
	frame := terminalFrame{fd: file.Fd()}
	width, height, _ := term.GetSize(int(frame.fd))
	if width > 0 {
		message = fitCell(message, width)
	}
	fmt.Fprintln(&frame, message)
	if hasSnapshot {
		if err := last.write(&frame); err != nil {
			return err
		}
	}
	body := strings.TrimSuffix(frame.String(), "\n")
	lines := strings.Split(body, "\n")
	if height > 1 && len(lines) > height {
		lines = lines[:height]
		lines[height-1] = "… Resize for more rows"
		if width > 0 {
			lines[height-1] = fitCell(lines[height-1], width)
		}
		body = strings.Join(lines, "\n")
	}
	_, err := io.WriteString(out, "\x1b[H\x1b[2J"+body)
	return err
}
