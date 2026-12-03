package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubik/bank-system/internal/categoryid"
	"github.com/kubik/bank-system/internal/db"
	"github.com/kubik/bank-system/internal/processing"
)

const (
	transactionsDefaultLimit = 100
	transactionsMaxLimit     = 500
)

var (
	validDirections = []string{"incoming", "outgoing"}
	validMatchedBy  = []string{"variable_symbol", "manual", "amount_heuristic"}
)

type transactionsResponse struct {
	Total        int64                 `json:"total"`
	Limit        int32                 `json:"limit"`
	Offset       int32                 `json:"offset"`
	Transactions []transactionListItem `json:"transactions"`
}

type transactionListItem struct {
	ID                   int64       `json:"id"`
	TransactionDate      string      `json:"transaction_date"`
	Amount               string      `json:"amount"`
	Currency             string      `json:"currency"`
	Direction            string      `json:"direction"`
	CategoryID           pgtype.UUID `json:"category_id"`
	Category             string      `json:"category"` // the category's name, for display
	MemberNumber         *int32      `json:"member_number"`
	MatchedBy            *string     `json:"matched_by"`
	CategorySetManually  bool        `json:"category_set_manually"`
	IsPublicVisible      bool        `json:"is_public_visible"`
	VariableSymbol       *string     `json:"variable_symbol"`
	SpecificSymbol       *string     `json:"specific_symbol"`
	ConstantSymbol       *string     `json:"constant_symbol"`
	CounterAccountNumber *string     `json:"counter_account_number"`
	CounterAccountName   *string     `json:"counter_account_name"`
	MessageForRecipient  *string     `json:"message_for_recipient"`
	UserIdentification   *string     `json:"user_identification"`
	Comment              *string     `json:"comment"`
	AdminComment         *string     `json:"admin_comment"`
	BankAccountColor     *string     `json:"bank_account_color"`
}

// ListTransactions handles GET /transactions — the admin transaction browser.
// All filters are optional query params: assigned (true|false), direction, category_id,
// include_children (true|false, widens category_id to its sub-categories), matched_by,
// member_number, from, to (YYYY-MM-DD), search (substring, counterparty/message/comment),
// limit (<=500, default 100), offset.
//
// @Summary      Browse processed transactions
// @Description  Requires the list-transactions role. All filters optional and combinable. bank_account_color is the transaction's bank account color (#RRGGBB), null if unset.
// @Tags         transactions
// @Security     BearerAuth
// @Produce      json
// @Param        assigned       query  bool    false  "true = has a member match, false = the unassigned worklist"
// @Param        direction      query  string  false  "incoming or outgoing"
// @Param        category_id    query  string  false  "Category UUID"
// @Param        include_children  query  bool  false  "With category_id: also match that category's sub-categories. Default false"
// @Param        matched_by     query  string  false  "variable_symbol, manual, or amount_heuristic"
// @Param        member_number  query  int     false  "One member's transactions"
// @Param        from           query  string  false  "YYYY-MM-DD, inclusive"
// @Param        to             query  string  false  "YYYY-MM-DD, inclusive"
// @Param        search         query  string  false  "Case-insensitive substring match against counterparty name/number or message/comment"
// @Param        limit          query  int     false  "Default 100, capped at 500"
// @Param        offset         query  int     false  "Default 0"
// @Success      200  {object}  handler.transactionsResponse
// @Failure      400,401,403  {object}  handler.errorResponse
// @Router       /transactions [get]
func ListTransactions(queries *db.Queries) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		queryParams := r.URL.Query()

		params := db.ListTransactionsParams{
			Lim: transactionsDefaultLimit,
			Off: 0,
		}

		switch queryParams.Get("assigned") {
		case "":
		case "true":
			t := true
			params.Assigned = &t
		case "false":
			f := false
			params.Assigned = &f
		default:
			writeError(w, http.StatusBadRequest, "assigned must be true or false")
			return
		}

		var ok bool
		if params.Direction, ok = enumParam(queryParams.Get("direction"), validDirections); !ok {
			writeError(w, http.StatusBadRequest, "invalid direction")
			return
		}
		if s := queryParams.Get("category_id"); s != "" {
			categoryID, ok := categoryid.Parse(s)
			if !ok {
				writeError(w, http.StatusBadRequest, "invalid category_id")
				return
			}
			params.CategoryID = categoryID
		}
		if params.IncludeChildren, ok = boolParam(queryParams.Get("include_children")); !ok {
			writeError(w, http.StatusBadRequest, "include_children must be true or false")
			return
		}
		if params.MatchedBy, ok = enumParam(queryParams.Get("matched_by"), validMatchedBy); !ok {
			writeError(w, http.StatusBadRequest, "invalid matched_by")
			return
		}

		if s := queryParams.Get("member_number"); s != "" {
			n, err := strconv.ParseInt(s, 10, 32)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid member_number")
				return
			}
			v := int32(n)
			params.MemberNumber = &v
		}

		if params.DateFrom, ok = dateParam(queryParams.Get("from")); !ok {
			writeError(w, http.StatusBadRequest, "from must be YYYY-MM-DD")
			return
		}
		if params.DateTo, ok = dateParam(queryParams.Get("to")); !ok {
			writeError(w, http.StatusBadRequest, "to must be YYYY-MM-DD")
			return
		}

		if s := queryParams.Get("search"); s != "" {
			params.Search = &s
		}

		if s := queryParams.Get("limit"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 {
				writeError(w, http.StatusBadRequest, "limit must be a positive integer")
				return
			}
			if n > transactionsMaxLimit {
				n = transactionsMaxLimit
			}
			params.Lim = int32(n)
		}
		if s := queryParams.Get("offset"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 {
				writeError(w, http.StatusBadRequest, "offset must be a non-negative integer")
				return
			}
			params.Off = int32(n)
		}

		rows, err := queries.ListTransactions(r.Context(), params)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list transactions")
			return
		}

		response := transactionsResponse{
			Limit:        params.Lim,
			Offset:       params.Off,
			Transactions: make([]transactionListItem, 0, len(rows)),
		}
		if len(rows) > 0 {
			response.Total = rows[0].TotalCount
		}
		for _, row := range rows {
			response.Transactions = append(response.Transactions, transactionListItem{
				ID:                   row.ID,
				TransactionDate:      row.TransactionDate.Format("2006-01-02"),
				Amount:               row.Amount,
				Currency:             row.Currency,
				Direction:            row.Direction,
				CategoryID:           row.CategoryID,
				Category:             row.Category,
				MemberNumber:         row.MemberNumber,
				MatchedBy:            row.MatchedBy,
				CategorySetManually:  row.CategorySetManually,
				IsPublicVisible:      row.IsPublicVisible,
				VariableSymbol:       row.VariableSymbol,
				SpecificSymbol:       row.SpecificSymbol,
				ConstantSymbol:       row.ConstantSymbol,
				CounterAccountNumber: row.CounterAccountNumber,
				CounterAccountName:   row.CounterAccountName,
				MessageForRecipient:  row.MessageForRecipient,
				UserIdentification:   row.UserIdentification,
				Comment:              row.Comment,
				AdminComment:         row.AdminComment,
				BankAccountColor:     row.BankAccountColor,
			})
		}

		writeJSON(w, http.StatusOK, response)
	}
}

// enumParam returns (nil, true) for an empty value, (&v, true) if v is in
// allowed, and (nil, false) if v is set but not allowed.
func enumParam(v string, allowed []string) (*string, bool) {
	if v == "" {
		return nil, true
	}
	for _, a := range allowed {
		if v == a {
			return &v, true
		}
	}
	return nil, false
}

// boolParam parses an optional true|false query param. Empty -> false, ok.
// Anything else -> ok false.
func boolParam(v string) (bool, bool) {
	switch v {
	case "":
		return false, true
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

// dateParam parses an optional YYYY-MM-DD query param into a pgtype.Date.
// Empty -> zero (invalid) Date, ok. Malformed -> ok false.
func dateParam(v string) (pgtype.Date, bool) {
	if v == "" {
		return pgtype.Date{}, true
	}
	t, err := time.Parse("2006-01-02", v)
	if err != nil {
		return pgtype.Date{}, false
	}
	return pgtype.Date{Time: t, Valid: true}, true
}

// --- Transaction detail + manual assignment -------------------------------------

type monthRef struct {
	Year  int `json:"year"`
	Month int `json:"month"`
}

type transactionDetail struct {
	transactionListItem
	CoveredMonths []monthRef `json:"covered_months"`
}

type assignTransactionRequest struct {
	MemberNumber *int32      `json:"member_number"` // optional; omit for a category-only edit, no member match
	CategoryID   pgtype.UUID `json:"category_id"`   // optional, defaults to membership_fee
	Covers       []monthRef  `json:"covers"`        // optional; empty = the transaction's own month
	AdminComment *string     `json:"admin_comment"` // optional staff note; omit or empty string to clear, full overwrite like member_number
}

func parseTransactionID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return 0, false
	}
	return id, true
}

func detailRowToItem(row db.GetTransactionDetailRow) transactionListItem {
	return transactionListItem{
		ID:                   row.ID,
		TransactionDate:      row.TransactionDate.Format("2006-01-02"),
		Amount:               row.Amount,
		Currency:             row.Currency,
		Direction:            row.Direction,
		CategoryID:           row.CategoryID,
		Category:             row.Category,
		MemberNumber:         row.MemberNumber,
		MatchedBy:            row.MatchedBy,
		CategorySetManually:  row.CategorySetManually,
		IsPublicVisible:      row.IsPublicVisible,
		VariableSymbol:       row.VariableSymbol,
		SpecificSymbol:       row.SpecificSymbol,
		ConstantSymbol:       row.ConstantSymbol,
		CounterAccountNumber: row.CounterAccountNumber,
		CounterAccountName:   row.CounterAccountName,
		MessageForRecipient:  row.MessageForRecipient,
		UserIdentification:   row.UserIdentification,
		Comment:              row.Comment,
		AdminComment:         row.AdminComment,
		BankAccountColor:     row.BankAccountColor,
	}
}

func writeTransactionDetail(w http.ResponseWriter, r *http.Request, queries *db.Queries, id int64) {
	row, err := queries.GetTransactionDetail(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load transaction")
		return
	}
	cov, err := queries.ListCoverageForTransaction(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load coverage")
		return
	}
	detail := transactionDetail{
		transactionListItem: detailRowToItem(row),
		CoveredMonths:       make([]monthRef, 0, len(cov)),
	}
	for _, c := range cov {
		detail.CoveredMonths = append(detail.CoveredMonths, monthRef{Year: int(c.CoversYear), Month: int(c.CoversMonth)})
	}
	writeJSON(w, http.StatusOK, detail)
}

// GetTransaction handles GET /transactions/{id} — one transaction with its
// covered months, for the browser's detail / edit view.
//
// @Summary      Get one transaction's detail
// @Description  Requires the list-transactions role.
// @Tags         transactions
// @Security     BearerAuth
// @Produce      json
// @Param        id  path  int  true  "processed_transactions ID"
// @Success      200  {object}  handler.transactionDetail
// @Failure      400,401,403  {object}  handler.errorResponse
// @Failure      404  {object}  handler.errorResponse
// @Router       /transactions/{id} [get]
func GetTransaction(queries *db.Queries) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseTransactionID(r)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid id")
			return
		}
		if _, err := queries.GetTransactionDetail(r.Context(), id); errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "transaction not found")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load transaction")
			return
		}
		writeTransactionDetail(w, r, queries, id)
	}
}

// AssignTransaction handles PUT /transactions/{id}/assignment — manual
// categorization, in one DB transaction. member_number is optional: a lot of transactions
// (other_income/other_expense, even some salary rows) aren't tied to any
// member, so this also serves as a category-only edit — omit member_number
// to just change the category without matching anyone. matched_by is set to
// 'manual' when a member is given, NULL otherwise. For category=membership_fee
// *with* a member, the coverage rows are replaced with `covers` (or the month
// before the transaction's own when `covers` is empty — dues are paid a month
// in arrears); no member
// or a non-fee category carries no coverage. A month may also be covered by
// other transactions (dues split across payments). admin_comment is a full overwrite too,
// independent of member/category/covers — omit or send "" to clear it.
//
// @Summary      Manually match/categorize a transaction
// @Description  Requires the manage-transactions role. member_number optional (category-only edit if omitted); covers optional (defaults to the month before the transaction's own); admin_comment optional staff note, omit or empty string to clear.
// @Tags         transactions
// @Security     BearerAuth
// @Accept       json
// @Produce      json
// @Param        id       path  int                                true  "processed_transactions ID"
// @Param        request  body  handler.assignTransactionRequest  true  "New member/category/coverage/admin_comment"
// @Success      200  {object}  handler.transactionDetail
// @Failure      400,401,403  {object}  handler.errorResponse
// @Failure      404  {object}  handler.errorResponse
// @Router       /transactions/{id}/assignment [put]
func AssignTransaction(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseTransactionID(r)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid id")
			return
		}

		var request assignTransactionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if request.MemberNumber != nil && *request.MemberNumber < 1 {
			writeError(w, http.StatusBadRequest, "member_number must be positive")
			return
		}

		categoryID := categoryid.MembershipFee
		if request.CategoryID.Valid {
			categoryID = request.CategoryID
		}
		coverable := categoryID == categoryid.MembershipFee && request.MemberNumber != nil
		if len(request.Covers) > 0 {
			if categoryID != categoryid.MembershipFee {
				writeError(w, http.StatusBadRequest, "covers is only valid for category membership_fee")
				return
			}
			if request.MemberNumber == nil {
				writeError(w, http.StatusBadRequest, "covers requires a member_number")
				return
			}
		}
		maxYear := time.Now().Year() + 1
		for _, m := range request.Covers {
			if m.Month < 1 || m.Month > 12 || m.Year < 2000 || m.Year > maxYear {
				writeError(w, http.StatusBadRequest, "invalid covers entry")
				return
			}
		}

		queries := db.New(pool)

		if request.MemberNumber != nil {
			exists, err := queries.MemberExists(r.Context(), *request.MemberNumber)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to check member")
				return
			}
			if !exists {
				writeError(w, http.StatusBadRequest, "member_number does not exist")
				return
			}
		}

		categoryExists, err := queries.CategoryExists(r.Context(), categoryID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to check category")
			return
		}
		if !categoryExists {
			writeError(w, http.StatusBadRequest, "invalid category")
			return
		}

		detail, err := queries.GetTransactionDetail(r.Context(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "transaction not found")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load transaction")
			return
		}

		var months []monthRef
		if coverable {
			if len(request.Covers) > 0 {
				months = request.Covers
			} else {
				// Dues for month M are paid during month M+1 — default to
				// the month before the transaction's own, same convention
				// processOne uses for automatic matches. Explicit `covers`
				// above overrides this, same as it overrides the automatic case.
				coveredMonth := detail.TransactionDate.AddDate(0, -1, 0)
				months = []monthRef{{Year: coveredMonth.Year(), Month: int(coveredMonth.Month())}}
			}
		}

		tx, err := pool.Begin(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to start transaction")
			return
		}
		defer tx.Rollback(r.Context())
		txQueries := db.New(tx)

		var matchedBy *string
		if request.MemberNumber != nil {
			manual := "manual"
			matchedBy = &manual
		}

		adminComment := request.AdminComment
		if adminComment != nil && *adminComment == "" {
			adminComment = nil
		}

		if _, err := txQueries.AssignTransactionToMember(r.Context(), db.AssignTransactionToMemberParams{
			ID:           id,
			MemberNumber: request.MemberNumber,
			CategoryID:   categoryID,
			MatchedBy:    matchedBy,
			AdminComment: adminComment,
		}); errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "transaction not found")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to assign transaction")
			return
		}

		if err := txQueries.DeleteCoverageForTransaction(r.Context(), id); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to clear coverage")
			return
		}

		for _, m := range months {
			if err := txQueries.InsertCoverageRow(r.Context(), db.InsertCoverageRowParams{
				ProcessedTransactionID: id,
				MemberNumber:           *request.MemberNumber,
				CoversYear:             int32(m.Year),
				CoversMonth:            int16(m.Month),
			}); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to write coverage")
				return
			}
		}

		if err := tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit")
			return
		}

		writeTransactionDetail(w, r, queries, id)
	}
}

// UnassignTransaction handles DELETE /transactions/{id}/assignment — clears the
// member match and matched_by, deletes the transaction's payment_coverage rows,
// resets category to the direction-based default (other_income /
// other_expense) and category_set_manually to false, so rule re-applies may
// touch it again. Doesn't run the rules itself. One DB transaction.
//
// @Summary      Reset a transaction to automatic
// @Description  Requires the manage-transactions role. Clears member/matched_by and category_set_manually, deletes coverage rows, resets category to the direction default. Rules are not re-run.
// @Tags         transactions
// @Security     BearerAuth
// @Param        id  path  int  true  "processed_transactions ID"
// @Success      204  "no content"
// @Failure      400,401,403  {object}  handler.errorResponse
// @Failure      404  {object}  handler.errorResponse
// @Router       /transactions/{id}/assignment [delete]
func UnassignTransaction(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseTransactionID(r)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid id")
			return
		}

		queries := db.New(pool)
		detail, err := queries.GetTransactionDetail(r.Context(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "transaction not found")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load transaction")
			return
		}

		categoryID := processing.FallbackCategory(detail.Direction)

		tx, err := pool.Begin(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to start transaction")
			return
		}
		defer tx.Rollback(r.Context())
		txQueries := db.New(tx)

		if err := txQueries.DeleteCoverageForTransaction(r.Context(), id); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to clear coverage")
			return
		}
		if _, err := txQueries.UnassignTransaction(r.Context(), db.UnassignTransactionParams{
			ID:         id,
			CategoryID: categoryID,
		}); errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "transaction not found")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to unassign transaction")
			return
		}

		if err := tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit")
			return
		}

		w.WriteHeader(http.StatusNoContent)
	}
}

type categoryTotal struct {
	CategoryID pgtype.UUID `json:"category_id"`
	Category   string      `json:"category"` // name, for display
	Currency   string      `json:"currency"`
	Total      string      `json:"total"`
}

type currencyTotal struct {
	Currency string `json:"currency"`
	Total    string `json:"total"`
}

type categorySummaryResponse struct {
	Incoming []categoryTotal `json:"incoming"`
	Outgoing []categoryTotal `json:"outgoing"`
	// CurrentBalance is a live snapshot (sum of every bank_accounts.balance,
	// grouped by currency, as of each account's own last successful sync —
	// see UpdateBankAccountBalance), not scoped by from/to like
	// Incoming/Outgoing are — there's no "balance as of a date range", only
	// "balance right now".
	CurrentBalance []currencyTotal `json:"current_balance"`
}

// CategorySummary handles GET /transactions/summary — totals grouped by
// category and direction for the budgeting view. Optional from/to (YYYY-MM-DD, inclusive)
// query params scope it to a date range, same convention as ListTransactions.
// Optional rollup=true folds each sub-category's total into its parent's.
// Gated by RoleViewBudget rather than RoleListTransactions: unlike the
// transaction browser, this never returns a member_number, counterparty, or
// any other per-transaction detail — only category/currency/total — so it's
// meant to be safe for every member to see, not just admins.
//
// @Summary      Budgeting totals by category
// @Description  Requires the view-budget role. Grouped by direction/category/currency only — no member_number or counterparty, safe for wide member-facing use. current_balance is a live total across every bank account (grouped by currency), not scoped by from/to.
// @Tags         transactions
// @Security     BearerAuth
// @Produce      json
// @Param        from  query  string  false  "YYYY-MM-DD, inclusive"
// @Param        to    query  string  false  "YYYY-MM-DD, inclusive"
// @Param        rollup  query  bool  false  "true = report sub-categories under their parent category. Default false"
// @Success      200  {object}  handler.categorySummaryResponse
// @Failure      400,401,403  {object}  handler.errorResponse
// @Router       /transactions/summary [get]
func CategorySummary(queries *db.Queries) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		queryParams := r.URL.Query()

		dateFrom, ok := dateParam(queryParams.Get("from"))
		if !ok {
			writeError(w, http.StatusBadRequest, "from must be YYYY-MM-DD")
			return
		}
		dateTo, ok := dateParam(queryParams.Get("to"))
		if !ok {
			writeError(w, http.StatusBadRequest, "to must be YYYY-MM-DD")
			return
		}

		rollup, ok := boolParam(queryParams.Get("rollup"))
		if !ok {
			writeError(w, http.StatusBadRequest, "rollup must be true or false")
			return
		}

		rows, err := queries.GetTransactionCategorySummary(r.Context(), db.GetTransactionCategorySummaryParams{
			DateFrom:                   dateFrom,
			DateTo:                     dateTo,
			Rollup:                     rollup,
			InternalTransferCategoryID: categoryid.InternalTransfer,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to summarize transactions")
			return
		}

		balanceRows, err := queries.GetTotalBalance(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to total account balances")
			return
		}

		response := categorySummaryResponse{
			Incoming:       make([]categoryTotal, 0),
			Outgoing:       make([]categoryTotal, 0),
			CurrentBalance: make([]currencyTotal, 0),
		}
		for _, row := range rows {
			total := categoryTotal{CategoryID: row.CategoryID, Category: row.Category, Currency: row.Currency, Total: row.Total}
			if row.Direction == "incoming" {
				response.Incoming = append(response.Incoming, total)
			} else {
				response.Outgoing = append(response.Outgoing, total)
			}
		}
		for _, row := range balanceRows {
			response.CurrentBalance = append(response.CurrentBalance, currencyTotal{Currency: row.Currency, Total: row.Total})
		}

		writeJSON(w, http.StatusOK, response)
	}
}
