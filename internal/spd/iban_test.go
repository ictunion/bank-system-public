package spd

import "testing"

func TestAccountIBAN(t *testing.T) {
	stored := func(value string) *string { return &value }

	tests := []struct {
		name         string
		storedIBAN   *string
		fioAccountID string
		want         string
		wantErr      bool
	}{
		{"derived from a plain Fio account number", nil, "2900000001", "CZ6320100000002900000001", false},
		{"derived with a prefix", nil, "19-2900000001", "CZ4920100000192900000001", false},
		{"derived with the Fio bank code suffix", nil, "2900000001/2010", "CZ6320100000002900000001", false},
		{"blank stored IBAN falls back to the account number", stored("  "), "2900000001", "CZ6320100000002900000001", false},
		// The Czech standard's example IBAN (Česká spořitelna, 19-2000145399/0800).
		{"stored IBAN with spaces", stored("cz65 0800 0000 1920 0014 5399"), "ignored", "CZ6508000000192000145399", false},
		{"stored IBAN with a wrong check digit", stored("CZ6608000000192000145399"), "2900000001", "", true},
		{"account number that isn't Czech", nil, "SEED-FIXTURE-0001", "", true},
		{"other bank's code", nil, "2900000001/0800", "", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := AccountIBAN(test.storedIBAN, test.fioAccountID)
			if (err != nil) != test.wantErr || got != test.want {
				t.Errorf("AccountIBAN = %q, %v; want %q, error %v", got, err, test.want, test.wantErr)
			}
			if err == nil && !ValidIBAN(got) {
				t.Errorf("AccountIBAN returned %q, which fails its own checksum", got)
			}
		})
	}
}
