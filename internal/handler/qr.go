package handler

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"
	_ "time/tzdata" // Europe/Prague must load even where the host has no zoneinfo

	"github.com/jackc/pgx/v5"

	"github.com/kubik/bank-system/internal/db"
	"github.com/kubik/bank-system/internal/dues"
	"github.com/kubik/bank-system/internal/keycloak"
	"github.com/kubik/bank-system/internal/spd"
)

// pragueLocation decides "today" for a standing order's start date —
// the server's own clock may run in UTC, a day behind just after midnight.
var pragueLocation = func() *time.Location {
	location, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		panic(err)
	}
	return location
}()

const (
	qrTypeMissingDues   = "missing-dues"
	qrTypeStandingOrder = "standing-order"
)

type qrPaymentResponse struct {
	// SPD is the "QR Platba" string to encode into the QR code as is.
	SPD string `json:"spd"`
}

// PaymentQR handles GET /payments/{member_number}/qr — the "QR Platba"
// (Short Payment Descriptor) string for a member's dues, built on demand and
// never stored. type=missing-dues pays everything the member owes now;
// type=standing-order sets up the monthly fee starting today.
// Amounts come from internal/dues, the account from the bank account marked
// is_qr_primary. Same access rule as PaymentHistory.
//
// @Summary      Get a QR payment string for a member's dues
// @Description  Requires payment-history (any member) or view-workplace-payment-history (own workplace's members only). type=missing-dues: one payment of everything owed (204 with no body if nothing is owed). type=standing-order: monthly fee, starting today.
// @Tags         payments
// @Security     BearerAuth
// @Produce      json
// @Param        member_number  path   int     true  "Member number"
// @Param        type           query  string  true  "missing-dues or standing-order"
// @Success      200  {object}  handler.qrPaymentResponse
// @Success      204  "type=missing-dues and nothing is owed"
// @Failure      400,401,403  {object}  handler.errorResponse
// @Failure      404  {object}  handler.errorResponse  "unknown member"
// @Failure      500  {object}  handler.errorResponse  "no bank account marked for QR payments"
// @Router       /payments/{member_number}/qr [get]
func PaymentQR(provider *keycloak.Provider, queries *db.Queries, rates dues.Rates) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		memberNumber, err := strconv.ParseInt(r.PathValue("member_number"), 10, 32)
		if err != nil || memberNumber < 1 {
			writeError(w, http.StatusBadRequest, "invalid member_number")
			return
		}
		qrType := r.URL.Query().Get("type")
		if qrType != qrTypeMissingDues && qrType != qrTypeStandingOrder {
			writeError(w, http.StatusBadRequest, "type must be missing-dues or standing-order")
			return
		}

		if !authorizeMemberAccess(w, r, provider, queries, int32(memberNumber)) {
			return
		}
		exists, err := queries.MemberExists(r.Context(), int32(memberNumber))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to check member")
			return
		}
		if !exists {
			writeError(w, http.StatusNotFound, "member not found")
			return
		}

		writePaymentQR(w, r, queries, rates, int32(memberNumber), qrType)
	}
}

// MyPaymentQR handles GET /payments/me/qr — the self-service counterpart to
// PaymentQR for the members' panel. The member comes from the token's sub
// (as in MyPaymentHistory), so no role is needed.
//
// @Summary      Get a QR payment string for the caller's own dues
// @Description  Requires only a valid token — no role. Resolves the member from the token's sub. Same behavior as GET /payments/{member_number}/qr.
// @Tags         payments
// @Security     BearerAuth
// @Produce      json
// @Param        type  query  string  true  "missing-dues or standing-order"
// @Success      200  {object}  handler.qrPaymentResponse
// @Success      204  "type=missing-dues and nothing is owed"
// @Failure      400,401  {object}  handler.errorResponse
// @Failure      403  {object}  handler.errorResponse  "token has no valid sub, or no member found for it"
// @Failure      500  {object}  handler.errorResponse  "no bank account marked for QR payments"
// @Router       /payments/me/qr [get]
func MyPaymentQR(queries *db.Queries, rates dues.Rates) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		qrType := r.URL.Query().Get("type")
		if qrType != qrTypeMissingDues && qrType != qrTypeStandingOrder {
			writeError(w, http.StatusBadRequest, "type must be missing-dues or standing-order")
			return
		}
		memberNumber, ok := memberNumberFromToken(w, r, queries)
		if !ok {
			return
		}
		writePaymentQR(w, r, queries, rates, memberNumber, qrType)
	}
}

// writePaymentQR builds and writes the QR payment for an already authorized,
// existing member — shared by PaymentQR and MyPaymentQR.
func writePaymentQR(w http.ResponseWriter, r *http.Request, queries *db.Queries, rates dues.Rates, memberNumber int32, qrType string) {
	account, err := queries.GetQRPrimaryBankAccount(r.Context())
	if errors.Is(err, pgx.ErrNoRows) {
		log.Printf("payment qr: no bank account is marked for QR payments")
		writeError(w, http.StatusInternalServerError, "no bank account is marked for QR payments")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load QR bank account")
		return
	}
	iban, err := spd.AccountIBAN(account.Iban, account.FioAccountID)
	if err != nil {
		log.Printf("payment qr: %v", err)
		writeError(w, http.StatusInternalServerError, "the bank account for QR payments has no valid IBAN")
		return
	}

	memberDues, err := dues.Calculate(r.Context(), queries, rates, memberNumber)
	if err != nil {
		log.Printf("payment qr: member_number=%d: %v", memberNumber, err)
		writeError(w, http.StatusInternalServerError, "failed to calculate dues")
		return
	}

	amount := memberDues.Monthly
	var standingOrderStart time.Time
	if qrType == qrTypeStandingOrder {
		standingOrderStart = spd.NextStandingOrderDate(time.Now().In(pragueLocation))
	} else {
		if memberDues.Missing == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		amount = memberDues.Missing
	}

	payment, err := spd.Build(iban, amount, memberNumber, standingOrderStart)
	if err != nil {
		log.Printf("payment qr: member_number=%d: %v", memberNumber, err)
		writeError(w, http.StatusInternalServerError, "failed to build QR payment")
		return
	}
	writeJSON(w, http.StatusOK, qrPaymentResponse{SPD: payment})
}
