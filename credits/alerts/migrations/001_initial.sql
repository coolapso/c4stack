-- The balance below which an account's owner wants an email. No row means no alert.
CREATE TABLE IF NOT EXISTS credit_alerts (
    account_id uuid PRIMARY KEY REFERENCES accounts (id) ON DELETE CASCADE,
    threshold_cents bigint NOT NULL CHECK (threshold_cents > 0),
    -- When the owner was last alerted, or chose an amount the balance was already
    -- below. NULL means the next drop below the amount sends an alert.
    alerted_at timestamptz,
    -- Holds back the next attempt after an email could not be sent.
    retry_after timestamptz
);
