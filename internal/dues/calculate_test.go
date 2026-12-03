package dues

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kubik/bank-system/internal/categoryid"
	"github.com/kubik/bank-system/internal/db"
	"github.com/kubik/bank-system/internal/dbtest"
)

type yearMonth struct{ year, month int }

// payment is one incoming transaction matched to the test member, covering
// the listed months (a lump sum when more than one).
type payment struct {
	date     time.Time
	amount   string
	currency string
	covers   []yearMonth
}

func date(year, month, day int) time.Time {
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
}

func czk(year, month, day int, amount string, covers ...yearMonth) payment {
	return payment{date: date(year, month, day), amount: amount, currency: "CZK", covers: covers}
}

// TestCalculate seeds a member's liability window, payments and waivers, then
// checks the dues. Every window ends with a fee_stop_date of 2026-09-30, so the
// missed months don't depend on when the test runs (the window is otherwise
// capped at two months before today).
func TestCalculate(t *testing.T) {
	rates := Rates{Full: 340, Reduced70: 238, Reduced10: 50}
	stop := date(2026, 9, 30)

	tests := []struct {
		name             string
		feeStart         *time.Time
		payments         []payment
		waivers          []yearMonth
		wantMonthly      int64
		wantMissing      int64
		wantMissedMonths int
	}{
		{
			name:     "never paid, window spans all three periods",
			feeStart: new(date(2023, 11, 1)),
			// 2023-11..12 at 250, 2024-01..2026-06 at 300, 2026-07..09 at full rate
			wantMonthly:      340,
			wantMissing:      2*250 + 30*300 + 3*340,
			wantMissedMonths: 35,
		},
		{
			name:     "pays the 70% rate, misses the last two months",
			feeStart: new(date(2026, 1, 1)),
			payments: []payment{
				czk(2026, 2, 10, "300.00", yearMonth{2026, 1}),
				czk(2026, 3, 10, "300.00", yearMonth{2026, 2}),
				czk(2026, 4, 10, "300.00", yearMonth{2026, 3}),
				czk(2026, 5, 10, "300.00", yearMonth{2026, 4}),
				czk(2026, 6, 10, "300.00", yearMonth{2026, 5}),
				czk(2026, 7, 10, "300.00", yearMonth{2026, 6}),
				czk(2026, 8, 10, "238.00", yearMonth{2026, 7}),
			},
			wantMonthly:      238,
			wantMissing:      2 * 238,
			wantMissedMonths: 2,
		},
		{
			name:     "self-chosen reduced amount applies after June 2026 only",
			feeStart: new(date(2026, 5, 1)),
			payments: []payment{
				czk(2026, 9, 10, "30.00", yearMonth{2026, 8}),
			},
			// May and June at the flat 300, July and September at the member's 30
			wantMonthly:      30,
			wantMissing:      2*300 + 2*30,
			wantMissedMonths: 4,
		},
		{
			name:     "lump sum is split across the months it covers",
			feeStart: new(date(2026, 7, 1)),
			payments: []payment{
				czk(2026, 9, 10, "476.00", yearMonth{2026, 7}, yearMonth{2026, 8}),
			},
			wantMonthly:      238,
			wantMissing:      238,
			wantMissedMonths: 1,
		},
		{
			name:     "month paid in two transfers is summed, waived month is not owed",
			feeStart: new(date(2026, 7, 1)),
			payments: []payment{
				czk(2026, 8, 8, "100.00", yearMonth{2026, 7}),
				czk(2026, 8, 15, "138.00", yearMonth{2026, 7}),
			},
			waivers:          []yearMonth{{2026, 8}},
			wantMonthly:      238,
			wantMissing:      238,
			wantMissedMonths: 1,
		},
		{
			name:     "latest paid month decides, not an earlier one",
			feeStart: new(date(2026, 7, 1)),
			payments: []payment{
				czk(2026, 8, 10, "238.00", yearMonth{2026, 7}),
				czk(2026, 9, 10, "340.00", yearMonth{2026, 8}),
			},
			wantMonthly:      340,
			wantMissing:      340,
			wantMissedMonths: 1,
		},
		{
			name:     "latest paid month is by covered month, not transaction date",
			feeStart: new(date(2026, 7, 1)),
			payments: []payment{
				czk(2026, 9, 10, "238.00", yearMonth{2026, 8}),
				// paid later, but for an earlier month
				czk(2026, 9, 20, "340.00", yearMonth{2026, 7}),
			},
			wantMonthly:      238,
			wantMissing:      238,
			wantMissedMonths: 1,
		},
		{
			name:     "payment for June 2026 is not a reference, even if paid in July",
			feeStart: new(date(2026, 6, 1)),
			payments: []payment{
				czk(2026, 7, 10, "30.00", yearMonth{2026, 6}),
			},
			wantMonthly:      340,
			wantMissing:      3 * 340,
			wantMissedMonths: 3,
		},
		{
			name:     "non-CZK payment is not a reference",
			feeStart: new(date(2026, 7, 1)),
			payments: []payment{
				{date: date(2026, 8, 10), amount: "10.00", currency: "EUR", covers: []yearMonth{{2026, 7}}},
			},
			wantMonthly:      340,
			wantMissing:      2 * 340,
			wantMissedMonths: 2,
		},
		{
			name:     "everything paid owes nothing",
			feeStart: new(date(2026, 8, 1)),
			payments: []payment{
				czk(2026, 9, 10, "238.00", yearMonth{2026, 8}),
				czk(2026, 10, 10, "238.00", yearMonth{2026, 9}),
			},
			wantMonthly:      238,
			wantMissing:      0,
			wantMissedMonths: 0,
		},
		{
			name:             "not yet liable owes nothing",
			feeStart:         nil,
			wantMonthly:      340,
			wantMissing:      0,
			wantMissedMonths: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			queries := dbtest.Tx(t)
			const memberNumber = 4242

			seedMember(t, queries, memberNumber, test.feeStart, stop)
			bankAccountID := seedBankAccount(t, queries)
			for i, p := range test.payments {
				seedPayment(t, queries, bankAccountID, int64(i+1), memberNumber, p)
			}
			for _, waived := range test.waivers {
				if _, err := queries.CreatePaymentWaiver(context.Background(), db.CreatePaymentWaiverParams{
					MemberNumber: memberNumber,
					CoversYear:   int32(waived.year),
					CoversMonth:  int16(waived.month),
					Reason:       "test",
				}); err != nil {
					t.Fatalf("CreatePaymentWaiver: %v", err)
				}
			}

			got, err := Calculate(context.Background(), queries, rates, memberNumber)
			if err != nil {
				t.Fatalf("Calculate: %v", err)
			}
			want := Dues{Monthly: test.wantMonthly, Missing: test.wantMissing, MissedMonths: test.wantMissedMonths}
			if got != want {
				t.Errorf("Calculate = %+v, want %+v", got, want)
			}
			if got.MissedMonths > 0 {
				checkArrearsAgree(t, queries, memberNumber, got.MissedMonths)
			}
		})
	}
}

// checkArrearsAgree guards against ListMissedMonths drifting from the
// member_arrears view it repeats: the dues amount and the missing-payments
// lists must count the same months. Reads the view through
// ListMembersMissingPaymentInYear for the year of the first missed month.
func checkArrearsAgree(t *testing.T, queries *db.Queries, memberNumber int32, missedMonths int) {
	t.Helper()
	missed, err := queries.ListMissedMonths(context.Background(), memberNumber)
	if err != nil {
		t.Fatalf("ListMissedMonths: %v", err)
	}
	arrears, err := queries.ListMembersMissingPaymentInYear(context.Background(), missed[0].CoversYear)
	if err != nil {
		t.Fatalf("ListMembersMissingPaymentInYear: %v", err)
	}
	for _, member := range arrears {
		if member.MemberNumber == memberNumber {
			if int(member.TotalMissedMonths) != missedMonths {
				t.Errorf("member_arrears.total_missed_months = %d, ListMissedMonths counts %d", member.TotalMissedMonths, missedMonths)
			}
			return
		}
	}
	t.Errorf("member %d missing from ListMembersMissingPaymentInYear(%d)", memberNumber, missed[0].CoversYear)
}

func seedMember(t *testing.T, queries *db.Queries, memberNumber int32, feeStart *time.Time, feeStop time.Time) {
	t.Helper()
	var start pgtype.Date
	if feeStart != nil {
		start = pgtype.Date{Time: *feeStart, Valid: true}
	}
	if err := queries.UpsertMember(context.Background(), db.UpsertMemberParams{
		MemberNumber: memberNumber,
		FeeStartDate: start,
		FeeStopDate:  pgtype.Date{Time: feeStop, Valid: true},
		Active:       true,
	}); err != nil {
		t.Fatalf("UpsertMember: %v", err)
	}
}

func seedBankAccount(t *testing.T, queries *db.Queries) int32 {
	t.Helper()
	account, err := queries.CreateBankAccount(context.Background(), db.CreateBankAccountParams{
		FioAccountID:  "2900000001",
		Currency:      "CZK",
		DisplayName:   "Dues test account",
		FioToken:      "token",
		EncryptionKey: "test-key",
	})
	if err != nil {
		t.Fatalf("CreateBankAccount: %v", err)
	}
	return account.ID
}

// seedPayment inserts the raw transaction, its processed row matched to the
// member as a membership fee, and one payment_coverage row per covered month.
func seedPayment(t *testing.T, queries *db.Queries, bankAccountID int32, fioTransactionID int64, memberNumber int32, p payment) {
	t.Helper()
	requestContext := context.Background()

	if _, err := queries.InsertRawTransaction(requestContext, db.InsertRawTransactionParams{
		BankAccountID:    bankAccountID,
		FioTransactionID: fioTransactionID,
		TransactionDate:  p.date,
		Amount:           p.amount,
		Currency:         p.currency,
		RawPayload:       []byte("{}"),
	}); err != nil {
		t.Fatalf("InsertRawTransaction: %v", err)
	}
	unprocessed, err := queries.ListUnprocessedTransactions(requestContext)
	if err != nil {
		t.Fatalf("ListUnprocessedTransactions: %v", err)
	}
	var rawTransactionID int64 = -1
	for _, raw := range unprocessed {
		if raw.BankAccountID == bankAccountID && raw.FioTransactionID == fioTransactionID {
			rawTransactionID = raw.ID
		}
	}
	if rawTransactionID == -1 {
		t.Fatalf("raw transaction %d not found after insert", fioTransactionID)
	}

	matchedBy := "manual"
	processed, err := queries.CreateProcessedTransaction(requestContext, db.CreateProcessedTransactionParams{
		RawTransactionID: rawTransactionID,
		MemberNumber:     &memberNumber,
		CategoryID:       categoryid.MembershipFee,
		Direction:        "incoming",
		MatchedBy:        &matchedBy,
	})
	if err != nil {
		t.Fatalf("CreateProcessedTransaction: %v", err)
	}
	for _, covered := range p.covers {
		if err := queries.InsertCoverageRow(requestContext, db.InsertCoverageRowParams{
			ProcessedTransactionID: processed.ID,
			MemberNumber:           memberNumber,
			CoversYear:             int32(covered.year),
			CoversMonth:            int16(covered.month),
		}); err != nil {
			t.Fatalf("InsertCoverageRow: %v", err)
		}
	}
}
