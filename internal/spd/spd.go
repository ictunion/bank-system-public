package spd

import (
	"fmt"
	"strings"
	"time"
)

// Fixed parts of every union dues payment. Plain uppercase ASCII: SPD allows
// only printable ASCII unescaped, and some banking apps garble anything else.
const (
	constantSymbol = "4710"
	message        = "ICT UNION MEMBERSHIP DUES"
)

// maxAmount is the largest amount SPD's AM field can hold (7 digits before
// the decimal dot).
const maxAmount = 9_999_999

// standingOrderDay is the day of the month standing orders are paid on.
const standingOrderDay = 15

// NextStandingOrderDate returns standingOrderDay of the month after today's.
// Dues are paid a month in arrears: a member joining in January first pays in
// February, for January.
func NextStandingOrderDate(today time.Time) time.Time {
	// time.Date normalizes month 13 to January of the next year.
	return time.Date(today.Year(), today.Month()+1, standingOrderDay, 0, 0, 0, 0, today.Location())
}

// Build returns the "QR Platba" (Short Payment Descriptor) string for a
// member's dues payment of amount whole CZK into iban, with the member number
// as variable symbol. A zero standingOrderStart means a single payment with no
// date (banking apps default to paying now). A non-zero one asks the banking
// app for a monthly standing order (FRQ:1M) whose first payment, and so its
// day of the month, is that date (DT).
func Build(iban string, amount int64, memberNumber int32, standingOrderStart time.Time) (string, error) {
	if !ValidIBAN(iban) {
		return "", fmt.Errorf("invalid IBAN %q", iban)
	}
	if amount < 1 || amount > maxAmount {
		return "", fmt.Errorf("amount %d CZK out of range 1..%d", amount, maxAmount)
	}
	if memberNumber < 1 {
		return "", fmt.Errorf("invalid member number %d", memberNumber)
	}

	fields := []string{
		"SPD", "1.0",
		"ACC:" + iban,
		// Whole CZK only, so the decimals are always .00.
		fmt.Sprintf("AM:%d.00", amount),
		"CC:CZK",
		fmt.Sprintf("X-VS:%d", memberNumber),
		"X-KS:" + constantSymbol,
		"MSG:" + message,
	}
	if !standingOrderStart.IsZero() {
		fields = append(fields, "DT:"+standingOrderStart.Format("20060102"), "FRQ:1M")
	}
	return strings.Join(fields, "*"), nil
}
