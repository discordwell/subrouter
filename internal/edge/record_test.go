//go:build edge

package edge

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Row is what the usage page says of one account.
type Row struct {
	ID, Label, Provider string
	Windows             []struct {
		Name               string
		UsedPercent        float64
		LimitWindowSeconds int64
		At                 time.Time `json:"reset_at"`
	}
	Resets []struct {
		Count     int
		ExpiresAt string `json:"expires_at"`
		Expiry    string
	}
}

func (m *Machine) page() (rows []Row) {
	_, body := m.call("GET", "/_subrouter/usage-status", nil)
	_ = json.Unmarshal(body, &rows)
	return rows
}

func (m *Machine) row(rows []Row, a *Account) *Row {
	i := slices.IndexFunc(rows, func(r Row) bool { return r.ID == a.Name || strings.HasPrefix(r.Label, a.Name+"@") })
	if i < 0 {
		return nil
	}
	return &rows[i]
}

// shownWithin is how late the page may be: a call gets the figures that the call before it asked for.
const shownWithin = 100 * time.Second

// shows holds what the page says of this machine's accounts against what their providers said last.
func (m *Machine) shows(rows []Row, now time.Time) {
	m.lab.mu.Lock()
	defer m.lab.mu.Unlock()
	for _, a := range m.lab.World.accounts {
		row, heard := m.row(rows, a), a.heard
		if a.machine != m.id || a.Own || a.Dead || row == nil || len(heard) == 0 {
			continue
		}
		for len(heard) > 1 && now.Sub(heard[1].at) > shownWithin {
			heard = heard[1:]
		}
		last := heard[len(heard)-1]
		for _, w := range row.Windows {
			name, which, told := "week", 0, func(t Told) (int, time.Time) { return t.week, t.weekRolls }
			switch {
			case w.Name == "oauth-apps-weekly":
				name, which, told = "Fable", 1, func(t Told) (int, time.Time) { return t.fable, t.weekRolls }
			case w.Name == "5h" || w.LimitWindowSeconds == int64(five.Seconds()):
				name, which, told = "five hours", 2, func(t Told) (int, time.Time) { return t.five, t.fiveRolls }
			case w.Name != "7d" && w.LimitWindowSeconds != int64(week.Seconds()):
				continue
			}
			used, rolls := told(last)
			if !now.Before(rolls) || slices.ContainsFunc(heard, func(t Told) bool {
				used, rolls := told(t)
				off := w.At.Sub(rolls)
				return (int(w.UsedPercent) == used || name == "Fable" && t.week >= 100 && w.UsedPercent == 100) && off < 2*time.Second && off > -2*time.Second
			}) {
				continue // nobody has said anything of a window that is new, and there is no Fable without a week
			}
			a.wrongly(m.lab.judge, which, now, "%s at %s: %.0f%% of its %s are used by the page, until %s. Its provider said %d%%, until %s, %v before", a.Name, now.UTC().Format("Mon 15:04:05"), w.UsedPercent, name, at(w.At), used, at(rolls), now.Sub(last.at).Round(time.Second))
		}
		m.showsResets(a, row, heard, now)
	}
}

// wrongly breaks the promise when the page is wrong for the second minute in a row. For one minute it now and then shows an
// answer of an hour ago: usageReadReset falls back to it when the newer one was dropped (seen on 2026-12-23, for step 16).
func (a *Account) wrongly(j *Judge, what int, now time.Time, format string, args ...any) {
	if now.Sub(a.wrong[what]) < 90*time.Second {
		j.broke(shownAsTold, format, args...)
	}
	a.wrong[what] = now
}

// showsResets holds the resets on the page against those that the provider named. A page that names none says that it does not
// know, and it may not know for a while after a claim, a start or a refused reading.
func (m *Machine) showsResets(a *Account, row *Row, heard []Told, now time.Time) {
	last := heard[len(heard)-1]
	since := func(t time.Time) bool { return now.Sub(t) < 12*time.Minute }
	unsure := len(a.claims) > 0 && since(a.claims[len(a.claims)-1].at) || since(m.since) || since(a.refused)
	if last.resets == nil || unsure && row.Resets == nil {
		return
	}
	var shown []string
	undated := 0
	for _, r := range row.Resets {
		for range r.Count {
			if ends, err := time.Parse(time.RFC3339Nano, r.ExpiresAt); err != nil {
				undated++ // OpenAI's page has only their number, and another one their ends
			} else {
				shown = append(shown, at(ends))
			}
		}
	}
	slices.Sort(shown)
	for _, t := range heard {
		left := slices.DeleteFunc(slices.Clone(t.resets), func(ends string) bool {
			e, _ := time.Parse(time.RFC3339, ends)
			return !now.Before(e) && !slices.Contains(shown, ends)
		})
		if slices.Equal(shown, left) || undated > 0 && len(shown)+undated == len(left) {
			return
		}
	}
	a.wrongly(m.lab.judge, 3, now, "%s at %s: the page shows the resets %v and %d without an end, and its provider named %v %v before", a.Name, now.UTC().Format("Mon 15:04:05"), shown, undated, last.resets, now.Sub(last.resetsAt).Round(time.Second))
}
