package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kubik/bank-system/internal/db"
	"github.com/kubik/bank-system/internal/dbtest"
	"github.com/kubik/bank-system/internal/dues"
	"github.com/kubik/bank-system/internal/keycloak"
	"github.com/kubik/bank-system/internal/keycloaktest"
	"github.com/kubik/bank-system/internal/spd"
)

var qrTestRates = dues.Rates{Full: 340, Reduced70: 238, Reduced10: 50}

// IBAN derived from the QR fixture account's number 9300000030 (bank code 2010).
const qrTestIBAN = "CZ5920100000009300000030"

// seedQRAccount creates a bank account and marks it for QR payments.
func seedQRAccount(t *testing.T, queries *db.Queries) {
	t.Helper()
	account := seedBankAccount(t, queries, "9300000030")
	if err := queries.SetQRPrimaryBankAccount(context.Background(), account.ID); err != nil {
		t.Fatalf("SetQRPrimaryBankAccount: %v", err)
	}
}

// seedOwingMember creates a member liable July–September 2026 who paid
// nothing: three months at the full rate. A fixed window (not one relative to
// today) so the owed months don't depend on when or in which time zone the
// test runs.
func seedOwingMember(t *testing.T, queries *db.Queries, memberNumber int32, workplaceSub string) {
	t.Helper()
	params := db.UpsertMemberParams{
		MemberNumber: memberNumber,
		FeeStartDate: pgtype.Date{Time: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), Valid: true},
		FeeStopDate:  pgtype.Date{Time: time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC), Valid: true},
		Active:       true,
	}
	if workplaceSub != "" {
		if err := params.WorkplaceExecutiveCommitteeSub.Scan(workplaceSub); err != nil {
			t.Fatalf("parsing workplace sub: %v", err)
		}
	}
	if err := queries.UpsertMember(context.Background(), params); err != nil {
		t.Fatalf("UpsertMember: %v", err)
	}
}

func requestQR(t *testing.T, provider *keycloaktest.Provider, queries *db.Queries, claims *keycloak.Claims, memberNumber int32, query string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/payments/x/qr"+query, nil)
	request = request.WithContext(withClaims(request.Context(), claims, "fake-token"))
	request.SetPathValue("member_number", itoa(memberNumber))
	PaymentQR(provider.Provider, queries, qrTestRates)(recorder, request)
	return recorder
}

func decodeQR(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", recorder.Code, recorder.Body)
	}
	var got qrPaymentResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	return got.SPD
}

func TestPaymentQR_MissingDues(t *testing.T) {
	queries := dbtest.Tx(t)
	provider := keycloaktest.New(t)
	seedQRAccount(t, queries)
	seedOwingMember(t, queries, 900501, "")

	got := decodeQR(t, requestQR(t, provider, queries, adminClaims(), 900501, "?type=missing-dues"))
	want := "SPD*1.0*ACC:" + qrTestIBAN + "*AM:1020.00*CC:CZK*X-VS:900501*X-KS:4710*MSG:ICT UNION MEMBERSHIP DUES"
	if got != want {
		t.Errorf("spd = %q, want %q", got, want)
	}
}

func TestPaymentQR_StandingOrder(t *testing.T) {
	queries := dbtest.Tx(t)
	provider := keycloaktest.New(t)
	seedQRAccount(t, queries)
	seedOwingMember(t, queries, 900502, "")

	got := decodeQR(t, requestQR(t, provider, queries, adminClaims(), 900502, "?type=standing-order"))
	firstPayment := spd.NextStandingOrderDate(time.Now().In(pragueLocation)).Format("20060102")
	want := "SPD*1.0*ACC:" + qrTestIBAN + "*AM:340.00*CC:CZK*X-VS:900502*X-KS:4710*MSG:ICT UNION MEMBERSHIP DUES*DT:" + firstPayment + "*FRQ:1M"
	if got != want {
		t.Errorf("spd = %q, want %q", got, want)
	}
}

// Also pins the API-wide error body shape.
func TestPaymentQR_UnknownMemberErrorBody(t *testing.T) {
	queries := dbtest.Tx(t)
	provider := keycloaktest.New(t)
	seedQRAccount(t, queries)

	recorder := requestQR(t, provider, queries, adminClaims(), 999999, "?type=missing-dues")
	want := `{"error":{"code":404,"description":"Not Found","reason":"member not found"}}`
	if got := strings.TrimSpace(recorder.Body.String()); recorder.Code != http.StatusNotFound || got != want {
		t.Errorf("status = %d, body = %s; want 404, %s", recorder.Code, got, want)
	}
}

func TestPaymentQR_NothingOwed(t *testing.T) {
	queries := dbtest.Tx(t)
	provider := keycloaktest.New(t)
	seedQRAccount(t, queries)
	seedMember(t, queries, 900503, nil) // not yet liable

	recorder := requestQR(t, provider, queries, adminClaims(), 900503, "?type=missing-dues")
	if recorder.Code != http.StatusNoContent || recorder.Body.Len() != 0 {
		t.Errorf("missing-dues: status = %d, body = %s; want 204, empty", recorder.Code, recorder.Body.String())
	}
	// A standing order still makes sense for someone who owes nothing.
	decodeQR(t, requestQR(t, provider, queries, adminClaims(), 900503, "?type=standing-order"))
}

func TestPaymentQR_Errors(t *testing.T) {
	tests := []struct {
		name         string
		seedAccount  bool
		memberNumber int32
		query        string
		wantStatus   int
	}{
		{"missing type", true, 900504, "", http.StatusBadRequest},
		{"unknown type", true, 900504, "?type=everything", http.StatusBadRequest},
		{"unknown member", true, 999999, "?type=standing-order", http.StatusNotFound},
		{"no account marked for QR payments", false, 900504, "?type=standing-order", http.StatusInternalServerError},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			queries := dbtest.Tx(t)
			provider := keycloaktest.New(t)
			if test.seedAccount {
				seedQRAccount(t, queries)
			}
			seedOwingMember(t, queries, 900504, "")

			if recorder := requestQR(t, provider, queries, adminClaims(), test.memberNumber, test.query); recorder.Code != test.wantStatus {
				t.Errorf("status = %d, want %d, body = %s", recorder.Code, test.wantStatus, recorder.Body)
			}
		})
	}
}

func TestPaymentQR_WorkplaceRep(t *testing.T) {
	const workplaceSub = "77777777-7777-7777-7777-777777777777"
	const otherWorkplaceSub = "88888888-8888-8888-8888-888888888888"

	tests := []struct {
		name          string
		seedWorkplace string
		wantStatus    int
	}{
		{"member of the rep's workplace", workplaceSub, http.StatusOK},
		{"member of another workplace", otherWorkplaceSub, http.StatusForbidden},
		{"member with no workplace", "", http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			queries := dbtest.Tx(t)
			provider := keycloaktest.New(t)
			provider.SetGroups([]string{workplaceSub})
			seedQRAccount(t, queries)
			seedOwingMember(t, queries, 900505, test.seedWorkplace)

			if recorder := requestQR(t, provider, queries, workplaceRepClaims(), 900505, "?type=missing-dues"); recorder.Code != test.wantStatus {
				t.Errorf("status = %d, want %d, body = %s", recorder.Code, test.wantStatus, recorder.Body)
			}
		})
	}
}

func TestMyPaymentQR(t *testing.T) {
	const sub = "99999999-9999-9999-9999-999999999999"

	tests := []struct {
		name       string
		subject    string
		query      string
		wantStatus int
		wantSPD    string
	}{
		{"own missing dues", sub, "?type=missing-dues", http.StatusOK,
			"SPD*1.0*ACC:" + qrTestIBAN + "*AM:1020.00*CC:CZK*X-VS:900506*X-KS:4710*MSG:ICT UNION MEMBERSHIP DUES"},
		{"no member for sub", "22222222-2222-2222-2222-222222222222", "?type=missing-dues", http.StatusForbidden, ""},
		{"unknown type", sub, "?type=everything", http.StatusBadRequest, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			queries := dbtest.Tx(t)
			seedQRAccount(t, queries)
			params := db.UpsertMemberParams{
				MemberNumber: 900506,
				FeeStartDate: pgtype.Date{Time: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), Valid: true},
				FeeStopDate:  pgtype.Date{Time: time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC), Valid: true},
				Active:       true,
			}
			if err := params.Sub.Scan(sub); err != nil {
				t.Fatalf("parsing sub: %v", err)
			}
			if err := queries.UpsertMember(context.Background(), params); err != nil {
				t.Fatalf("UpsertMember: %v", err)
			}

			recorder := httptest.NewRecorder()
			request := withFakeClaims(httptest.NewRequest(http.MethodGet, "/payments/me/qr"+test.query, nil), test.subject)
			MyPaymentQR(queries, qrTestRates)(recorder, request)
			if recorder.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", recorder.Code, test.wantStatus, recorder.Body)
			}
			if test.wantSPD != "" {
				if got := decodeQR(t, recorder); got != test.wantSPD {
					t.Errorf("spd = %q, want %q", got, test.wantSPD)
				}
			}
		})
	}
}
