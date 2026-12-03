package spd

import (
	"testing"
	"time"
)

func TestBuild(t *testing.T) {
	const iban = "CZ6508000000192000145399"

	tests := []struct {
		name               string
		iban               string
		amount             int64
		memberNumber       int32
		standingOrderStart time.Time
		want               string
		wantErr            bool
	}{
		{
			name: "missing dues", iban: iban, amount: 1200, memberNumber: 42,
			want: "SPD*1.0*ACC:CZ6508000000192000145399*AM:1200.00*CC:CZK*X-VS:42*X-KS:4710*MSG:ICT UNION MEMBERSHIP DUES",
		},
		{
			name: "standing order", iban: iban, amount: 238, memberNumber: 42,
			standingOrderStart: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
			want:               "SPD*1.0*ACC:CZ6508000000192000145399*AM:238.00*CC:CZK*X-VS:42*X-KS:4710*MSG:ICT UNION MEMBERSHIP DUES*DT:20261215*FRQ:1M",
		},
		{
			name: "reduced rate", iban: iban, amount: 25, memberNumber: 1234567890,
			want: "SPD*1.0*ACC:CZ6508000000192000145399*AM:25.00*CC:CZK*X-VS:1234567890*X-KS:4710*MSG:ICT UNION MEMBERSHIP DUES",
		},
		{
			name: "largest amount", iban: iban, amount: 9_999_999, memberNumber: 1,
			want: "SPD*1.0*ACC:CZ6508000000192000145399*AM:9999999.00*CC:CZK*X-VS:1*X-KS:4710*MSG:ICT UNION MEMBERSHIP DUES",
		},
		{name: "zero amount", iban: iban, amount: 0, memberNumber: 42, wantErr: true},
		{name: "amount too large", iban: iban, amount: 10_000_000, memberNumber: 42, wantErr: true},
		{name: "invalid IBAN", iban: "CZ6608000000192000145399", amount: 340, memberNumber: 42, wantErr: true},
		{name: "invalid member number", iban: iban, amount: 340, memberNumber: 0, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := Build(test.iban, test.amount, test.memberNumber, test.standingOrderStart)
			if (err != nil) != test.wantErr || got != test.want {
				t.Errorf("Build = %q, %v; want %q, error %v", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestNextStandingOrderDate(t *testing.T) {
	today := time.Date(2027, 1, 14, 18, 30, 0, 0, time.UTC)
	want := time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC)
	if got := NextStandingOrderDate(today); !got.Equal(want) {
		t.Errorf("NextStandingOrderDate(%s) = %s, want %s", today, got, want)
	}
}
