package dues

import "testing"

func TestMonthlyRate(t *testing.T) {
	rates := Rates{Full: 340, Reduced70: 238, Reduced10: 50}
	amount := func(value int64) *int64 { return &value }

	tests := []struct {
		name      string
		reference *int64
		want      int64
	}{
		{"never paid after June 2026", nil, 340},
		{"paid the 70% rate", amount(238), 238},
		{"paid a self-chosen reduced amount", amount(25), 25},
		{"just below the 10% limit", amount(49), 49},
		{"at the 10% limit", amount(50), 340},
		{"paid the full rate", amount(340), 340},
		{"paid the old flat rate", amount(300), 340},
		{"close to but not the 70% rate", amount(240), 340},
		{"zero", amount(0), 340},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := monthlyRate(rates, test.reference); got != test.want {
				t.Errorf("monthlyRate = %d, want %d", got, test.want)
			}
		})
	}
}

func TestRateForMonth(t *testing.T) {
	tests := []struct {
		year, month int
		want        int64
	}{
		{2023, 1, 250},
		{2023, 12, 250},
		{2024, 1, 300},
		{2026, 6, 300},
		{2026, 7, 238},
		{2027, 1, 238},
	}
	for _, test := range tests {
		if got := rateForMonth(238, test.year, test.month); got != test.want {
			t.Errorf("rateForMonth(%d-%02d) = %d, want %d", test.year, test.month, got, test.want)
		}
	}
}
