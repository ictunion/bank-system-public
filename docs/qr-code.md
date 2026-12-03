# QR Payment Codes for Union Dues

Plan for generating Czech "QR Platba" codes that pre-fill a dues payment in a
member's mobile banking app. The bank-system builds the payment string and
returns it from a new endpoint. Melon Head draws the QR code and offers it as a
PNG download.

Two codes per member:

- **`missing-dues`**: a one-off payment of everything the member owes.
- **`standing-order`**: a monthly standing order for future dues. This is what
  the "How members should pay their dues" box on the Missing Dues page already
  recommends.

## Background: the SPD format

QR Platba is the Czech Banking Association's (ČBA) Short Payment Descriptor
standard. The current version is 1.2 (January 2021); the string header still
reads `SPD*1.0*`. The QR code holds a plain text string:

```
SPD*1.0*ACC:CZ6508000000001122334455*AM:1200.00*CC:CZK*X-VS:42*X-KS:4710*MSG:ICT UNION MEMBERSHIP DUES
```

- The string starts with `SPD*1.0*`, followed by `KEY:VALUE` pairs separated
  by `*`. Key order does not matter.
- A literal `*` inside a value must be escaped as `%2A`.
- Keep values uppercase ASCII without diacritics. Some banking apps garble
  accented characters, and alphanumeric content makes a smaller QR code.

| Key | Meaning | Our value |
|---|---|---|
| `ACC` | Recipient account as an IBAN (optionally `+BIC`). Required. | Union account IBAN |
| `AM` | Amount, decimal dot, at most 2 decimals | Depends on the fee rule (step 1) |
| `CC` | Currency, ISO 4217 | `CZK` |
| `X-VS` | Variable symbol, up to 10 digits | Member number |
| `X-KS` | Constant symbol, up to 10 digits | `4710` |
| `MSG` | Message for the recipient, up to 60 characters | e.g. `ICT UNION MEMBERSHIP DUES` |
| `RN` | Recipient name, up to 35 characters | Optional, e.g. `ODBOROVA ORGANIZACE ICT` |
| `DT` | Due date, `YYYYMMDD` | Optional |
| `FRQ` | Standing-order frequency (`1M` = monthly) | `1M` for `standing-order` only |

Field limits and the full key list come from secondary sources (Wikipedia, the
KB client format, open-source libraries). Check them against the ČBA PDF
before implementing.

**Unverified:** how many Czech banking apps honour `FRQ` and set up a standing
order, rather than making a single payment. Test it in the apps our members
use before relying on it (step 6).

References:

- [ČBA standard for QR codes, January 2021 (PDF)](https://cbaonline.cz/upload/1408-standard-qr-kody-leden-2021.pdf)
- [KB client format for QR payments (PDF)](https://www.kb.cz/getmedia/35265715-fe8e-4df9-9212-beaf625ba417/Klientsky-format-pro-QR-platbu-v-KB-pdf.pdf)
- [Short Payment Descriptor – Wikipedia](https://en.wikipedia.org/wiki/Short_Payment_Descriptor)
- [spayd-js](https://cdn.jsdelivr.net/npm/spayd@3.0.4/README.md) and [payment-qr-code-php](https://packagist.org/packages/rajtik76/payment-qr-code-php): reference implementations

## Step 1: Decide the fee rule (open)

Nothing calculates a money amount yet. The missing-dues endpoints return only
`member_number`, `total_missed_months` and `has_ever_paid`. Orca stores no fee
or salary data. The fee itself is only described in the FAQ
(https://ictunion.cz/en/faq/#09-union-fees).

Both codes need an amount:

- `missing-dues`: the total owed across the member's missed months.
- `standing-order`: the monthly fee.

Candidate rules:

- a flat monthly fee × missed months
- the member's last paid monthly amount × missed months (no amount for members
  who have never paid)
- a fee the member declares, stored somewhere

**Decision (implemented in `internal/dues`):** a per-month fee inferred from
what the member last paid.

- Months up to December 2023: a flat 250 CZK for everyone.
- January 2024 to June 2026: a flat 300 CZK for everyone.
- Months from July 2026: look at the member's latest paid month after June
  2026 (per-month amount: a lump sum is split across the months it covers, a
  month paid in several transfers is summed, rounded to whole CZK). If it is exactly the 70% rate
  (238), every such month is 238. If it is below the 10% limit (50), it is the
  member's own reduced rate (sick leave, students, unemployed pay 25–34). Any
  other amount, or no payment after June 2026, means the full rate (340).
- `missing-dues` = sum over the missed months; `standing-order` = the
  July-2026-onward monthly fee.
- Rates come from config: `FEE_FULL_RATE` (340), `FEE_REDUCED_RATE_70` (238),
  `FEE_REDUCED_RATE_10` (50, the exclusive upper limit of a self-chosen amount).

## Step 2: Mark the primary account for QR codes

**Done:** `bank_accounts.is_qr_primary`, `PATCH /account/{id}` with `is_qr_primary: true`, a checkbox in the edit dialog
on the Bank Accounts tab, IBAN via `spd.AccountIBAN` (stored IBAN, else derived
with Fio's bank code 2010). Reading the flagged account is left to step 4.

The bank-system already stores the union's bank accounts in its database. Add
a flag that marks which one goes into `ACC`:

1. **Migration:** add a boolean column (e.g. `is_qr_primary`, default `false`)
   to the bank accounts table. Add a partial unique index
   (`UNIQUE … WHERE is_qr_primary`) so at most one account can hold the flag.
   Set the flag on the first account (the oldest by id) in the same migration.
2. **Bank-system UI:** let admins choose the primary account. Setting the flag
   on one account clears it on the others in the same transaction. Otherwise
   the unique index rejects the update.
3. **Endpoint:** read the flagged account when building the string. If no
   account is flagged, fail with a clear error instead of producing a code
   without `ACC`.

`ACC` must be an IBAN. If the table stores accounts in the local
`prefix-number/bankcode` form, convert them: `CZ` + mod-97 check digits + bank
code + 6-digit prefix + 10-digit number, with a unit test against a known
IBAN. If it already stores IBANs, use them as they are.

Hard-code the constant symbol (`4710`) and the message text in the string
builder. They are fixed and need no config.

Melon Head needs none of this. The account arrives inside the `spd` string.
Melon Head's `union_bank_account` config stays only for the text in the
"How members should pay their dues" box.

## Step 3: Build the SPD string

**Done:** `spd.Build(iban, amount, member_number, standing_order)` in
`internal/spd/spd.go`. Constant symbol and message are fixed ASCII constants, so
no escaping or diacritics stripping is needed (nothing caller-supplied goes into
a free-text field). Amounts are whole CZK, formatted `N.00`, 1..9 999 999. `standing-order` adds
`DT` = `spd.NextStandingOrderDate`, currently today (Prague time), and `FRQ:1M`. `missing-dues` has no `DT`: apps default to paying now, and
a fixed date would go stale in a downloaded or emailed PNG.
The ČBA PDF link above returns 404; `AM`/`MSG`/charset limits were checked
against Wikipedia, `X-VS`/`X-KS`/`FRQ` were not verified (step 6 covers `FRQ`).

Write one function in the bank-system:

```
spd(iban, amount, member_number, constant_symbol, message, frequency: Option) -> String
```

- Format the amount with exactly two decimals and a dot (`1200.00`). Never use
  a float's default formatting.
- Escape `*` in free-text values and strip diacritics.
- Emit `FRQ:1M` only for `standing-order`.

Unit tests:

- a known member and amount produce the exact expected string
- amount formatting (whole numbers, cents)
- escaping of `*`
- the `MSG` length limit

## Step 4: Add the endpoint

**Done:** `handler.PaymentQR` (`internal/handler/qr.go`). A workplace rep asking
for an unknown member gets `403`, not `404`, so reps can't probe which member
numbers exist (same as payment history). No QR account marked → `500`.

```
GET /payments/{member_number}/qr?type=missing-dues
GET /payments/{member_number}/qr?type=standing-order
```

The query parameter `type` selects the code. The endpoint returns only the
prepared string, built on demand and never stored:

```json
{ "spd": "SPD*1.0*ACC:CZ...*AM:1200.00*CC:CZK*X-VS:42*X-KS:4710" }
```

A one-field JSON object keeps Melon Head on its usual `Hook.getData` + decoder
path. Returning `text/plain` would need a separate fetch helper.

Responses:

| Case | Status |
|---|---|
| Unknown or missing `type` | `400` |
| Unknown member | `404` |
| `type=missing-dues` and the member owes nothing | `404` (nothing to pay) |
| Caller holds no role, or the member is outside the caller's scope | `403` |

Authorization uses the existing bank roles:

- **Admins:** `payment-history`, any member.
- **Workplace reps:** `view-workplace-payment-history`, only members whose
  `workplace_executive_committee_sub` (from Orca's `/sync/bank/members`)
  matches the caller's executive group. This is the same scope check as the
  rep payment-history endpoints.

## Step 5: Show the codes in Melon Head and allow PNG download

1. Add the `qrcode` npm package. Melon Head has no QR dependency yet.
2. Add `PaymentData.Decode.qr` (`{spd: string}`) and a
   `test/fixtures/payment_qr.json` fixture for the e2e stub.
3. Add a component that takes the member number and `type`, fetches
   `/payments/{member_number}/qr?type=…` from `bankApi`, and draws the code
   with `QRCode.toCanvas`. Label it "QR Platba", which is the label Czech users
   recognise.
4. Add a "Download PNG" button that uses `QRCode.toDataURL` and saves the
   result as `qr-{member_number}-{type}.png`. Melon Head already has a
   `Download` helper for CSV exports.
5. Show both codes on the member's payments view, for admins on `MemberDetail`
   and for reps on `MyWorkplaceMissingDues`. Gate them with
   `RequireBankRole`, like the rest of the payment UI. Hide the missing-dues
   code when the endpoint returns `404`.
6. Add an e2e test: an admin opens a member with missing dues, sees both
   codes, and downloads the PNG.

## Step 6: Test with real banking apps

Before announcing the feature, scan both codes with the banking apps our
members actually use (for example ČSOB, KB, Česká spořitelna, Air Bank, Fio,
Raiffeisen, mBank, Revolut). For each app, check:

- account, amount, VS and KS pre-fill correctly
- whether `standing-order` creates a standing order or only a single payment

If `FRQ` support turns out to be poor, consider dropping the `standing-order`
type, or labelling it "first monthly payment". The payment instructions box
already tells members to set up the standing order themselves.

## Step 7 (possible later): Include the code in MJML emails

This step is undecided but realistic. If we email the code to members:

- Orca fetches the SPD string from the bank-system's endpoint, using a service
  credential rather than a user token, because the email is sent from
  background processing.
- Orca renders the PNG server-side with the `qrcode` crate.
- Attach the PNG inline (`cid:`) and reference it from the MJML template.
  Gmail and several other clients block `data:` image URIs.

The bank-system endpoint from step 4 needs no changes for this.
