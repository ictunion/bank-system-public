-- name: ListBankAccounts :many
-- Admin-facing list (GET /account) — deliberately excludes the Fio token.
-- Includes soft-deleted accounts (is_active = false) so admins still see them
-- in the UI, crossed out, as a record that the account used to exist. For the
-- token itself, see ListBankAccountsWithToken (internal use only). balance/
-- balance_as_of are both null until the account's first successful sync
-- (see UpdateBankAccountBalance) — nullable numeric/timestamptz fall back to
-- pgtype.Numeric/pgtype.Timestamptz rather than the plain-string/time.Time
-- sqlc overrides (those only apply to NOT NULL columns), so the handler
-- converts them to nullable JSON strings itself.
SELECT id, fio_account_id, iban, currency, display_name, created_at,
       (fio_token_encrypted IS NOT NULL)::boolean AS has_token,
       (deleted_at IS NULL)::boolean AS is_active,
       balance, balance_as_of, color, is_qr_primary
FROM bank_accounts ORDER BY id;

-- name: ListActiveBankAccountNumbers :many
-- Internal use only (processing.go, self-transfer detection) — the account
-- numbers of every non-soft-deleted bank account we hold, so a transaction
-- whose counterparty is one of these can be recognized as a transfer between
-- our own accounts rather than real income/expense. Soft-deleted accounts
-- excluded deliberately: no live account there to be the other leg of a
-- current transfer.
SELECT fio_account_id FROM bank_accounts WHERE deleted_at IS NULL;

-- name: UpdateBankAccountBalance :exec
-- Internal use only, written by the cursor-based sync path only (syncjob's
-- syncAccount) — never by backfill, whose date range is often in the past,
-- so its own closingBalance wouldn't be "current". Both columns null until
-- the account's first successful sync. balance_as_of is set by Postgres
-- (now()), not passed in from Go — same convention as sync_fio_runs.started_at
-- etc., avoids any app/DB clock skew.
UPDATE bank_accounts SET balance = sqlc.arg(balance), balance_as_of = now()
WHERE id = sqlc.arg(id);

-- name: GetTotalBalance :many
-- Backs the Budget page's "Current Balance" figure (GET
-- /transactions/summary) — summed across every non-soft-deleted account,
-- grouped by currency (don't assume single-currency, same as
-- GetTransactionCategorySummary). An account with no balance yet (never
-- successfully synced) is excluded from the sum entirely rather than
-- counted as zero, so a not-yet-synced account can't understate the total —
-- revisit if that instead reads as confusingly incomplete.
-- COALESCE forces this NOT NULL (same reason GetTransactionCategorySummary
-- does it) — SUM() is nullable to Postgres's planner regardless of the WHERE
-- filter guaranteeing a non-null result here, and sqlc maps a nullable
-- numeric to pgtype.Numeric instead of the plain-string override.
SELECT currency, COALESCE(SUM(balance), 0)::numeric AS total
FROM bank_accounts
WHERE deleted_at IS NULL AND balance IS NOT NULL
GROUP BY currency
ORDER BY currency;

-- name: ListBankAccountsWithToken :many
-- Internal use only (the Fio sync job) — includes the decrypted Fio token.
-- Includes soft-deleted accounts (is_active = false); the sync job itself is
-- responsible for skipping those rather than filtering here, since "should
-- this account sync" is business logic, not a storage-layer concern. Never
-- expose this query's result over HTTP. encryption_key is bound as a query
-- parameter via pgp_sym_decrypt, never interpolated into SQL text. fio_token
-- is NULL for any account not yet backfilled with a token.
SELECT id, fio_account_id, iban, currency, display_name, created_at,
       pgp_sym_decrypt(fio_token_encrypted, sqlc.arg(encryption_key)::text) AS fio_token,
       (deleted_at IS NULL)::boolean AS is_active
FROM bank_accounts ORDER BY id;

-- name: GetBankAccountWithToken :one
-- Internal use only (the manual "sync now" trigger — see
-- syncjob.SyncOneAccount) — single-row counterpart of
-- ListBankAccountsWithToken, same never-expose-over-HTTP caveat.
SELECT id, fio_account_id, iban, currency, display_name, created_at,
       pgp_sym_decrypt(fio_token_encrypted, sqlc.arg(encryption_key)::text) AS fio_token,
       (deleted_at IS NULL)::boolean AS is_active
FROM bank_accounts WHERE id = sqlc.arg(id);

-- name: CreateBankAccount :one
-- fio_token is encrypted at rest via pgcrypto (pgp_sym_encrypt) using
-- encryption_key (BANK_TOKEN_ENCRYPTION_KEY env var) — never stored in the DB
-- itself. RETURNING list explicitly excludes fio_token_encrypted so the
-- ciphertext (and a fortiori the token) is never echoed back to the caller.
-- color is optional (sqlc.narg) — NULL means no color assigned, purely
-- presentational, see the migration's CHECK constraint for accepted shape.
INSERT INTO bank_accounts (fio_account_id, iban, currency, display_name, fio_token_encrypted, color)
VALUES (
    sqlc.arg(fio_account_id),
    sqlc.narg(iban),
    sqlc.arg(currency),
    sqlc.arg(display_name),
    pgp_sym_encrypt(sqlc.arg(fio_token)::text, sqlc.arg(encryption_key)::text),
    sqlc.narg(color)
)
RETURNING id, fio_account_id, iban, currency, display_name, created_at, color;

-- name: UpdateBankAccount :one
-- fio_account_id/iban/currency are properties of the real Fio account, not
-- editable metadata — only our own display_name, color, and the sync token
-- can change here. fio_token is sqlc.narg: NULL means "leave the existing
-- token untouched", any non-NULL value re-encrypts and replaces it (see
-- CreateBankAccount for the same pgp_sym_encrypt pattern). color is a full
-- overwrite instead (like display_name) — NULL clears it, any other value
-- replaces it; unlike fio_token there's no "leave untouched" sentinel needed
-- since a plain color isn't sensitive/rotated, so the frontend always sends
-- its current value.
-- Only touches active accounts (deleted_at IS NULL) — a soft-deleted account
-- is a historical record, not something to edit; 0 rows affected reads as
-- "not found" either way (missing id or soft-deleted id).
UPDATE bank_accounts
SET display_name = sqlc.arg(display_name),
    color = sqlc.narg(color),
    fio_token_encrypted = CASE
        WHEN sqlc.narg(fio_token)::text IS NOT NULL
        THEN pgp_sym_encrypt(sqlc.narg(fio_token)::text, sqlc.arg(encryption_key)::text)
        ELSE fio_token_encrypted
    END
WHERE id = sqlc.arg(id) AND deleted_at IS NULL
RETURNING id, fio_account_id, iban, currency, display_name, created_at, color,
          (fio_token_encrypted IS NOT NULL)::boolean AS has_token, is_qr_primary;

-- name: DeleteBankAccount :execrows
-- Soft delete: raw_transactions/sync_fio_runs reference bank_accounts.id with
-- no ON DELETE clause (see initial_schema.sql), so a hard delete would fail
-- once an account has synced history — and the row also needs to stick around
-- for admins to see it used to exist (see ListBankAccounts). deleted_at IS
-- NULL in the WHERE guards against re-timestamping an already-deleted row;
-- :execrows lets handler.DeleteBankAccount tell "already gone" (0 rows) from
-- "deleted just now" (1 row) and return 404 vs 204 accordingly.
-- Also drops the QR-primary flag: a deleted account must never end up in a
-- member's QR payment code.
UPDATE bank_accounts SET deleted_at = now(), is_qr_primary = false
WHERE id = sqlc.arg(id) AND deleted_at IS NULL;

-- name: GetQRPrimaryBankAccount :one
-- The account whose IBAN goes into members' QR payment codes. No row = none
-- marked (GET /payments/{member_number}/qr fails rather than build a code
-- without an account).
SELECT fio_account_id, iban FROM bank_accounts WHERE is_qr_primary;

-- name: ClearQRPrimaryBankAccount :exec
-- First half of moving the QR-primary flag (see SetQRPrimaryBankAccount) —
-- the partial unique index is checked per row, so the old holder must be
-- cleared before the new one is set, both in one DB transaction.
UPDATE bank_accounts SET is_qr_primary = false WHERE is_qr_primary;

-- name: SetQRPrimaryBankAccount :exec
-- Marks the account whose IBAN goes into members' QR payment codes. Called
-- by PATCH /account/{id} right after UpdateBankAccount found the (active)
-- account, in the same DB transaction.
UPDATE bank_accounts SET is_qr_primary = true
WHERE id = sqlc.arg(id) AND deleted_at IS NULL;

-- name: ListEventLogs :many
-- Admin event log (GET /event-logs): sync_fio_runs and sync_orca_runs merged
-- into one feed, newest first. No filters — just a simple paged log, same
-- limit/offset + count(*) OVER () pagination pattern as ListTransactions.
-- detail is the bank account's display name for a fio_sync row, NULL for
-- orca_sync (there's no per-account breakdown for the member sync).
SELECT *, count(*) OVER () AS total_count
FROM (
    SELECT
        'fio_sync'::text AS event_type,
        sfr.id,
        sfr.started_at,
        sfr.finished_at,
        sfr.status,
        ba.display_name AS detail,
        sfr.transactions_fetched AS fetched,
        sfr.transactions_inserted AS processed,
        sfr.error_message
    FROM sync_fio_runs sfr
    LEFT JOIN bank_accounts ba ON ba.id = sfr.bank_account_id
    UNION ALL
    SELECT
        'orca_sync'::text AS event_type,
        sor.id,
        sor.started_at,
        sor.finished_at,
        sor.status,
        NULL::text AS detail,
        sor.members_fetched AS fetched,
        sor.members_upserted AS processed,
        sor.error_message
    FROM sync_orca_runs sor
) events
ORDER BY started_at DESC, id DESC
LIMIT sqlc.arg(lim)::int OFFSET sqlc.arg(off)::int;

-- name: GetMaxFioTransactionID :one
SELECT COALESCE(MAX(fio_transaction_id), 0)::bigint AS max_id
FROM raw_transactions
WHERE bank_account_id = sqlc.arg(bank_account_id);

-- name: CreateSyncFioRun :one
INSERT INTO sync_fio_runs (bank_account_id, status)
VALUES (sqlc.arg(bank_account_id), 'running')
RETURNING *;

-- name: FinishSyncFioRun :exec
UPDATE sync_fio_runs
SET finished_at = now(),
    status = sqlc.arg(status),
    transactions_fetched = sqlc.arg(transactions_fetched),
    transactions_inserted = sqlc.arg(transactions_inserted),
    error_message = sqlc.narg(error_message)
WHERE id = sqlc.arg(id);

-- name: FailStaleSyncFioRuns :execrows
-- Run once at server startup, before the scheduler starts: any row still
-- 'running' predates this process (a single instance drives all syncs, so a
-- 'running' row at boot means the prior process died — crash, panic, kill —
-- between CreateSyncFioRun and FinishSyncFioRun and never got to close it).
UPDATE sync_fio_runs
SET finished_at = now(),
    status = 'failed',
    error_message = 'interrupted: server restarted mid-run'
WHERE status = 'running';

-- name: InsertRawTransaction :execrows
INSERT INTO raw_transactions (
    bank_account_id, fio_transaction_id, transaction_date, amount, currency,
    counter_account_number, counter_account_name, counter_bank_code, counter_bank_name, bic,
    variable_symbol, specific_symbol, constant_symbol,
    user_identification, message_for_recipient, transaction_type, executor, specification, comment, instruction_id,
    raw_payload
) VALUES (
    sqlc.arg(bank_account_id),
    sqlc.arg(fio_transaction_id),
    sqlc.arg(transaction_date),
    sqlc.arg(amount)::numeric,
    sqlc.arg(currency),
    sqlc.narg(counter_account_number),
    sqlc.narg(counter_account_name),
    sqlc.narg(counter_bank_code),
    sqlc.narg(counter_bank_name),
    sqlc.narg(bic),
    sqlc.narg(variable_symbol),
    sqlc.narg(specific_symbol),
    sqlc.narg(constant_symbol),
    sqlc.narg(user_identification),
    sqlc.narg(message_for_recipient),
    sqlc.narg(transaction_type),
    sqlc.narg(executor),
    sqlc.narg(specification),
    sqlc.narg(comment),
    sqlc.narg(instruction_id),
    sqlc.arg(raw_payload)
)
ON CONFLICT (bank_account_id, fio_transaction_id) DO NOTHING;

-- name: UpsertMember :exec
INSERT INTO members (member_number, fee_start_date, fee_stop_date, active, sub, workplace_executive_committee_sub)
VALUES (sqlc.arg(member_number), sqlc.narg(fee_start_date), sqlc.narg(fee_stop_date), sqlc.arg(active), sqlc.narg(sub), sqlc.narg(workplace_executive_committee_sub))
ON CONFLICT (member_number) DO UPDATE
SET fee_start_date = EXCLUDED.fee_start_date,
    fee_stop_date = EXCLUDED.fee_stop_date,
    active = EXCLUDED.active,
    sub = EXCLUDED.sub,
    workplace_executive_committee_sub = EXCLUDED.workplace_executive_committee_sub;

-- name: UpsertDefaultPaymentIdentifier :exec
-- The member's auto-generated "default" payment identifier: variable_symbol
-- == member_number, window mirrored from Orca (valid_from = fee_start_date,
-- valid_to = fee_stop_date). Runs on every Orca sync and owns that window
-- authoritatively — a corrected fee_start_date moves valid_from, a cleared
-- fee_stop_date reopens the row. Conflict target is the partial unique index
-- member_payment_identifiers_default_key (one default row per member). To
-- point a member at a different variable symbol, add a *new* row with a
-- different variable_symbol — it falls outside that index's predicate, so this
-- never touches it. The IS DISTINCT FROM guard makes a steady-state run write
-- nothing. Skipped by the caller when fee_start_date is null (member not yet
-- liable, and valid_from is NOT NULL).
INSERT INTO member_payment_identifiers (member_number, variable_symbol, valid_from, valid_to)
VALUES (sqlc.arg(member_number), sqlc.arg(variable_symbol), sqlc.arg(valid_from), sqlc.narg(valid_to))
ON CONFLICT (member_number) WHERE variable_symbol = member_number::text
DO UPDATE SET valid_from = EXCLUDED.valid_from, valid_to = EXCLUDED.valid_to
WHERE (member_payment_identifiers.valid_from, member_payment_identifiers.valid_to)
    IS DISTINCT FROM (EXCLUDED.valid_from, EXCLUDED.valid_to);

-- name: SyncDefaultPaymentIdentifierValidTo :exec
-- Only for a member whose fee_start_date is null in Orca (UpsertDefaultPaymentIdentifier
-- is skipped then): still mirrors fee_stop_date onto an already-existing
-- default row's valid_to. No-op for members with no default row. The IS
-- DISTINCT FROM guard makes a steady-state run write nothing.
UPDATE member_payment_identifiers
SET valid_to = sqlc.narg(valid_to)
WHERE member_number = sqlc.arg(member_number)
  AND variable_symbol = sqlc.arg(variable_symbol)
  AND valid_to IS DISTINCT FROM sqlc.narg(valid_to);

-- name: GetMemberNumberBySub :one
SELECT member_number FROM members WHERE sub = sqlc.arg(sub);

-- name: GetMemberWorkplaceSub :one
-- Backs the workplace-rep access path on GET /payments/{member_number}/history:
-- a caller without the
-- admin payment-history role can still see this member if the returned value
-- is non-null and matches one of the caller's own Keycloak groups.
SELECT workplace_executive_committee_sub FROM members WHERE member_number = sqlc.arg(member_number);

-- name: GetPaymentHistory :many
SELECT pc.covers_year, pc.covers_month,
       rt.transaction_date, rt.amount, rt.currency,
       pc.processed_transaction_id
FROM payment_coverage pc
JOIN processed_transactions pt ON pt.id = pc.processed_transaction_id
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
WHERE pc.member_number = sqlc.arg(member_number)
ORDER BY pc.covers_year DESC, pc.covers_month DESC;

-- name: ListWaivers :many
-- Every payment_waivers row across all members — backs the dedicated
-- Waivers admin tab (list + delete + create), gated the same as manual
-- transaction assignment (manage-transactions). Newest first, same convention
-- as ListWaiversForMember.
SELECT member_number, covers_year, covers_month, reason, created_at
FROM payment_waivers
ORDER BY created_at DESC;

-- name: ListWaiversForMember :many
-- Backs the "why did this month stop showing up as missing" question on the
-- payment history panel.
SELECT covers_year, covers_month, reason, created_at
FROM payment_waivers
WHERE member_number = sqlc.arg(member_number)
ORDER BY covers_year DESC, covers_month DESC;

-- name: PaymentCoverageExists :one
-- Guards CreatePaymentWaiver: a month with a real payment_coverage row
-- doesn't need (and shouldn't get) a waiver.
SELECT EXISTS (
    SELECT 1 FROM payment_coverage
    WHERE member_number = sqlc.arg(member_number)
      AND covers_year = sqlc.arg(covers_year)
      AND covers_month = sqlc.arg(covers_month)
) AS exists;

-- name: CreatePaymentWaiver :execrows
-- ON CONFLICT DO NOTHING + :execrows, same idempotent-insert pattern as
-- CreatePaymentCoverage/InsertCoverageRow — calling this twice for the same
-- month is a no-op (0 rows affected), not an error, since the caller's
-- intent ("this month is written off") is already satisfied.
INSERT INTO payment_waivers (member_number, covers_year, covers_month, reason)
VALUES (sqlc.arg(member_number), sqlc.arg(covers_year), sqlc.arg(covers_month), sqlc.arg(reason))
ON CONFLICT (member_number, covers_year, covers_month) DO NOTHING;

-- name: GetPaymentWaiver :one
SELECT covers_year, covers_month, reason, created_at
FROM payment_waivers
WHERE member_number = sqlc.arg(member_number)
  AND covers_year = sqlc.arg(covers_year)
  AND covers_month = sqlc.arg(covers_month);

-- name: DeletePaymentWaiver :execrows
-- Undoes a waiver (the admin changed their mind, or waived the wrong
-- month) — the month reappears in missing-payment lists on the next read,
-- same as any other computed-on-read state here.
DELETE FROM payment_waivers
WHERE member_number = sqlc.arg(member_number)
  AND covers_year = sqlc.arg(covers_year)
  AND covers_month = sqlc.arg(covers_month);

-- name: ListMissedMonths :many
-- Every month the member owes, oldest first — the input to the dues amount
-- (internal/dues). Same liability window and paid/waived exclusions as the
-- member_arrears view, so its row count equals total_missed_months.
SELECT EXTRACT(YEAR FROM expected.month)::int AS covers_year,
       EXTRACT(MONTH FROM expected.month)::int AS covers_month
FROM members m
CROSS JOIN LATERAL generate_series(
    date_trunc('month', m.fee_start_date::timestamp),
    LEAST(
        date_trunc('month', COALESCE(m.fee_stop_date, CURRENT_DATE)::timestamp),
        date_trunc('month', CURRENT_DATE::timestamp) - interval '2 months'
    ),
    interval '1 month'
) AS expected(month)
WHERE m.member_number = sqlc.arg(member_number)
  AND m.fee_start_date IS NOT NULL
  AND NOT EXISTS (
      SELECT 1 FROM payment_coverage pc
      WHERE pc.member_number = m.member_number
        AND pc.covers_year = EXTRACT(YEAR FROM expected.month)::int
        AND pc.covers_month = EXTRACT(MONTH FROM expected.month)::int
  )
  AND NOT EXISTS (
      SELECT 1 FROM payment_waivers pw
      WHERE pw.member_number = m.member_number
        AND pw.covers_year = EXTRACT(YEAR FROM expected.month)::int
        AND pw.covers_month = EXTRACT(MONTH FROM expected.month)::int
  )
ORDER BY expected.month;

-- name: GetLatestMonthlyPaymentAfter :one
-- What the member paid for their most recent covered month after the given
-- year/month: the per-month reference amount for the fee rule (internal/dues).
-- A lump sum covering several months counts as amount / months covered; a month
-- paid in several transfers sums them. Rounded to whole CZK (fees are never in
-- hellers). CZK only. No row = no such payment.
SELECT ROUND(SUM(rt.amount / covered.months))::bigint AS amount
FROM payment_coverage pc
JOIN processed_transactions pt ON pt.id = pc.processed_transaction_id
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
CROSS JOIN LATERAL (
    SELECT count(*) AS months FROM payment_coverage c
    WHERE c.processed_transaction_id = pc.processed_transaction_id
) covered
WHERE pc.member_number = sqlc.arg(member_number)
  AND rt.currency = 'CZK'
  AND pc.covers_year * 12 + pc.covers_month > sqlc.arg(after_year)::int * 12 + sqlc.arg(after_month)::int
GROUP BY pc.covers_year, pc.covers_month
ORDER BY pc.covers_year DESC, pc.covers_month DESC
LIMIT 1;

-- name: ListMembersMissingPayment :many
-- Members who were liable for the membership fee in the given year/month but
-- have no payment_coverage row for it. "Liable" = fee_start_date is set (the
-- member_arrears view enforces this) and the target month falls within
-- [fee_start_date, upper bound] at month granularity, where upper bound is
-- COALESCE(fee_stop_date, CURRENT_DATE) capped at CURRENT_DATE - 2 months: dues
-- for month M are due by the end of month M+1 (a recurring one-month grace,
-- not just onboarding),
-- so M only counts as liable-and-overdue once M+1 has also fully elapsed.
--
-- total_missed_months comes from the member_arrears view: a total-arrears figure
-- independent of the queried month (every unpaid month across the member's full
-- liability window). Always >= 1 here, since the queried month is one of them.
-- has_ever_paid (also from member_arrears) is false for a member with zero
-- payment_coverage rows ever — distinguishes "never started paying" from
-- "usually pays, missed a month" for follow-up prioritization.
-- Rows are ordered by it descending ("top offenders first"), member_number
-- breaking ties.
SELECT ma.member_number, ma.total_missed_months, ma.has_ever_paid
FROM member_arrears ma
JOIN members m ON m.member_number = ma.member_number
WHERE date_trunc('month', m.fee_start_date::timestamp)
        <= make_date(sqlc.arg(year)::int, sqlc.arg(month)::int, 1)::timestamp
  AND make_date(sqlc.arg(year)::int, sqlc.arg(month)::int, 1)::timestamp
        <= LEAST(
             date_trunc('month', COALESCE(m.fee_stop_date, CURRENT_DATE)::timestamp),
             date_trunc('month', CURRENT_DATE::timestamp) - interval '2 months'
           )
  AND NOT EXISTS (
      SELECT 1 FROM payment_coverage pc
      WHERE pc.member_number = ma.member_number
        AND pc.covers_year = sqlc.arg(year)::int
        AND pc.covers_month = sqlc.arg(month)::int
  )
  AND NOT EXISTS (
      SELECT 1 FROM payment_waivers pw
      WHERE pw.member_number = ma.member_number
        AND pw.covers_year = sqlc.arg(year)::int
        AND pw.covers_month = sqlc.arg(month)::int
  )
ORDER BY ma.total_missed_months DESC, ma.member_number;

-- name: ListCommentedTransactionsInMonth :many
-- Backs GET /payments/{year}/{month}/commented — every commented
-- (admin_comment IS NOT NULL) transaction matched to a member, dated in the
-- given month, regardless of whether that member is otherwise missing a
-- payment. Deliberately a separate endpoint/query from
-- ListMembersMissingPayment rather than folded into it — keeps "missing"
-- meaning strictly "no coverage row" and lets the caller (Orca) merge the
-- two client-side by member_number.
SELECT pt.member_number, pt.id AS processed_transaction_id, rt.transaction_date,
       rt.amount, rt.currency, pt.admin_comment
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
WHERE pt.member_number IS NOT NULL
  AND pt.admin_comment IS NOT NULL
  AND date_trunc('month', rt.transaction_date::timestamp)
        = make_date(sqlc.arg(year)::int, sqlc.arg(month)::int, 1)::timestamp
ORDER BY rt.transaction_date, pt.id;

-- name: ListMembersMissingPaymentInYear :many
-- Members who missed at least one liable month during the given calendar year —
-- the whole-year counterpart of ListMembersMissingPayment. Same
-- {member_number, total_missed_months, has_ever_paid} shape and ordering;
-- total_missed_months/has_ever_paid are still the full-liability-window
-- figures (member_arrears view), not scoped to the year.
SELECT ma.member_number, ma.total_missed_months, ma.has_ever_paid
FROM member_arrears ma
JOIN members m ON m.member_number = ma.member_number
WHERE EXISTS (
    SELECT 1
    FROM generate_series(
        greatest(
            date_trunc('month', m.fee_start_date::timestamp),
            make_date(sqlc.arg(year)::int, 1, 1)::timestamp
        ),
        least(
            date_trunc('month', COALESCE(m.fee_stop_date, CURRENT_DATE)::timestamp),
            date_trunc('month', CURRENT_DATE::timestamp) - interval '2 months',
            make_date(sqlc.arg(year)::int, 12, 1)::timestamp
        ),
        interval '1 month'
    ) AS ym(month)
    WHERE NOT EXISTS (
        SELECT 1 FROM payment_coverage pc
        WHERE pc.member_number = ma.member_number
          AND pc.covers_year = EXTRACT(YEAR FROM ym.month)::int
          AND pc.covers_month = EXTRACT(MONTH FROM ym.month)::int
    )
    AND NOT EXISTS (
        SELECT 1 FROM payment_waivers pw
        WHERE pw.member_number = ma.member_number
          AND pw.covers_year = EXTRACT(YEAR FROM ym.month)::int
          AND pw.covers_month = EXTRACT(MONTH FROM ym.month)::int
    )
)
ORDER BY ma.total_missed_months DESC, ma.member_number;

-- name: GetPaymentStats :one
-- Backs GET /payments/stats — the org-wide % of currently-liable members who
-- actually sent a membership_fee payment in the trailing rolling month
-- plus 3 days of slack (window_from = CURRENT_DATE - 1 calendar month - 3
-- days, window_to = CURRENT_DATE, both inclusive — e.g. queried on April
-- 15th, that's March 12th through April 15th). The slack absorbs standing
-- orders booked a few days late when their day falls on a weekend/holiday —
-- without it those members drop out for a day or two and the % dips.
-- Deliberately NOT the arrears/coverage-month convention every
-- other payment query in this file uses (dues paid a month in arrears, 2
-- month grace cap, etc. — see ListMembersMissingPayment above): this
-- stat is a simple, direct "did a real bank transaction from this member
-- land in the last month", read straight off raw_transactions.transaction_date,
-- with no coverage/waiver bookkeeping involved at all. "Currently liable" for
-- the denominator = fee_start_date in the past and not yet stopped
-- (fee_stop_date NULL or still in the future) — a plain snapshot check, not
-- windowed, so a member who left doesn't drag the % down for a full month
-- after leaving.
--
-- LEFT JOIN members (liability check in the join condition, not a WHERE
-- filter) so this always returns exactly one row — required for :one — even
-- with zero currently-liable members (a brand new org with no members yet):
-- a WHERE filter would instead make the whole FROM produce zero rows, and
-- :one would then error on no rows. count(m.member_number), not count(*), so
-- the LEFT JOIN's placeholder all-NULL row (no member matched the join
-- condition) doesn't itself count as a liable member. The membership_fee
-- category id is passed in (categoryid.MembershipFee) rather than written
-- here, so the fixed id lives in one place.
WITH window_bounds AS (
    SELECT (CURRENT_DATE - interval '1 month' - interval '3 days')::date AS window_from, CURRENT_DATE::date AS window_to
)
SELECT
    wb.window_from,
    wb.window_to,
    count(m.member_number)::int AS liable_members,
    count(m.member_number) FILTER (
        WHERE EXISTS (
            SELECT 1
            FROM processed_transactions pt
            JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
            WHERE pt.member_number = m.member_number
              AND pt.category_id = sqlc.arg(membership_fee_category_id)::uuid
              AND rt.transaction_date BETWEEN wb.window_from AND wb.window_to
        )
    )::int AS paid_members
FROM window_bounds wb
LEFT JOIN members m
    ON m.fee_start_date <= CURRENT_DATE
   AND (m.fee_stop_date IS NULL OR m.fee_stop_date >= CURRENT_DATE)
GROUP BY wb.window_from, wb.window_to;

-- name: ListDailyPaymentStats :many
-- Backs GET /payments/stats/history — GetPaymentStats evaluated as if it had
-- been queried on each day from date_from through date_to (inclusive), oldest first:
-- for day D, window = D minus 1 calendar month minus 3 days through D (inclusive), and
-- "liable" = liable on D itself (same snapshot check as GetPaymentStats, with
-- D in place of CURRENT_DATE). The membership_fee payments are read once and
-- joined to (day, liable member) pairs — a per-pair EXISTS subquery took
-- seconds at ~800 members. LEFT JOINs keep a day with zero liable members;
-- count(DISTINCT) ignores the NULLs they produce and a member paying twice in
-- one window.
WITH days AS (
    SELECT d::date AS day
    FROM generate_series(sqlc.arg(date_from)::date::timestamp, sqlc.arg(date_to)::date::timestamp, interval '1 day') AS d
),
payments AS (
    SELECT pt.member_number, rt.transaction_date
    FROM processed_transactions pt
    JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
    WHERE pt.category_id = sqlc.arg(membership_fee_category_id)::uuid
      AND rt.transaction_date BETWEEN (sqlc.arg(date_from)::date - interval '1 month' - interval '3 days')::date AND sqlc.arg(date_to)::date
)
SELECT
    (days.day - interval '1 month' - interval '3 days')::date AS window_from,
    days.day::date AS window_to,
    count(DISTINCT m.member_number)::int AS liable_members,
    count(DISTINCT p.member_number)::int AS paid_members
FROM days
LEFT JOIN members m
    ON m.fee_start_date <= days.day
   AND (m.fee_stop_date IS NULL OR m.fee_stop_date >= days.day)
LEFT JOIN payments p
    ON p.member_number = m.member_number
   AND p.transaction_date BETWEEN (days.day - interval '1 month' - interval '3 days')::date AND days.day
GROUP BY days.day
ORDER BY days.day;

-- name: ListCommentedTransactionsInYear :many
-- Backs GET /payments/{year}/commented — see ListCommentedTransactionsInMonth,
-- year-scoped instead of month-scoped.
SELECT pt.member_number, pt.id AS processed_transaction_id, rt.transaction_date,
       rt.amount, rt.currency, pt.admin_comment
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
WHERE pt.member_number IS NOT NULL
  AND pt.admin_comment IS NOT NULL
  AND EXTRACT(YEAR FROM rt.transaction_date::timestamp)::int = sqlc.arg(year)::int
ORDER BY rt.transaction_date, pt.id;

-- name: ListMembersMissingPaymentForWorkplace :many
-- Workplace-rep counterpart to ListMembersMissingPayment — same shape and
-- logic, scoped to members in any of the caller's workplace groups instead of
-- every member. See that query's comment for the liability-window logic.
SELECT ma.member_number, ma.total_missed_months, ma.has_ever_paid
FROM member_arrears ma
JOIN members m ON m.member_number = ma.member_number
WHERE m.workplace_executive_committee_sub = ANY(sqlc.arg(workplace_subs)::uuid[])
  AND date_trunc('month', m.fee_start_date::timestamp)
        <= make_date(sqlc.arg(year)::int, sqlc.arg(month)::int, 1)::timestamp
  AND make_date(sqlc.arg(year)::int, sqlc.arg(month)::int, 1)::timestamp
        <= LEAST(
             date_trunc('month', COALESCE(m.fee_stop_date, CURRENT_DATE)::timestamp),
             date_trunc('month', CURRENT_DATE::timestamp) - interval '2 months'
           )
  AND NOT EXISTS (
      SELECT 1 FROM payment_coverage pc
      WHERE pc.member_number = ma.member_number
        AND pc.covers_year = sqlc.arg(year)::int
        AND pc.covers_month = sqlc.arg(month)::int
  )
  AND NOT EXISTS (
      SELECT 1 FROM payment_waivers pw
      WHERE pw.member_number = ma.member_number
        AND pw.covers_year = sqlc.arg(year)::int
        AND pw.covers_month = sqlc.arg(month)::int
  )
ORDER BY ma.total_missed_months DESC, ma.member_number;

-- name: ListCommentedTransactionsInMonthForWorkplace :many
-- Backs GET /payments/workplace/{year}/{month}/commented — see
-- ListCommentedTransactionsInMonth, scoped to the caller's workplace group(s)
-- the same way ListMembersMissingPaymentForWorkplace is.
SELECT pt.member_number, pt.id AS processed_transaction_id, rt.transaction_date,
       rt.amount, rt.currency, pt.admin_comment
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
JOIN members m ON m.member_number = pt.member_number
WHERE m.workplace_executive_committee_sub = ANY(sqlc.arg(workplace_subs)::uuid[])
  AND pt.admin_comment IS NOT NULL
  AND date_trunc('month', rt.transaction_date::timestamp)
        = make_date(sqlc.arg(year)::int, sqlc.arg(month)::int, 1)::timestamp
ORDER BY rt.transaction_date, pt.id;

-- name: ListMembersMissingPaymentInYearForWorkplace :many
-- Workplace-rep counterpart to ListMembersMissingPaymentInYear — same shape
-- and logic, scoped to members in any of the caller's workplace groups.
SELECT ma.member_number, ma.total_missed_months, ma.has_ever_paid
FROM member_arrears ma
JOIN members m ON m.member_number = ma.member_number
WHERE m.workplace_executive_committee_sub = ANY(sqlc.arg(workplace_subs)::uuid[])
  AND EXISTS (
    SELECT 1
    FROM generate_series(
        greatest(
            date_trunc('month', m.fee_start_date::timestamp),
            make_date(sqlc.arg(year)::int, 1, 1)::timestamp
        ),
        least(
            date_trunc('month', COALESCE(m.fee_stop_date, CURRENT_DATE)::timestamp),
            date_trunc('month', CURRENT_DATE::timestamp) - interval '2 months',
            make_date(sqlc.arg(year)::int, 12, 1)::timestamp
        ),
        interval '1 month'
    ) AS ym(month)
    WHERE NOT EXISTS (
        SELECT 1 FROM payment_coverage pc
        WHERE pc.member_number = ma.member_number
          AND pc.covers_year = EXTRACT(YEAR FROM ym.month)::int
          AND pc.covers_month = EXTRACT(MONTH FROM ym.month)::int
    )
    AND NOT EXISTS (
        SELECT 1 FROM payment_waivers pw
        WHERE pw.member_number = ma.member_number
          AND pw.covers_year = EXTRACT(YEAR FROM ym.month)::int
          AND pw.covers_month = EXTRACT(MONTH FROM ym.month)::int
    )
)
ORDER BY ma.total_missed_months DESC, ma.member_number;

-- name: ListCommentedTransactionsInYearForWorkplace :many
-- Backs GET /payments/workplace/{year}/commented — see
-- ListCommentedTransactionsInMonthForWorkplace, year-scoped instead of
-- month-scoped.
SELECT pt.member_number, pt.id AS processed_transaction_id, rt.transaction_date,
       rt.amount, rt.currency, pt.admin_comment
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
JOIN members m ON m.member_number = pt.member_number
WHERE m.workplace_executive_committee_sub = ANY(sqlc.arg(workplace_subs)::uuid[])
  AND pt.admin_comment IS NOT NULL
  AND EXTRACT(YEAR FROM rt.transaction_date::timestamp)::int = sqlc.arg(year)::int
ORDER BY rt.transaction_date, pt.id;

-- name: CreateSyncOrcaRun :one
INSERT INTO sync_orca_runs (status)
VALUES ('running')
RETURNING *;

-- name: FinishSyncOrcaRun :exec
UPDATE sync_orca_runs
SET finished_at = now(),
    status = sqlc.arg(status),
    members_fetched = sqlc.arg(members_fetched),
    members_upserted = sqlc.arg(members_upserted),
    error_message = sqlc.narg(error_message)
WHERE id = sqlc.arg(id);

-- name: FailStaleSyncOrcaRuns :execrows
-- See FailStaleSyncFioRuns — same reasoning, run at startup.
UPDATE sync_orca_runs
SET finished_at = now(),
    status = 'failed',
    error_message = 'interrupted: server restarted mid-run'
WHERE status = 'running';

-- name: ListUnprocessedTransactions :many
SELECT rt.* FROM raw_transactions rt
LEFT JOIN processed_transactions pt ON pt.raw_transaction_id = rt.id
WHERE pt.id IS NULL
ORDER BY rt.id;

-- name: ListTransactions :many
-- Admin transaction browser: processed_transactions enriched with their
-- raw_transactions row, with optional filters. Every filter arg is nullable —
-- NULL / omitted means "don't filter on this". total_count is the full match
-- count ignoring LIMIT/OFFSET (window aggregate) so the caller can paginate.
-- LEFT JOIN to bank_accounts (never INNER) for bank_account_color — raw_transactions.
-- bank_account_id has no ON DELETE, but a soft-deleted account still exists as
-- a row so this would be an inner join either way; LEFT is just defensive.
SELECT
    pt.id,
    rt.transaction_date,
    rt.amount,
    rt.currency,
    pt.direction,
    pt.category_id,
    tc.name AS category,
    pt.member_number,
    pt.matched_by,
    pt.category_set_manually,
    pt.is_public_visible,
    rt.variable_symbol,
    rt.specific_symbol,
    rt.constant_symbol,
    rt.counter_account_number,
    rt.counter_account_name,
    rt.message_for_recipient,
    rt.user_identification,
    rt.comment,
    pt.admin_comment,
    ba.color AS bank_account_color,
    count(*) OVER () AS total_count
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
JOIN transaction_categories tc ON tc.id = pt.category_id
LEFT JOIN bank_accounts ba ON ba.id = rt.bank_account_id
WHERE (sqlc.narg(assigned)::boolean IS NULL
        OR (pt.member_number IS NOT NULL) = sqlc.narg(assigned)::boolean)
  AND (sqlc.narg(direction)::text IS NULL OR pt.direction = sqlc.narg(direction)::text)
  -- include_children widens a category filter to that category's
  -- sub-categories too (one level only, so no recursion needed).
  AND (sqlc.narg(category_id)::uuid IS NULL
        OR pt.category_id = sqlc.narg(category_id)::uuid
        OR (sqlc.arg(include_children)::boolean AND tc.parent_id = sqlc.narg(category_id)::uuid))
  AND (sqlc.narg(matched_by)::text IS NULL OR pt.matched_by = sqlc.narg(matched_by)::text)
  AND (sqlc.narg(member_number)::int IS NULL OR pt.member_number = sqlc.narg(member_number)::int)
  AND (sqlc.narg(date_from)::date IS NULL OR rt.transaction_date >= sqlc.narg(date_from)::date)
  AND (sqlc.narg(date_to)::date IS NULL OR rt.transaction_date <= sqlc.narg(date_to)::date)
  AND (sqlc.narg(search)::text IS NULL OR (
        rt.counter_account_name ILIKE '%' || sqlc.narg(search)::text || '%'
        OR rt.counter_account_number ILIKE '%' || sqlc.narg(search)::text || '%'
        OR rt.message_for_recipient ILIKE '%' || sqlc.narg(search)::text || '%'
        OR rt.comment ILIKE '%' || sqlc.narg(search)::text || '%'
      ))
ORDER BY rt.transaction_date DESC, rt.id DESC
LIMIT sqlc.arg(lim)::int OFFSET sqlc.arg(off)::int;

-- name: GetTransactionCategorySummary :many
-- Budgeting view:
-- totals grouped by direction/category/currency only — no member_number, no
-- counterparty, no per-transaction rows, so this is safe for the
-- widely-held view-budget role (unlike ListTransactions). SUM(ABS(amount))
-- so an "outgoing" total reads as a positive spend figure rather than the
-- signed value raw_transactions stores it as. internal_transfer excluded
-- entirely — money moving between our own bank_accounts isn't real income or
-- expense and would otherwise inflate both totals for the same transfer.
-- A sub-category of internal_transfer is excluded the same way (its id is
-- passed in: categoryid.InternalTransfer).
-- rollup=true reports each sub-category under its parent instead (one level
-- only, so COALESCE(parent_id, id) is the top-level category).
SELECT
    pt.direction,
    shown.id AS category_id,
    shown.name AS category,
    rt.currency,
    COALESCE(SUM(ABS(rt.amount)), 0)::numeric AS total
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
JOIN transaction_categories tc ON tc.id = pt.category_id
JOIN transaction_categories shown ON shown.id = CASE WHEN sqlc.arg(rollup)::boolean
                                                     THEN COALESCE(tc.parent_id, tc.id)
                                                     ELSE tc.id END
WHERE pt.category_id != sqlc.arg(internal_transfer_category_id)::uuid
  AND tc.parent_id IS DISTINCT FROM sqlc.arg(internal_transfer_category_id)::uuid
  AND (sqlc.narg(date_from)::date IS NULL OR rt.transaction_date >= sqlc.narg(date_from)::date)
  AND (sqlc.narg(date_to)::date IS NULL OR rt.transaction_date <= sqlc.narg(date_to)::date)
GROUP BY pt.direction, shown.id, shown.name, rt.currency
ORDER BY pt.direction, total DESC;

-- name: FindMemberByVariableSymbol :one
SELECT member_number FROM member_payment_identifiers
WHERE variable_symbol = sqlc.arg(variable_symbol)
    AND valid_from <= sqlc.arg(transaction_date)
    AND (valid_to IS NULL OR valid_to >= sqlc.arg(transaction_date))
ORDER BY valid_from DESC
LIMIT 1;

-- name: CreateProcessedTransaction :one
-- categorization_rule_id is NULL when no rule matched (direction fallback).
INSERT INTO processed_transactions (raw_transaction_id, member_number, category_id, direction, matched_by, categorization_rule_id)
VALUES (sqlc.arg(raw_transaction_id), sqlc.narg(member_number), sqlc.arg(category_id), sqlc.arg(direction), sqlc.narg(matched_by), sqlc.narg(categorization_rule_id))
RETURNING *;

-- name: ListEnabledCategorizationRules :many
-- The rule chain processing.Run walks, in evaluation order. Disabled rules
-- are skipped as if they didn't exist.
SELECT * FROM categorization_rules
WHERE enabled
ORDER BY priority, id;

-- name: ListReapplyCandidates :many
-- Backs POST /categorization-rules/{id}/reapply: every processed
-- transaction not set by hand dated on or after date_from, with the raw
-- fields the rules read and its current outcome to compare against.
SELECT
    pt.id, pt.direction, pt.category_id, pt.member_number, pt.matched_by, pt.categorization_rule_id,
    rt.transaction_date, rt.amount, rt.counter_account_number, rt.variable_symbol,
    rt.constant_symbol, rt.comment, rt.user_identification, rt.message_for_recipient,
    rt.transaction_type
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
WHERE NOT pt.category_set_manually
  AND pt.matched_by IS DISTINCT FROM 'manual'
  AND rt.transaction_date >= sqlc.arg(date_from)::date
ORDER BY pt.id;

-- name: ReapplyCategorization :execrows
-- Rewrites one row's automatic outcome. The manual guards are repeated so an
-- admin edit landing between ListReapplyCandidates and this update wins (0
-- rows). Leaves admin_comment alone — not part of categorization.
UPDATE processed_transactions
SET category_id = sqlc.arg(category_id),
    member_number = sqlc.narg(member_number),
    matched_by = sqlc.narg(matched_by),
    categorization_rule_id = sqlc.narg(categorization_rule_id)
WHERE id = sqlc.arg(id)
  AND NOT category_set_manually
  AND matched_by IS DISTINCT FROM 'manual';

-- name: ListCategorizationRules :many
-- Every rule, disabled ones included, in evaluation order — backs the admin
-- rules table.
SELECT * FROM categorization_rules
ORDER BY priority, id;

-- name: GetCategorizationRule :one
SELECT * FROM categorization_rules WHERE id = sqlc.arg(id);

-- name: CreateCategorizationRule :one
-- Only pattern rules are ever created; the two built-in kinds are seeded by
-- migration and exist at most once each.
INSERT INTO categorization_rules (
    priority, kind, category_id, enabled,
    counter_account_number, variable_symbol, constant_symbol,
    text_contains, transaction_type_contains, direction, note
) VALUES (
    sqlc.arg(priority), 'pattern', sqlc.arg(category_id), sqlc.arg(enabled),
    sqlc.narg(counter_account_number), sqlc.narg(variable_symbol), sqlc.narg(constant_symbol),
    sqlc.narg(text_contains), sqlc.narg(transaction_type_contains), sqlc.narg(direction), sqlc.narg(note)
)
RETURNING id;

-- name: UpdateCategorizationRule :one
-- Full overwrite of every editable field; kind never changes. For a built-in
-- rule the caller passes its fixed category and NULL conditions (the table's
-- CHECK rejects anything else anyway).
UPDATE categorization_rules
SET priority = sqlc.arg(priority),
    category_id = sqlc.arg(category_id),
    enabled = sqlc.arg(enabled),
    counter_account_number = sqlc.narg(counter_account_number),
    variable_symbol = sqlc.narg(variable_symbol),
    constant_symbol = sqlc.narg(constant_symbol),
    text_contains = sqlc.narg(text_contains),
    transaction_type_contains = sqlc.narg(transaction_type_contains),
    direction = sqlc.narg(direction),
    note = sqlc.narg(note)
WHERE id = sqlc.arg(id)
RETURNING id;

-- name: DeleteCategorizationRule :execrows
-- Built-in rules can't be deleted (only disabled) — the kind guard makes a
-- built-in and a missing id both 0 rows; the caller checks
-- GetCategorizationRule first to tell them apart. processed_transactions
-- that this rule decided keep their category, their categorization_rule_id
-- becomes NULL (ON DELETE SET NULL).
DELETE FROM categorization_rules WHERE id = sqlc.arg(id) AND kind = 'pattern';

-- name: CreatePaymentCoverage :exec
-- Several transactions may cover the same member/month (dues split across
-- payments), so a second payment landing on an already-covered month just
-- adds its own row. ON CONFLICT only guards the same transaction listing the
-- same month twice.
INSERT INTO payment_coverage (processed_transaction_id, member_number, covers_year, covers_month)
VALUES (sqlc.arg(processed_transaction_id), sqlc.arg(member_number), sqlc.arg(covers_year), sqlc.arg(covers_month))
ON CONFLICT (processed_transaction_id, covers_year, covers_month) DO NOTHING;

-- name: GetTransactionDetail :one
-- One row for the transaction browser's detail / edit view — same columns as
-- ListTransactions minus the window count. Covered months come from
-- ListCoverageForTransaction.
SELECT
    pt.id,
    rt.transaction_date,
    rt.amount,
    rt.currency,
    pt.direction,
    pt.category_id,
    tc.name AS category,
    pt.member_number,
    pt.matched_by,
    pt.category_set_manually,
    pt.is_public_visible,
    rt.variable_symbol,
    rt.specific_symbol,
    rt.constant_symbol,
    rt.counter_account_number,
    rt.counter_account_name,
    rt.message_for_recipient,
    rt.user_identification,
    rt.comment,
    pt.admin_comment,
    ba.color AS bank_account_color
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
JOIN transaction_categories tc ON tc.id = pt.category_id
LEFT JOIN bank_accounts ba ON ba.id = rt.bank_account_id
WHERE pt.id = sqlc.arg(id);

-- name: ListCoverageForTransaction :many
SELECT covers_year, covers_month
FROM payment_coverage
WHERE processed_transaction_id = sqlc.arg(processed_transaction_id)
ORDER BY covers_year, covers_month;

-- name: MemberExists :one
SELECT EXISTS (SELECT 1 FROM members WHERE member_number = sqlc.arg(member_number)) AS exists;

-- name: CategoryExists :one
SELECT EXISTS (SELECT 1 FROM transaction_categories WHERE id = sqlc.arg(id)) AS exists;

-- name: ListCategories :many
SELECT * FROM transaction_categories ORDER BY is_mandatory DESC, name;

-- name: CreateCategory :one
-- is_mandatory is never set true here — only the six with fixed ids (see
-- internal/categoryid) are mandatory. The id is generated. parent_id's
-- one-level rule is checked by the caller (handler.CreateCategory).
INSERT INTO transaction_categories (name, is_mandatory, parent_id)
VALUES (sqlc.arg(name), false, sqlc.narg(parent_id))
RETURNING *;

-- name: CategoryHasChildren :one
SELECT EXISTS (SELECT 1 FROM transaction_categories WHERE parent_id = sqlc.arg(id)::uuid) AS exists;

-- name: DeleteCategory :execrows
-- The is_mandatory=false guard means a mandatory category and a missing one
-- both come back as 0 rows affected — the caller (handler.DeleteCategory)
-- checks GetCategory first to tell those two cases apart. A category still
-- referenced by processed_transactions, categorization_rules or
-- budget_line_categories fails this with a foreign key violation instead.
DELETE FROM transaction_categories WHERE id = sqlc.arg(id) AND is_mandatory = false;

-- name: GetCategory :one
SELECT * FROM transaction_categories WHERE id = sqlc.arg(id);

-- name: GetCategoryByName :one
-- Names are unique labels; used where a category is only known by name
-- (fixtures).
SELECT * FROM transaction_categories WHERE name = sqlc.arg(name);

-- name: AssignTransactionToMember :one
-- Manual categorization, with or without a member match — member_number and
-- matched_by are both nullable so a category-only edit (no member) just
-- passes both as NULL. Coverage rows are managed separately by the caller in
-- the same DB transaction. admin_comment is also a full overwrite, same as
-- member_number — the caller (handler.AssignTransaction) always resends the
-- intended value, NULL clears it. Always marks category_set_manually, so
-- automatic re-categorization leaves this row alone from now on.
UPDATE processed_transactions
SET member_number = sqlc.arg(member_number),
    category_id = sqlc.arg(category_id),
    matched_by = sqlc.narg(matched_by),
    admin_comment = sqlc.arg(admin_comment),
    category_set_manually = true
WHERE id = sqlc.arg(id)
RETURNING id;

-- name: UnassignTransaction :one
-- Reverts a manual (or automatic) match: clears the member and matched_by, and
-- resets category to the direction-based default the caller passes in.
-- Clears category_set_manually: the row is back to automatic categorization.
UPDATE processed_transactions
SET member_number = NULL,
    matched_by = NULL,
    category_id = sqlc.arg(category_id),
    category_set_manually = false
WHERE id = sqlc.arg(id)
RETURNING id;

-- name: DeleteCoverageForTransaction :exec
DELETE FROM payment_coverage WHERE processed_transaction_id = sqlc.arg(processed_transaction_id);

-- name: InsertCoverageRow :exec
-- Another transaction already covering the same month is fine (split
-- payments); ON CONFLICT only makes a month repeated within one request's
-- `covers` a no-op.
INSERT INTO payment_coverage (processed_transaction_id, member_number, covers_year, covers_month)
VALUES (sqlc.arg(processed_transaction_id), sqlc.arg(member_number), sqlc.arg(covers_year), sqlc.arg(covers_month))
ON CONFLICT (processed_transaction_id, covers_year, covers_month) DO NOTHING;

-- name: CreateAuditLog :exec
-- Written by the handler.AuditLog middleware once per authenticated
-- POST/PUT/PATCH/DELETE request, after the handler has responded.
INSERT INTO audit_logs (
    actor_sub, actor_email,
    category, action, method, route, path, status_code
) VALUES (
    sqlc.arg(actor_sub), sqlc.narg(actor_email),
    sqlc.arg(category), sqlc.arg(action), sqlc.arg(method), sqlc.arg(route), sqlc.arg(path), sqlc.arg(status_code)
);

-- name: ListAuditLogs :many
-- Admin audit log (GET /audit-logs), newest first. Every filter arg is
-- nullable — NULL means "don't filter on this". date_from/date_to are
-- inclusive calendar days, compared against created_at in the session time
-- zone. Same limit/offset + count(*) OVER () pagination as ListTransactions.
SELECT
    id,
    created_at,
    actor_sub,
    actor_email,
    category,
    action,
    method,
    route,
    path,
    status_code,
    count(*) OVER () AS total_count
FROM audit_logs
WHERE (sqlc.narg(category)::text IS NULL OR category = sqlc.narg(category)::text)
  AND (sqlc.narg(actor_sub)::text IS NULL OR actor_sub = sqlc.narg(actor_sub)::text)
  AND (sqlc.narg(date_from)::date IS NULL OR created_at >= sqlc.narg(date_from)::date)
  AND (sqlc.narg(date_to)::date IS NULL OR created_at < sqlc.narg(date_to)::date + 1)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(lim)::int OFFSET sqlc.arg(off)::int;

-- name: ListBudgets :many
SELECT * FROM budgets ORDER BY year DESC;

-- name: GetBudget :one
SELECT * FROM budgets WHERE year = sqlc.arg(year);

-- name: CreateBudget :one
-- A second budget for the same year fails on the primary key; the caller
-- (handler.CreateBudget) reports it as 409.
INSERT INTO budgets (year, note) VALUES (sqlc.arg(year), sqlc.narg(note))
RETURNING *;

-- name: UpdateBudgetNote :one
UPDATE budgets SET note = sqlc.narg(note) WHERE year = sqlc.arg(year)
RETURNING *;

-- name: DeleteBudget :execrows
-- Cascades to budget_lines, budget_line_categories and budget_auditor_reports.
DELETE FROM budgets WHERE year = sqlc.arg(year);

-- name: UpsertBudgetAuditorReport :exec
-- One report per year; a re-upload replaces the previous one.
INSERT INTO budget_auditor_reports (budget_year, content)
VALUES (sqlc.arg(budget_year), sqlc.arg(content))
ON CONFLICT (budget_year) DO UPDATE SET content = EXCLUDED.content, uploaded_at = now();

-- name: GetBudgetAuditorReport :one
SELECT content FROM budget_auditor_reports WHERE budget_year = sqlc.arg(budget_year);

-- name: GetBudgetAuditorReportUploadedAt :one
-- Metadata only, so the budget report doesn't load the PDF itself.
SELECT uploaded_at FROM budget_auditor_reports WHERE budget_year = sqlc.arg(budget_year);

-- name: ListBudgetLines :many
-- In display order; ties (e.g. every line still at the default 0) by id, so
-- lines without an explicit order show in the order they were added.
SELECT * FROM budget_lines
WHERE budget_year = sqlc.arg(budget_year)
ORDER BY sort_order, id;

-- name: ListBudgetLineCategories :many
-- Every category mapping of one year, with its line's name — used both to
-- attach categories to lines and to report which line already owns a
-- category when a save would map it twice.
SELECT blc.budget_line_id, blc.category_id, bl.name AS line_name
FROM budget_line_categories blc
JOIN budget_lines bl ON bl.id = blc.budget_line_id
JOIN transaction_categories tc ON tc.id = blc.category_id
WHERE blc.budget_year = sqlc.arg(budget_year)
ORDER BY blc.budget_line_id, tc.name;

-- name: CreateBudgetLine :one
INSERT INTO budget_lines (budget_year, kind, group_name, name, budgeted_amount, sort_order, note)
VALUES (
    sqlc.arg(budget_year), sqlc.arg(kind), sqlc.narg(group_name), sqlc.arg(name),
    sqlc.arg(budgeted_amount)::numeric, sqlc.arg(sort_order), sqlc.narg(note)
)
RETURNING id;

-- name: UpdateBudgetLine :execrows
-- Full overwrite. Scoped to budget_year too, so a line id from another year's
-- budget is a 0-row miss (404), not a cross-year edit.
UPDATE budget_lines
SET kind = sqlc.arg(kind),
    group_name = sqlc.narg(group_name),
    name = sqlc.arg(name),
    budgeted_amount = sqlc.arg(budgeted_amount)::numeric,
    sort_order = sqlc.arg(sort_order),
    note = sqlc.narg(note)
WHERE id = sqlc.arg(id) AND budget_year = sqlc.arg(budget_year);

-- name: DeleteBudgetLineCategories :exec
DELETE FROM budget_line_categories WHERE budget_line_id = sqlc.arg(budget_line_id);

-- name: InsertBudgetLineCategory :exec
INSERT INTO budget_line_categories (budget_line_id, budget_year, category_id)
VALUES (sqlc.arg(budget_line_id), sqlc.arg(budget_year), sqlc.arg(category_id));

-- name: DeleteBudgetLine :execrows
-- Cascades to the line's budget_line_categories.
DELETE FROM budget_lines WHERE id = sqlc.arg(id) AND budget_year = sqlc.arg(budget_year);

-- name: GetBudgetLineActuals :many
-- "Actual" per budget line: the year's CZK transactions in the line's mapped
-- categories. A signed sum, not SUM(ABS(amount)) like
-- GetTransactionCategorySummary: a refund (money coming back on an expense
-- category, e.g. a cancelled venue deposit) reduces that line's spend rather
-- than adding to it. Expense lines report -SUM(amount), income lines
-- SUM(amount), so both read as positive in the normal case. Lines with no
-- categories or no transactions come back as 0. The date/currency filters
-- sit in the raw_transactions join so a line still gets a row when nothing
-- matches. Formatted as text by Postgres so a zero reads "0.00" like every
-- other amount (pgx renders a numeric zero as plain "0").
SELECT
    bl.id AS budget_line_id,
    COALESCE(SUM(CASE WHEN bl.kind = 'income' THEN rt.amount ELSE -rt.amount END), 0)::numeric(14,2)::text AS actual_total
FROM budget_lines bl
LEFT JOIN budget_line_categories blc ON blc.budget_line_id = bl.id
LEFT JOIN processed_transactions pt ON pt.category_id = blc.category_id
LEFT JOIN raw_transactions rt
       ON rt.id = pt.raw_transaction_id
      AND rt.currency = 'CZK'
      AND rt.transaction_date >= make_date(bl.budget_year, 1, 1)
      AND rt.transaction_date <  make_date(bl.budget_year + 1, 1, 1)
WHERE bl.budget_year = sqlc.arg(budget_year)
GROUP BY bl.id;

-- name: ListUnbudgetedCategoryTotals :many
-- The year's CZK transactions in categories no line of that year's budget
-- maps, per category and direction — what makes the budget table reconcile:
-- without it, a payment in an unmapped category would silently drop out of
-- both sums. internal_transfer and its sub-categories are left out, same as
-- in GetTransactionCategorySummary (money between our own accounts isn't
-- income or expense). total = SUM(ABS(amount)), the direction gives the sign.
SELECT
    tc.id AS category_id,
    tc.name AS category,
    pt.direction,
    SUM(ABS(rt.amount))::numeric(14,2) AS total
FROM processed_transactions pt
JOIN raw_transactions rt ON rt.id = pt.raw_transaction_id
JOIN transaction_categories tc ON tc.id = pt.category_id
WHERE rt.currency = 'CZK'
  AND rt.transaction_date >= make_date(sqlc.arg(budget_year)::int, 1, 1)
  AND rt.transaction_date <  make_date(sqlc.arg(budget_year)::int + 1, 1, 1)
  AND pt.category_id != sqlc.arg(internal_transfer_category_id)::uuid
  AND tc.parent_id IS DISTINCT FROM sqlc.arg(internal_transfer_category_id)::uuid
  AND NOT EXISTS (
        SELECT 1 FROM budget_line_categories blc
        WHERE blc.budget_year = sqlc.arg(budget_year)::int AND blc.category_id = pt.category_id)
GROUP BY tc.id, tc.name, pt.direction
ORDER BY pt.direction, total DESC;

-- name: CountOtherCurrencyTransactions :one
-- Budgets are always CZK, so the actuals skip any other currency; this count
-- is reported alongside so the skip isn't silent.
SELECT count(*)::int AS count
FROM raw_transactions
WHERE currency != 'CZK'
  AND transaction_date >= make_date(sqlc.arg(budget_year)::int, 1, 1)
  AND transaction_date <  make_date(sqlc.arg(budget_year)::int + 1, 1, 1);

-- name: CopyBudgetLines :exec
-- Copies every line (with its budgeted amount) of one year's budget into
-- another, already created one. Runs with CopyBudgetLineCategories in the
-- caller's transaction.
INSERT INTO budget_lines (budget_year, kind, group_name, name, budgeted_amount, sort_order, note)
SELECT sqlc.arg(to_year)::int, kind, group_name, name, budgeted_amount, sort_order, note
FROM budget_lines
WHERE budget_year = sqlc.arg(from_year)::int;

-- name: CopyBudgetLineCategories :exec
-- After CopyBudgetLines: copies the category mappings, matching old and new
-- lines by name (unique within a year).
INSERT INTO budget_line_categories (budget_line_id, budget_year, category_id)
SELECT new_line.id, new_line.budget_year, blc.category_id
FROM budget_line_categories blc
JOIN budget_lines old_line ON old_line.id = blc.budget_line_id
JOIN budget_lines new_line ON new_line.budget_year = sqlc.arg(to_year)::int AND new_line.name = old_line.name
WHERE old_line.budget_year = sqlc.arg(from_year)::int;
