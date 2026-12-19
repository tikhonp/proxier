package ui_test

import (
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/ui"
)

func TestChartsBreakOnNull(t *testing.T) {
	t0 := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	pts := []ui.Point{ui.P(at(0), 1), ui.P(at(5), 2), {At: at(10)}, ui.P(at(15), 3), ui.P(at(20), 2), ui.P(at(60), 1), ui.P(at(65), 1)}
	r := ui.Range{From: t0, To: at(70), Gap: 12 * time.Minute, Max: 4, Label: "cpu"}

	out := renderComp(t, t.Context(), ui.TimeSeries([]ui.Series{{Name: "cpu", Points: pts}}, r))
	mustHave(t, "chart", out, `<svg class="chart"`, `class="chart-line `)
	mustLack(t, "chart", out, "style=")

	d := out[strings.Index(out, `class="chart-line `):]
	d = d[strings.Index(d, `d="`)+3:]
	d = d[:strings.Index(d, `"`)]
	if n := ui.Segments(d); n != 3 {
		t.Errorf("want 3 subpaths, got %d in %q", n, d)
	}
	mustLack(t, "path", d, "NaN")

	mustLack(t, "empty sparkline", renderComp(t, t.Context(), ui.Sparkline([]ui.Point{{At: at(1)}, {At: at(2)}}, r)), `d="M`)

	bar := renderComp(t, t.Context(), ui.Bar(95, 100))
	mustHave(t, "bar", bar, "bar-bad")
	mustLack(t, "bar", bar, "style=")
}
