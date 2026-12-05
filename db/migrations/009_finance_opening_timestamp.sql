-- Finance: account opening balance cutoff.
BEGIN;

ALTER TABLE mimo.finance_accounts
    ADD COLUMN IF NOT EXISTS opening_timestamp timestamptz;

COMMIT;
