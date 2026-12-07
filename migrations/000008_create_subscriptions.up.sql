CREATE TABLE subscriptions (
    id                 BIGSERIAL PRIMARY KEY,
    user_id            BIGINT NOT NULL UNIQUE REFERENCES users (id) ON DELETE CASCADE,
    account_id         BIGINT NOT NULL REFERENCES accounts (id),
    status             TEXT NOT NULL CHECK (status IN ('active', 'past_due', 'canceled')),
    current_period_end TIMESTAMPTZ NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The renewal worker only looks at subscriptions it may charge.
CREATE INDEX subscriptions_due_idx ON subscriptions (current_period_end)
    WHERE status IN ('active', 'past_due');

-- One row per paid period. UNIQUE makes charging the same period twice impossible,
-- even if two workers or a retried request race each other.
CREATE TABLE subscription_charges (
    id              BIGSERIAL PRIMARY KEY,
    subscription_id BIGINT NOT NULL REFERENCES subscriptions (id) ON DELETE CASCADE,
    account_id      BIGINT NOT NULL REFERENCES accounts (id),
    amount          BIGINT NOT NULL CHECK (amount > 0),
    period_end      TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, period_end)
);
