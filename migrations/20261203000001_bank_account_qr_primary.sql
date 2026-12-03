-- +goose Up
-- +goose StatementBegin
-- Marks the one bank account whose IBAN goes into members' QR payment codes.
-- At most one account holds it (partial unique index); moving it to another
-- account clears it first, in the same DB transaction. A soft-deleted account
-- never keeps it (DeleteBankAccount clears it).
ALTER TABLE bank_accounts ADD COLUMN is_qr_primary BOOLEAN NOT NULL DEFAULT false;

CREATE UNIQUE INDEX bank_accounts_qr_primary_key ON bank_accounts (is_qr_primary) WHERE is_qr_primary;

UPDATE bank_accounts SET is_qr_primary = true
WHERE id = (SELECT min(id) FROM bank_accounts WHERE deleted_at IS NULL AND currency = 'CZK');
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE bank_accounts DROP COLUMN is_qr_primary;
-- +goose StatementEnd
