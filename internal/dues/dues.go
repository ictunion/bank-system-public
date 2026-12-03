// Package dues computes how much a member owes in membership fees and what
// their monthly fee is, from their missed months and their own past payments.
//
// No fee or income data exists anywhere (Orca stores none), so the monthly
// fee is inferred from what the member last paid:
//   - months up to December 2023: a flat 250 CZK for everyone
//   - January 2024 to June 2026: a flat 300 CZK for everyone
//   - later months: from the member's latest paid month after June 2026 —
//     exactly the 70% rate → that rate; below the 10% limit (sick leave,
//     students, unemployed pay their own reduced amount) → that same amount;
//     anything else, or no such payment → the full rate.
//
// All amounts are whole CZK: members are never asked to pay in hellers.
package dues

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/kubik/bank-system/internal/db"
)

// Flat fees applied to everyone before income-based rates were introduced,
// each up to and including its month.
var flatRates = []struct {
	untilYear, untilMonth int
	rate                  int64
}{
	{2023, 12, 250},
	{2026, 6, 300},
}

// Rates are the monthly fees in whole CZK in force from July 2026.
type Rates struct {
	Full      int64
	Reduced70 int64
	// Reduced10 is the exclusive upper limit of a member's self-chosen reduced
	// amount: a reference payment below it is taken as that member's fee.
	Reduced10 int64
}

// Dues amounts are in whole CZK.
type Dues struct {
	// Monthly is the member's current monthly fee (the standing-order amount).
	Monthly int64
	// Missing is the sum of the fee over every missed month.
	Missing      int64
	MissedMonths int
}

// Calculate returns the member's dues. A member with no missed months gets
// Missing = 0; Monthly is always set.
func Calculate(requestContext context.Context, queries db.Querier, rates Rates, memberNumber int32) (Dues, error) {
	missed, err := queries.ListMissedMonths(requestContext, memberNumber)
	if err != nil {
		return Dues{}, fmt.Errorf("list missed months: %w", err)
	}

	lastFlat := flatRates[len(flatRates)-1]
	var reference *int64
	amount, err := queries.GetLatestMonthlyPaymentAfter(requestContext, db.GetLatestMonthlyPaymentAfterParams{
		MemberNumber: memberNumber,
		AfterYear:    int32(lastFlat.untilYear),
		AfterMonth:   int32(lastFlat.untilMonth),
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return Dues{}, fmt.Errorf("get latest monthly payment: %w", err)
	default:
		reference = &amount
	}

	monthly := monthlyRate(rates, reference)
	result := Dues{Monthly: monthly, MissedMonths: len(missed)}
	for _, month := range missed {
		result.Missing += rateForMonth(monthly, int(month.CoversYear), int(month.CoversMonth))
	}
	return result, nil
}

// monthlyRate applies the fee rule to the member's reference payment (nil when
// they have paid no month after June 2026).
func monthlyRate(rates Rates, reference *int64) int64 {
	switch {
	case reference == nil:
		return rates.Full
	case *reference == rates.Reduced70:
		return rates.Reduced70
	case *reference > 0 && *reference < rates.Reduced10:
		return *reference
	default:
		return rates.Full
	}
}

func rateForMonth(monthly int64, year, month int) int64 {
	for _, flat := range flatRates {
		if year*12+month <= flat.untilYear*12+flat.untilMonth {
			return flat.rate
		}
	}
	return monthly
}
