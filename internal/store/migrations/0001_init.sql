-- 0001_init.sql — tax-collection-service schema
-- Money is stored as integer cents (bigint). Dates are date; timestamps are timestamptz.

CREATE TABLE IF NOT EXISTS assessments (
    id                     uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    taxpayer_id            text        NOT NULL,
    tax_type               text        NOT NULL,
    reference              text        NOT NULL UNIQUE,
    principal_cents        bigint      NOT NULL CHECK (principal_cents > 0),
    principal_paid_cents   bigint      NOT NULL DEFAULT 0 CHECK (principal_paid_cents >= 0 AND principal_paid_cents <= principal_cents),
    interest_accrued_cents bigint      NOT NULL DEFAULT 0 CHECK (interest_accrued_cents >= 0),
    interest_paid_cents    bigint      NOT NULL DEFAULT 0 CHECK (interest_paid_cents >= 0 AND interest_paid_cents <= interest_accrued_cents),
    annual_interest_rate_bps integer   NOT NULL CHECK (annual_interest_rate_bps >= 0),
    interest_cap_ratio_bps integer     NOT NULL DEFAULT 10000 CHECK (interest_cap_ratio_bps >= 0),
    due_date               date        NOT NULL,
    accrued_through        date        NOT NULL,
    status                 text        NOT NULL CHECK (status IN ('open', 'partially_paid', 'in_plan', 'paid')),
    created_at             timestamptz NOT NULL DEFAULT now()
);

-- Supports the overdue portfolio report: only unpaid assessments are indexed.
CREATE INDEX IF NOT EXISTS idx_assessments_unpaid_due_date
    ON assessments (due_date) WHERE status <> 'paid';
CREATE INDEX IF NOT EXISTS idx_assessments_taxpayer
    ON assessments (taxpayer_id);

-- Append-only payment ledger. Rows are never updated or deleted.
CREATE TABLE IF NOT EXISTS payments (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    assessment_id         uuid        NOT NULL REFERENCES assessments (id),
    amount_cents          bigint      NOT NULL CHECK (amount_cents > 0),
    interest_portion_cents  bigint    NOT NULL CHECK (interest_portion_cents >= 0),
    principal_portion_cents bigint    NOT NULL CHECK (principal_portion_cents >= 0),
    paid_on               date        NOT NULL,
    idempotency_key       text        NOT NULL UNIQUE,
    created_at            timestamptz NOT NULL DEFAULT now(),
    CHECK (interest_portion_cents + principal_portion_cents = amount_cents)
);

CREATE INDEX IF NOT EXISTS idx_payments_assessment ON payments (assessment_id);

CREATE TABLE IF NOT EXISTS payment_plans (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    assessment_id  uuid        NOT NULL REFERENCES assessments (id),
    installments   integer     NOT NULL CHECK (installments BETWEEN 1 AND 60),
    first_due_date date        NOT NULL,
    total_cents    bigint      NOT NULL CHECK (total_cents > 0),
    status         text        NOT NULL CHECK (status IN ('active', 'cancelled')),
    created_at     timestamptz NOT NULL DEFAULT now()
);

-- At most one active plan per assessment, enforced by the database.
CREATE UNIQUE INDEX IF NOT EXISTS one_active_plan_per_assessment
    ON payment_plans (assessment_id) WHERE status = 'active';

CREATE TABLE IF NOT EXISTS plan_installments (
    plan_id      uuid    NOT NULL REFERENCES payment_plans (id) ON DELETE CASCADE,
    number       integer NOT NULL CHECK (number >= 1),
    due_date     date    NOT NULL,
    amount_cents bigint  NOT NULL CHECK (amount_cents > 0),
    PRIMARY KEY (plan_id, number)
);

-- Append-only audit trail: every state change leaves a row here.
CREATE TABLE IF NOT EXISTS assessment_events (
    id            bigserial PRIMARY KEY,
    assessment_id uuid        NOT NULL REFERENCES assessments (id),
    event_type    text        NOT NULL,
    payload       jsonb       NOT NULL DEFAULT '{}'::jsonb,
    created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_assessment_events_assessment
    ON assessment_events (assessment_id, id);
