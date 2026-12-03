// Command seed inserts local fixture data — a handful of members and their
// raw_transactions — directly into Postgres, bypassing both Fio and Orca
// entirely. Local dev has no real Fio bank account/token and no real Orca
// instance, so without this there's no way to see the app's actual features
// (transaction browser, missed-payment detection, waivers, budget view)
// working against real-looking data. Run via `make seed`.
//
// Every insert here is idempotent (ON CONFLICT DO NOTHING / upsert), keyed
// on fixed member numbers and fio_transaction_ids, so re-running is safe and
// just a no-op on rows that already exist.
//
// After inserting raw_transactions, this runs the real processing.Run —
// the same matching/categorization function the daily sync job calls — so
// payment_coverage and processed_transactions end up exactly as they would
// from a real sync, without duplicating that logic here.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/kubik/bank-system/internal/db"
	"github.com/kubik/bank-system/internal/processing"
)

// seedFioAccountID marks the one bank_accounts row this command owns —
// looked up by this value so re-running reuses it instead of creating a
// duplicate.
const seedFioAccountID = "SEED-FIXTURE-0001"

// Lawyer fixture: a monthly outgoing payment to one fixed (made-up)
// counterparty account since March 2026, with "mzda" in the comment — the
// real-world case that motivated categorization rules: the seeded salary
// rule tags it salary, until an admin adds a counter-account rule for it and
// re-applies that rule. A fixed start date rather than a monthOffset so it
// lines up with the budget year being tested; payments dated after today are
// skipped, so each re-run adds the months that have since passed.
const (
	lawyerCounterAccountNumber = "2847193650"
	lawyerCounterBankCode      = "0800"
	lawyerCounterAccountName   = "Advokátní kancelář Novák s.r.o."
	lawyerMonthlyAmount        = "-5000.00"
	// Own range, separate from the member fixtures' counter below, so adding
	// a member there never shifts these ids.
	lawyerFioTransactionIDBase = int64(900_100_000)
)

var lawyerFirstPayment = time.Date(2026, time.March, 10, 0, 0, 0, 0, time.UTC)

// fixtureCategory is a custom (non-mandatory) category the sample budget
// maps; parentName "" = top-level.
type fixtureCategory struct {
	name       string
	parentName string
}

var fixtureCategories = []fixtureCategory{
	{name: "events"},
	{name: "legal", parentName: "salary"},
}

// fixtureBudgetLine is one line of the sample budget, with its categories by
// name.
type fixtureBudgetLine struct {
	kind       string
	groupName  string // "" = no group
	name       string
	budgeted   string
	note       string // "" = none
	categories []string
}

// A sample budget for the current year, so the Budget vs. actual view has
// something to show (the lawyer payments land under Legal once a rule moves
// them there). Taken from a hand-entered dev budget.
const fixtureBudgetNote = "preparation of the budget (seed fixture)"

var fixtureBudgetLines = []fixtureBudgetLine{
	{kind: "income", name: "Membership fees", budgeted: "1200000.00", categories: []string{"membership_fee"}},
	{kind: "income", name: "Interest", budgeted: "30000.00", categories: []string{"credited_interest"}},
	{kind: "expense", groupName: "Events expenses", name: "Members Meetings proceedings", budgeted: "24000.00",
		note: "One all members meeting in Brno", categories: []string{"events"}},
	{kind: "expense", groupName: "Employment expenses", name: "Legal", budgeted: "150000.00", categories: []string{"legal"}},
	{kind: "expense", groupName: "Employment expenses", name: "Employee wages", budgeted: "1200000.00", categories: []string{"salary"}},
	{kind: "expense", name: "Other expenses", budgeted: "0.00", categories: []string{"other_expense"}},
	{kind: "income", name: "Other income", budgeted: "0.00", categories: []string{"other_income"}},
}

// fixtureMember describes one seeded member's payment history in terms of
// "months ago" so the fixture stays meaningful regardless of when `make
// seed` is run — feeStartMonthsAgo/feeStopMonthsAgo/paidMonthsAgo/
// waivedMonthsAgo are all offsets from the current month.
type fixtureMember struct {
	number            int32
	label             string
	feeStartMonthsAgo int
	feeStopMonthsAgo  int // 0 = still liable (no fee_stop_date)
	paidMonthsAgo     []int
	waivedMonthsAgo   []int
}

var fixtureMembers = []fixtureMember{
	{number: 900001, label: "Paying Pat — pays every month, nothing missing",
		feeStartMonthsAgo: 6, paidMonthsAgo: []int{6, 5, 4, 3, 2}},
	{number: 900002, label: "Never-Paid Nora — liable for months, has_ever_paid=false",
		feeStartMonthsAgo: 6},
	{number: 900003, label: "Sometimes Sam — paid some months, missed others",
		feeStartMonthsAgo: 6, paidMonthsAgo: []int{6, 4}},
	{number: 900004, label: "Departed Dana — left partway through, no longer expected to pay",
		feeStartMonthsAgo: 5, feeStopMonthsAgo: 3, paidMonthsAgo: []int{5, 4, 3}},
	{number: 900005, label: "Waived Wendy — one missed month written off, one still open",
		feeStartMonthsAgo: 6, paidMonthsAgo: []int{6, 4}, waivedMonthsAgo: []int{5}},
}

func main() {
	_ = godotenv.Load()

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		log.Fatal("DATABASE_URL environment variable is required")
	}
	encryptionKey := os.Getenv("BANK_TOKEN_ENCRYPTION_KEY")
	if encryptionKey == "" {
		log.Fatal("BANK_TOKEN_ENCRYPTION_KEY environment variable is required")
	}

	requestContext := context.Background()
	pool, err := pgxpool.New(requestContext, databaseURL)
	if err != nil {
		log.Fatalf("db pool: %v", err)
	}
	defer pool.Close()

	queries := db.New(pool)

	bankAccountID, err := seedBankAccount(requestContext, queries, encryptionKey)
	if err != nil {
		log.Fatalf("seeding bank account: %v", err)
	}

	// Deterministic per member/purpose so re-running never inserts
	// duplicates (raw_transactions dedupes on (bank_account_id,
	// fio_transaction_id)).
	fioTransactionID := int64(900_000_000)
	for _, m := range fixtureMembers {
		if err := seedMember(requestContext, queries, m); err != nil {
			log.Fatalf("seeding member %d: %v", m.number, err)
		}
		for _, monthsAgo := range m.paidMonthsAgo {
			fioTransactionID++
			if err := seedPaymentTransaction(requestContext, queries, bankAccountID, fioTransactionID, m.number, monthsAgo); err != nil {
				log.Fatalf("seeding payment for member %d: %v", m.number, err)
			}
		}
		for _, monthsAgo := range m.waivedMonthsAgo {
			year, month := coversYearMonth(monthsAgo)
			if _, err := queries.CreatePaymentWaiver(requestContext, db.CreatePaymentWaiverParams{
				MemberNumber: m.number,
				CoversYear:   year,
				CoversMonth:  month,
				Reason:       "seed fixture: one-off miss, too old to chase",
			}); err != nil {
				log.Fatalf("seeding waiver for member %d: %v", m.number, err)
			}
		}
	}

	fioTransactionID++
	if err := seedSalaryTransaction(requestContext, queries, bankAccountID, fioTransactionID); err != nil {
		log.Fatalf("seeding salary transaction: %v", err)
	}
	fioTransactionID++
	if err := seedUnmatchedTransaction(requestContext, queries, bankAccountID, fioTransactionID); err != nil {
		log.Fatalf("seeding unmatched transaction: %v", err)
	}

	lawyerPayments, err := seedLawyerTransactions(requestContext, queries, bankAccountID)
	if err != nil {
		log.Fatalf("seeding lawyer transactions: %v", err)
	}

	if err := seedCategories(requestContext, queries); err != nil {
		log.Fatalf("seeding categories: %v", err)
	}
	budgetYear := int32(time.Now().UTC().Year())
	budgetCreated, err := seedBudget(requestContext, pool, budgetYear)
	if err != nil {
		log.Fatalf("seeding budget: %v", err)
	}

	result, err := processing.Run(requestContext, pool)
	if err != nil {
		log.Fatalf("running processing: %v", err)
	}

	fmt.Printf("seeded %d fixture members (processed=%d failed=%d):\n", len(fixtureMembers), result.TransactionsProcessed, result.TransactionsFailed)
	for _, m := range fixtureMembers {
		fmt.Printf("  %d — %s\n", m.number, m.label)
	}
	fmt.Printf("seeded %d lawyer payments of %s CZK to %s/%s (%s), monthly since %s\n",
		lawyerPayments, lawyerMonthlyAmount, lawyerCounterAccountNumber, lawyerCounterBankCode,
		lawyerCounterAccountName, lawyerFirstPayment.Format("2006-01-02"))
	if budgetCreated {
		fmt.Printf("seeded the %d budget with %d lines\n", budgetYear, len(fixtureBudgetLines))
	} else {
		fmt.Printf("a %d budget already exists, left as it is\n", budgetYear)
	}
}

// seedCategories creates the custom categories the sample budget maps, if
// they don't exist yet (looked up by name, so a re-run is a no-op).
func seedCategories(requestContext context.Context, queries *db.Queries) error {
	for _, fixture := range fixtureCategories {
		if _, err := queries.GetCategoryByName(requestContext, fixture.name); err == nil {
			continue
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("looking up category %q: %w", fixture.name, err)
		}

		var parentID pgtype.UUID
		if fixture.parentName != "" {
			parent, err := queries.GetCategoryByName(requestContext, fixture.parentName)
			if err != nil {
				return fmt.Errorf("looking up parent %q of %q: %w", fixture.parentName, fixture.name, err)
			}
			parentID = parent.ID
		}
		if _, err := queries.CreateCategory(requestContext, db.CreateCategoryParams{
			Name:     fixture.name,
			ParentID: parentID,
		}); err != nil {
			return fmt.Errorf("creating category %q: %w", fixture.name, err)
		}
	}
	return nil
}

// seedBudget creates the sample budget for year, in one DB transaction —
// unless that year already has a budget, which is left untouched (it may
// hold hand-made edits). Reports whether it created one.
func seedBudget(requestContext context.Context, pool *pgxpool.Pool, year int32) (bool, error) {
	queries := db.New(pool)
	if _, err := queries.GetBudget(requestContext, year); err == nil {
		return false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("looking up budget: %w", err)
	}

	tx, err := pool.Begin(requestContext)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(requestContext)
	txQueries := db.New(tx)

	note := fixtureBudgetNote
	if _, err := txQueries.CreateBudget(requestContext, db.CreateBudgetParams{Year: year, Note: &note}); err != nil {
		return false, fmt.Errorf("creating budget: %w", err)
	}
	for position, fixture := range fixtureBudgetLines {
		var groupName, lineNote *string
		if fixture.groupName != "" {
			groupName = &fixture.groupName
		}
		if fixture.note != "" {
			lineNote = &fixture.note
		}
		lineID, err := txQueries.CreateBudgetLine(requestContext, db.CreateBudgetLineParams{
			BudgetYear:     year,
			Kind:           fixture.kind,
			GroupName:      groupName,
			Name:           fixture.name,
			BudgetedAmount: fixture.budgeted,
			SortOrder:      int32(position+1) * 10,
			Note:           lineNote,
		})
		if err != nil {
			return false, fmt.Errorf("creating line %q: %w", fixture.name, err)
		}
		for _, categoryName := range fixture.categories {
			category, err := txQueries.GetCategoryByName(requestContext, categoryName)
			if err != nil {
				return false, fmt.Errorf("looking up category %q for line %q: %w", categoryName, fixture.name, err)
			}
			if err := txQueries.InsertBudgetLineCategory(requestContext, db.InsertBudgetLineCategoryParams{
				BudgetLineID: lineID,
				BudgetYear:   year,
				CategoryID:   category.ID,
			}); err != nil {
				return false, fmt.Errorf("mapping %q to line %q: %w", categoryName, fixture.name, err)
			}
		}
	}
	return true, tx.Commit(requestContext)
}

// seedBankAccount creates the one fixture bank_accounts row this command
// owns, or reuses it if `make seed` already ran before — CreateBankAccount
// has no ON CONFLICT of its own (see internal/handler/account.go, which
// handles the resulting unique-violation as a 409 instead), so this checks
// first rather than relying on one.
func seedBankAccount(requestContext context.Context, queries *db.Queries, encryptionKey string) (int32, error) {
	accounts, err := queries.ListBankAccounts(requestContext)
	if err != nil {
		return 0, fmt.Errorf("listing bank accounts: %w", err)
	}
	for _, account := range accounts {
		if account.FioAccountID == seedFioAccountID {
			return account.ID, nil
		}
	}

	account, err := queries.CreateBankAccount(requestContext, db.CreateBankAccountParams{
		FioAccountID: seedFioAccountID,
		// Made-up but checksum-valid, so QR payment codes work in local dev
		// (the fixture account number can't be turned into an IBAN).
		Iban:          new("CZ6320100000002900000001"),
		Currency:      "CZK",
		DisplayName:   "Seed Fixture Account (not a real Fio account)",
		FioToken:      "seed-fixture-token-never-used",
		EncryptionKey: encryptionKey,
	})
	if err != nil {
		return 0, fmt.Errorf("creating bank account: %w", err)
	}
	return account.ID, nil
}

// seedMember upserts one fixture member and, mirroring what the real Orca
// sync does on every run (see CLAUDE.md "Orca member sync"), seeds their
// default payment identifier (variable_symbol = member_number) so
// processing.Run's variable-symbol matching actually finds them.
func seedMember(requestContext context.Context, queries *db.Queries, m fixtureMember) error {
	feeStart := monthOffset(m.feeStartMonthsAgo)

	var feeStop pgtype.Date
	if m.feeStopMonthsAgo > 0 {
		feeStop = pgtype.Date{Time: monthOffset(m.feeStopMonthsAgo), Valid: true}
	}

	if err := queries.UpsertMember(requestContext, db.UpsertMemberParams{
		MemberNumber: m.number,
		FeeStartDate: pgtype.Date{Time: feeStart, Valid: true},
		FeeStopDate:  feeStop,
		Active:       true,
	}); err != nil {
		return fmt.Errorf("upserting member: %w", err)
	}

	if err := queries.UpsertDefaultPaymentIdentifier(requestContext, db.UpsertDefaultPaymentIdentifierParams{
		MemberNumber:   m.number,
		VariableSymbol: strconv.Itoa(int(m.number)),
		ValidFrom:      feeStart,
		ValidTo:        feeStop,
	}); err != nil {
		return fmt.Errorf("upserting default payment identifier: %w", err)
	}
	return nil
}

// seedPaymentTransaction inserts one incoming, VS-matched raw_transactions
// row for coveredMonthsAgo — dated the month *after* the covered month, same
// arrears convention processing.processOne uses for real payments (see
// CLAUDE.md "Transaction processing").
func seedPaymentTransaction(requestContext context.Context, queries *db.Queries, bankAccountID int32, fioTransactionID int64, memberNumber int32, coveredMonthsAgo int) error {
	transactionDate := monthOffset(coveredMonthsAgo-1).AddDate(0, 0, 24) // the 25th
	variableSymbol := strconv.Itoa(int(memberNumber))
	counterName := fmt.Sprintf("Seed Member %d", memberNumber)

	_, err := queries.InsertRawTransaction(requestContext, db.InsertRawTransactionParams{
		BankAccountID:      bankAccountID,
		FioTransactionID:   fioTransactionID,
		TransactionDate:    transactionDate,
		Amount:             "300.00",
		Currency:           "CZK",
		VariableSymbol:     &variableSymbol,
		CounterAccountName: &counterName,
		RawPayload:         []byte("{}"),
	})
	return err
}

// seedSalaryTransaction inserts one outgoing transaction whose comment
// substring-matches processing.processOne's salary detection ("mzda"), so
// the budget view has something in the salary category.
func seedSalaryTransaction(requestContext context.Context, queries *db.Queries, bankAccountID int32, fioTransactionID int64) error {
	comment := "mzda za mesic"
	_, err := queries.InsertRawTransaction(requestContext, db.InsertRawTransactionParams{
		BankAccountID:    bankAccountID,
		FioTransactionID: fioTransactionID,
		TransactionDate:  monthOffset(1).AddDate(0, 0, 4),
		Amount:           "-45000.00",
		Currency:         "CZK",
		Comment:          &comment,
		RawPayload:       []byte("{}"),
	})
	return err
}

// seedLawyerTransactions inserts one lawyer payment per month from
// lawyerFirstPayment up to today. Returns how many months that covers —
// already-existing rows are skipped by InsertRawTransaction's ON CONFLICT, so
// the count includes them too.
func seedLawyerTransactions(requestContext context.Context, queries *db.Queries, bankAccountID int32) (int, error) {
	counterAccountNumber := lawyerCounterAccountNumber
	counterBankCode := lawyerCounterBankCode
	counterAccountName := lawyerCounterAccountName
	comment := "mzda - pravni sluzby"
	today := time.Now().UTC()

	count := 0
	for date := lawyerFirstPayment; !date.After(today); date = date.AddDate(0, 1, 0) {
		if _, err := queries.InsertRawTransaction(requestContext, db.InsertRawTransactionParams{
			BankAccountID:        bankAccountID,
			FioTransactionID:     lawyerFioTransactionIDBase + int64(count),
			TransactionDate:      date,
			Amount:               lawyerMonthlyAmount,
			Currency:             "CZK",
			CounterAccountNumber: &counterAccountNumber,
			CounterBankCode:      &counterBankCode,
			CounterAccountName:   &counterAccountName,
			Comment:              &comment,
			RawPayload:           []byte("{}"),
		}); err != nil {
			return count, fmt.Errorf("inserting payment dated %s: %w", date.Format("2006-01-02"), err)
		}
		count++
	}
	return count, nil
}

// seedUnmatchedTransaction inserts one incoming transaction with no
// variable symbol — falls through to other_income, unassigned, so the
// transaction browser's "unassigned" worklist has something to show.
func seedUnmatchedTransaction(requestContext context.Context, queries *db.Queries, bankAccountID int32, fioTransactionID int64) error {
	counterName := "Unknown Sender"
	message := "dar"
	_, err := queries.InsertRawTransaction(requestContext, db.InsertRawTransactionParams{
		BankAccountID:       bankAccountID,
		FioTransactionID:    fioTransactionID,
		TransactionDate:     monthOffset(1).AddDate(0, 0, 9),
		Amount:              "150.00",
		Currency:            "CZK",
		CounterAccountName:  &counterName,
		MessageForRecipient: &message,
		RawPayload:          []byte("{}"),
	})
	return err
}

// monthOffset returns the first day of the month n months before the
// current one (UTC) — every fixture date is expressed as an offset from
// "now" rather than a fixed date, so the seed stays meaningful (and its
// liability-window math keeps lining up with member_arrears' own
// date_trunc('month', CURRENT_DATE) arithmetic) no matter when it's run.
func monthOffset(n int) time.Time {
	now := time.Now().UTC()
	firstOfThisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return firstOfThisMonth.AddDate(0, -n, 0)
}

func coversYearMonth(monthsAgo int) (int32, int16) {
	t := monthOffset(monthsAgo)
	return int32(t.Year()), int16(t.Month())
}
