package ledger

import "testing"

func TestAModelHasThePriceOfItsOwnRowOnTheDay(t *testing.T) {
	for _, test := range []struct {
		label, day string
		want       Price
		priced     bool
	}{
		{"claude-fable-5-2", "2026-12-01", Price{8, 0.20, 10, 16, 40}, true},
		// The whole name: Fable 5.2 never takes Fable 5's price for a cache read.
		{"claude-fable-5", "2026-12-01", Price{10, 1.00, 12.5, 20, 50}, true},
		{"Claude-Haiku-4-5-20251001", "2026-12-01", Price{1, 0.10, 1.25, 2, 5}, true},
		{"claude-opus-5-6[1m]", "2026-12-22", Price{4, 0.20, 5, 8, 20}, true},
		{"claude-fable-5-2-20261101:fast", "2026-12-01", Price{16, 0.40, 20, 32, 80}, true},
		{"gpt-5.5-2026-04-23", "2026-12-01", Price{5, 0.50, 5, 5, 30}, true},
		// Its cache reads became cheaper on October 7.
		{"claude-sonnet-5-5", "2026-10-06", Price{2, 0.20, 2.5, 4, 10}, true},
		{"claude-sonnet-5-5", "2026-10-07", Price{2, 0.10, 2.5, 4, 10}, true},
		// Used before the API had it.
		{"gpt-6.3-astra", "2026-12-01", Price{8, 0.40, 10, 10, 40}, true},
		// A version that the table does not name has no price, and not that of an older one.
		{"claude-fable-5-3", "2026-12-01", Price{}, false},
		{"unknown", "2026-12-01", Price{}, false},
	} {
		if got, _, priced := PriceOf(test.label, test.day); got != test.want || priced != test.priced {
			t.Errorf("%s on %s costs %+v (%v), want %+v (%v)", test.label, test.day, got, priced, test.want, test.priced)
		}
	}
}
