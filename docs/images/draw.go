//go:build ignore

// draw runs `sr status` and `sr plot` on invented accounts and writes what they
// print as SVG files, one light and one dark for each. draw.sh runs it.
package main

import (
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type object = map[string]any

const (
	day  = 24 * time.Hour
	week = 7 * day
)

func window(name string, usedPercent int, length, rolls time.Duration) object {
	return object{"Name": name, "UsedPercent": usedPercent,
		"LimitWindowSeconds": int(length.Seconds()), "ResetAfterSeconds": int(rolls.Seconds())}
}

// account is one row of the daemon's /_subrouter/usage-status.
func account(provider, id, plan, verdict string, resets int, windows ...object) object {
	return object{
		"id": id, "email": id, "provider": provider, "plan_type": plan,
		"auth_mode": "oauth", "source": "server", "auth_checked": true, "auth_valid": true,
		"windows": windows,
		"complimentary_reset": object{"known": true, "eligible": true, "remaining": resets, "total": 1,
			"expires_at": time.Now().Add(24 * day).UTC().Format(time.RFC3339)},
		"normalized": object{"fresh": true, "usable": true, "new_session": object{
			"eligible": verdict != "exhausted", "reason": verdict, "live_sessions": 2, "allowed_sessions": 5}},
	}
}

func claude(name, verdict string, used, usedFable, resets int, rolls time.Duration) object {
	fable := window("oauth-apps-weekly", usedFable, week, rolls)
	fable["Feature"] = "claude-fable"
	return account("claude", name, "max 20x", verdict, resets, window("7d", used, week, rolls), fable)
}

func codex(name string, used, usedShort, resets int, rolls time.Duration) object {
	return account("codex", name, "plus", "eligible", resets,
		window("primary", usedShort, 5*time.Hour, 2*time.Hour), window("secondary", used, week, rolls))
}

func accounts() []object {
	pool := []object{
		claude("lab@example.com", "eligible", 4, 7, 1, 6*day+4*time.Hour),
		claude("work@example.com", "eligible", 42, 59, 0, 3*day+20*time.Hour),
		claude("home@example.com", "exhausted", 100, 88, 1, 2*day+2*time.Hour),
		claude("side@example.com", "burndown", 69, 36, 0, 17*time.Hour),
		codex("dev@example.com", 26, 12, 0, 5*day+time.Hour),
		codex("play@example.com", 78, 0, 2, day+9*time.Hour),
	}
	pool[1]["active"], pool[4]["active"] = true, true
	return pool
}

func main() {
	log.SetFlags(0)
	if len(os.Args) != 3 {
		log.Fatal("usage: draw <sr binary> <output folder>; see draw.sh")
	}
	sr, out := os.Args[1], os.Args[2]
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_subrouter/usage-status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		check(json.NewEncoder(w).Encode(accounts()))
	}))
	defer daemon.Close()

	// `sr plot` reads this machine's daemon. `sr status` reads this machine's
	// own logins, and there are none, so it gets the accounts from a registered
	// server. The picture leaves out the lines that say so.
	page := run(sr, daemon.URL, false, "plot")
	draw(out, "plot", "sr plot", page)
	page = run(sr, daemon.URL, true, "status")
	first := slices.IndexFunc(page, func(line string) bool { return strings.Contains(line, "% left") })
	if first < 0 {
		log.Fatalf("sr status printed no table:\n%s", strings.Join(page, "\n"))
	}
	draw(out, "status", "sr status", page[first:])
}

func run(sr, daemonURL string, registered bool, command string) []string {
	home, err := os.MkdirTemp("", "draw")
	check(err)
	defer os.RemoveAll(home)
	if registered {
		store := filepath.Join(home, ".subrouter", "codex")
		check(os.MkdirAll(store, 0o700))
		check(os.WriteFile(filepath.Join(store, "remote.key"), []byte(strings.Repeat("invented", 4)), 0o600))
		servers, err := json.Marshal(object{"servers": []object{{"name": "demo", "url": daemonURL, "admin_token": "invented"}}})
		check(err)
		check(os.WriteFile(filepath.Join(store, "servers.json"), servers, 0o600))
	}
	cmd := exec.Command(sr, command)
	// The binary must be named sr to take the sr commands.
	cmd.Args[0] = "sr"
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "FORCE_COLOR=1", "COLUMNS=100", "LINES=32",
		"SUBROUTER_LOCAL_BASE_URL=" + daemonURL}
	cmd.Stderr = os.Stderr
	text, err := cmd.Output()
	check(err)
	return strings.Split(strings.Trim(string(text), "\n"), "\n")
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// A theme gives each color sr prints. The keys are the terminal's codes.
type theme struct {
	name, back, stripe, edge, text, dim string
	colors                              map[string]string
}

var themes = []theme{
	{"light", "#ffffff", "#f3f5f7", "#d1d9e0", "#1f2328", "#59636e", map[string]string{
		"31": "#cf222e", "32": "#1a7f37", "33": "#9a6700", "36": "#1b7c83",
		"38;5;39": "#0969da", "38;5;24": "#b6d9ff", "38;5;214": "#9a6700", "38;5;243": "#59636e"}},
	{"dark", "#0d1117", "#171d25", "#3d444d", "#f0f6fc", "#9198a1", map[string]string{
		"31": "#ff7b72", "32": "#3fb950", "33": "#d29922", "36": "#39c5cf",
		"38;5;39": "#4493f8", "38;5;24": "#1c4066", "38;5;214": "#e3a008", "38;5;243": "#9198a1"}},
}

const (
	cellWidth  = 8.4
	cellHeight = 19.0
	fontSize   = 14
	margin     = 18.0
)

type cell struct {
	char  rune
	style string
}

var sgr = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// stripe is the code that shades every second row of a table.
const stripe = "48;5;236"

// cells reads one printed line. A code replaces the style before it unless both
// can hold, as bold and a color do.
func cells(line string) []cell {
	var row []cell
	style := ""
	for line != "" {
		if at := sgr.FindStringSubmatchIndex(line); at != nil && at[0] == 0 {
			switch code := line[at[2]:at[3]]; {
			case code == "0" || code == "":
				style = ""
			case style == "":
				style = code
			default:
				style += "+" + code
			}
			line = line[at[1]:]
			continue
		}
		for _, char := range line {
			row = append(row, cell{char, style})
			line = line[len(string(char)):]
			break
		}
	}
	return row
}

func (t theme) paint(style string) (fill string, bold bool) {
	fill = t.text
	for _, code := range strings.FieldsFunc(style, func(r rune) bool { return r == '+' }) {
		switch color, known := t.colors[code]; {
		case known:
			fill = color
		case code == "1" || code == "1;97":
			bold = true
		case strings.HasPrefix(code, "1;") && t.colors[code[2:]] != "":
			fill, bold = t.colors[code[2:]], true
		case code == "2":
			fill = t.dim
		case code == "37", code == stripe:
		default:
			log.Fatalf("no color for the terminal code %q; add it to themes", code)
		}
	}
	return fill, bold
}

// block gives the part of a cell that a block or line character fills. Drawn as
// shapes, the bars and the chart have no gaps in any font.
func block(char rune) (x, y, w, h float64, ok bool) {
	switch {
	case char >= '▁' && char <= '█':
		part := float64(char-'▁'+1) / 8
		return 0, 1 - part, 1, part, true
	case char >= '▉' && char <= '▏':
		return 0, 0, float64('▏'-char+1) / 8, 1, true
	}
	switch char {
	case '░':
		return 0, 0, 1, 1, true
	case '▕':
		return 7. / 8, 0, 1. / 8, 1, true
	case '─':
		return 0, .47, 1, .06, true
	case '│':
		return .45, 0, .12, 1, true
	case '╎':
		return .42, 0, .18, 1, true
	}
	return 0, 0, 0, 0, false
}

func draw(folder, name, command string, page []string) {
	rows := [][]cell{append(cells("\x1b[2m$\x1b[0m "), cells("\x1b[1m"+command+"\x1b[0m")...), nil}
	columns := 0
	for _, line := range page {
		row := cells(strings.TrimRight(line, " "))
		rows = append(rows, row)
		columns = max(columns, len(row))
	}
	width := float64(columns)*cellWidth + 2*margin
	height := float64(len(rows))*cellHeight + 2*margin
	for _, t := range themes {
		var svg strings.Builder
		fmt.Fprintf(&svg, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %.0f %.0f" width="%.0f" height="%.0f" role="img">`+"\n", width, height, width, height)
		fmt.Fprintf(&svg, "<title>%s, on invented accounts</title>\n", command)
		fmt.Fprintf(&svg, `<rect x=".5" y=".5" width="%.0f" height="%.0f" rx="8" fill="%s" stroke="%s"/>`+"\n", width-1, height-1, t.back, t.edge)
		fmt.Fprintf(&svg, `<g font-family="ui-monospace, SFMono-Regular, Menlo, Consolas, 'Liberation Mono', monospace" font-size="%d" xml:space="preserve">`+"\n", fontSize)
		for i, row := range rows {
			drawRow(&svg, t, row, margin+float64(i)*cellHeight)
		}
		svg.WriteString("</g>\n</svg>\n")
		check(os.WriteFile(filepath.Join(folder, name+"-"+t.name+".svg"), []byte(svg.String()), 0o644))
	}
}

// drawRow draws each run of like cells once: the same shape, or words with one
// style and no wide gap. textLength holds the columns whatever the font is.
func drawRow(svg *strings.Builder, t theme, row []cell, top float64) {
	shaded := func(c cell) bool { return strings.Contains(c.style, stripe) }
	if first := slices.IndexFunc(row, shaded); first >= 0 {
		fmt.Fprintf(svg, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s"/>`+"\n",
			margin+float64(first)*cellWidth, top, float64(len(row)-first)*cellWidth, cellHeight, t.stripe)
	}
	paceBar := slices.ContainsFunc(row, func(c cell) bool { return c.char == '▕' })
	for at := 0; at < len(row); {
		left := margin + float64(at)*cellWidth
		fill, bold := t.paint(row[at].style)
		if row[at].char == ' ' {
			at++
			continue
		}
		end := at + 1
		if x, y, w, h, ok := block(row[at].char); ok {
			for w == 1 && end < len(row) && row[end] == row[at] {
				end++
			}
			if paceBar && row[at].char >= '█' && row[at].char < '▏' {
				y, h = .14, .72 // two bars, one above the other, must not touch
			}
			fmt.Fprintf(svg, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s"/>`+"\n",
				left+x*cellWidth, top+y*cellHeight, w*float64(end-at)*cellWidth, h*cellHeight, fill)
			at = end
			continue
		}
		for end < len(row) && row[end].style == row[at].style {
			if _, _, _, _, ok := block(row[end].char); ok || row[end].char == ' ' && (end+1 == len(row) || row[end+1].char == ' ') {
				break
			}
			end++
		}
		var text strings.Builder
		for _, c := range row[at:end] {
			text.WriteRune(c.char)
		}
		weight := ""
		if bold {
			weight = ` font-weight="600"`
		}
		fmt.Fprintf(svg, `<text x="%.2f" y="%.2f" textLength="%.2f" lengthAdjust="spacingAndGlyphs" fill="%s"%s>%s</text>`+"\n",
			left, top+cellHeight*.74, float64(end-at)*cellWidth, fill, weight, html.EscapeString(text.String()))
		at = end
	}
}
