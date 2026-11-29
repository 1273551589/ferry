package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// progress renders transfer progress.
//
// Two modes exist because a pipe is not a terminal: a TTY gets one line that is
// redrawn in place, and a log gets one line per interval so the output stays
// greppable. Writing carriage returns into a file produces garbage, which is why
// the mode is decided by an actual isatty check rather than a flag.
type progress struct {
	w        io.Writer
	isTTY    bool
	total    int64
	done     int64
	label    string
	start    time.Time
	lastDraw time.Time
	lastLen  int
	mu       sync.Mutex
	// json, when set, switches to NDJSON progress records instead of bars.
	json bool
}

func newProgress(w io.Writer, total int64, label string, jsonOut bool) *progress {
	f, ok := w.(*os.File)
	return &progress{
		w:     w,
		isTTY: ok && term.IsTerminal(int(f.Fd())),
		total: total,
		label: label,
		start: time.Now(),
		json:  jsonOut,
	}
}

// update records progress. It redraws at most 4 times a second on a TTY and once
// a second otherwise, so a fast transfer does not spend its time formatting.
func (p *progress) update(done int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = done
	now := time.Now()
	interval := time.Second
	if p.isTTY {
		interval = 250 * time.Millisecond
	}
	if now.Sub(p.lastDraw) < interval && done < p.total {
		return
	}
	p.lastDraw = now
	p.draw()
}

func (p *progress) draw() {
	elapsed := time.Since(p.start)
	var speed float64
	if s := elapsed.Seconds(); s > 0 {
		speed = float64(p.done) / s
	}
	if p.json {
		fmt.Fprintf(p.w, `{"done":%d,"total":%d,"speed":%.0f,"file":%q}`+"\n",
			p.done, p.total, speed, p.label)
		return
	}
	line := p.format(speed)
	if !p.isTTY {
		fmt.Fprintln(p.w, line)
		return
	}
	// Pad to overwrite whatever the previous, longer line left behind.
	pad := ""
	if n := p.lastLen - len(line); n > 0 {
		pad = strings.Repeat(" ", n)
	}
	fmt.Fprintf(p.w, "\r%s%s", line, pad)
	p.lastLen = len(line)
}

func (p *progress) format(speed float64) string {
	if p.total <= 0 {
		return fmt.Sprintf("%s  %s  %s/s", p.label, humanBytes(p.done), humanBytes(int64(speed)))
	}
	frac := float64(p.done) / float64(p.total)
	if frac > 1 {
		frac = 1
	}
	const width = 24
	filled := int(frac * width)
	bar := strings.Repeat("#", filled) + strings.Repeat("-", width-filled)
	eta := ""
	if speed > 1 && p.done < p.total {
		remain := float64(p.total-p.done) / speed
		eta = "  eta " + humanDuration(time.Duration(remain)*time.Second)
	}
	return fmt.Sprintf("%s [%s] %3.0f%%  %s/%s  %s/s%s",
		truncate(p.label, 24), bar, frac*100,
		humanBytes(p.done), humanBytes(p.total), humanBytes(int64(speed)), eta)
}

// finish draws the final state and ends the TTY line.
func (p *progress) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = p.total
	p.draw()
	if p.isTTY && !p.json {
		fmt.Fprintln(p.w)
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func humanDuration(d time.Duration) string {
	if d < time.Second {
		return "0s"
	}
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// truncate shortens s to at most n bytes, keeping the end (the filename part is
// more informative than the directory).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 3 {
		return s[:n]
	}
	return "..." + s[len(s)-(n-3):]
}
