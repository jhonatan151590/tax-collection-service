# tax-collection-service

[![ci](https://github.com/jhonatan151590/tax-collection-service/actions/workflows/ci.yml/badge.svg)](https://github.com/jhonatan151590/tax-collection-service/actions/workflows/ci.yml)

Backend service for **municipal tax collection**: tax assessments, simple daily interest with a
cap, payments allocated to interest first (idempotent, append-only ledger), payment plans,
an overdue portfolio report and an audit trail.

It is written in **Go** (standard library HTTP router only) on **PostgreSQL** (pgx v5), with
integer-cents money arithmetic and every state change in a single locked transaction.

> This is a self-contained, anonymized version of the domain I work on professionally:
> property tax and public lighting levies, payment agreements and enforcement (coactive
> collection) for Colombian municipalities. See [`docs/case-study.md`](docs/case-study.md) for
> the production incident that motivated some of the design choices.

---

## Why this exists

Most portfolio APIs are CRUD. This one models something harder: **money that is owed, accrues
over time and must never be double-charged**. The interesting parts are not the endpoints, they
are the invariants:

- Amounts are `int64` **cents** everywhere. No floats touch money.
- Interest is simple and daily, truncated to cents, and capped so lifetime interest never
  exceeds `principal × interest_cap_ratio_bps`.
- A payment always pays **accrued interest first, then principal**.
- Payments are **idempotent** through the `Idempotency-Key` header and a `UNIQUE` constraint.
- The `payments` and `assessment_events` tables are **append-only**.
- Every mutation locks the assessment row (`SELECT … FOR UPDATE`) and runs in one transaction.
- The database enforces the same rules the domain enforces (checks, unique partial index).

---

## Architecture

```
cmd/api                 main: config, pool with retry, embedded migrations, graceful shutdown
internal/
  config/               environment configuration with validation
  domain/               pure business rules, no I/O  (assessment, interest, payment, plans)
  store/                PostgreSQL adapter (pgx v5) + embedded SQL migrations
  httpapi/              JSON/HTTP layer (net/http ServeMux, Go 1.22+ routing) + middleware
docs/case-study.md      production incident write-up (materialized view / 504)
```

The dependency direction is inward: `httpapi → domain ← store`. The HTTP layer depends on a
small `Store` interface, which is why handlers are tested with an in-memory fake while the
PostgreSQL adapter is tested against a real database.

```
client ──HTTP──▶ httpapi (decode, validate, map errors) ──▶ Store interface
                                                        └──▶ postgres.Store ──▶ PostgreSQL
                                                                 ▲
                                                          domain rules
```

---

## Quick start

### Docker Compose (one command)

```bash
docker compose up --build
# API on http://localhost:8080, PostgreSQL on localhost:5432
```

### Local Go

```bash
export DATABASE_URL="postgres://postgres:postgres@localhost:5432/tax?sslmode=disable"
go run ./cmd/api          # applies migrations on start-up (AUTO_MIGRATE=true by default)
```

### Environment variables

| Variable | Default | Purpose |
|---|---|---|
| `DATABASE_URL` | `postgres://postgres:postgres@localhost:5432/tax?sslmode=disable` | PostgreSQL DSN |
| `PORT` | `8080` | HTTP port |
| `DEFAULT_ANNUAL_RATE_BPS` | `2640` | Default annual interest rate in basis points (26.40%) |
| `DEFAULT_INTEREST_CAP_RATIO_BPS` | `10000` | Default lifetime interest cap (100% of principal) |
| `AUTO_MIGRATE` | `true` | Apply embedded migrations on start-up |

---

## Walkthrough

```bash
# 1. Create an assessment (tax debt) due on 2026-01-15
curl -s -X POST localhost:8080/v1/assessments -H 'Content-Type: application/json' -d '{
  "taxpayer_id": "tx-001",
  "tax_type": "property_tax",
  "reference": "PRED-2026-0001",
  "principal_cents": 1000000,
  "due_date": "2026-01-15"
}'
# -> 201 {"id":"…","status":"open","balance":{"principal_outstanding_cents":1000000,
#          "interest_due_cents":…,"total_due_cents":…,"days_overdue":…}, …}

# 2. Register a payment (idempotent: repeat the same call with the same key)
curl -s -X POST localhost:8080/v1/assessments/$ID/payments \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: pay-001' \
  -d '{"amount_cents": 100000}'
# -> 201 {"payment":{"interest_portion_cents":21698,"principal_portion_cents":78302,…},
#          "assessment":{"status":"partially_paid",…},"replayed":false}
# Repeating with the same key -> 200 with "replayed":true and the same payment id.

# 3. Put the balance on a 6-instalment payment plan (status -> in_plan)
curl -s -X POST localhost:8080/v1/assessments/$ID/payment-plan \
  -H 'Content-Type: application/json' \
  -d '{"installments": 6, "first_due_date": "2026-03-01"}'

# 4. Cancel the plan (status -> partially_paid)
curl -s -X DELETE localhost:8080/v1/assessments/$ID/payment-plan

# 5. Overdue portfolio report
curl -s localhost:8080/v1/reports/overdue

# 6. Audit trail
curl -s localhost:8080/v1/assessments/$ID/events
```

---

## API

| Method | Path | Description |
|---|---|---|
| `GET` | `/healthz` | Liveness probe |
| `POST` | `/v1/assessments` | Create an assessment (`201`) |
| `GET` | `/v1/assessments/{id}` | Assessment + projected `balance` as of today (`200`) |
| `GET` | `/v1/assessments/{id}/events` | Audit trail, chronological (`200`) |
| `POST` | `/v1/assessments/{id}/payments` | Register a payment. Requires `Idempotency-Key` header. `201` new, `200` replay |
| `POST` | `/v1/assessments/{id}/payment-plan` | Finance the current balance in N monthly instalments, status → `in_plan` (`201`) |
| `DELETE` | `/v1/assessments/{id}/payment-plan` | Cancel the active plan (`200`) |
| `GET` | `/v1/reports/overdue` | Overdue assessments with days overdue and balances (`200`) |

**Create assessment body**

```json
{
  "taxpayer_id": "tx-001",
  "tax_type": "property_tax",
  "reference": "PRED-2026-0001",
  "principal_cents": 1000000,
  "due_date": "2026-01-15",
  "annual_interest_rate_bps": 2640,
  "interest_cap_ratio_bps": 10000
}
```

`annual_interest_rate_bps` and `interest_cap_ratio_bps` are optional and fall back to the
configured defaults. Dates are `YYYY-MM-DD`.

**Errors** share one shape:

```json
{"error": {"code": "overpayment", "message": "payment of 2000000 cents exceeds total amount due (1021698 cents)"}}
```

| HTTP | `code` | When |
|---|---|---|
| `400` | `validation_error` | Invalid or missing field, malformed JSON, unknown field |
| `404` | `not_found` | Unknown assessment or route |
| `409` | `conflict` | Duplicate `reference`; `Idempotency-Key` reused with a different payload |
| `409` | `invalid_transition` | Payment on a paid assessment; second active plan; cancel without a plan |
| `422` | `overpayment` | Payment larger than total amount due (principal + accrued interest) |
| `500` | `internal_error` | Unexpected failure (details are logged, not returned) |

---

## Domain rules

### Interest

```
interest_cents = principal_outstanding × (annual_rate_bps / 10000) × days / 365
```

- Simple, daily, integer arithmetic, truncated to whole cents.
- Accrues from `greatest(due_date, accrued_through)` up to the date being evaluated.
- Lifetime accrued interest is capped at `principal × interest_cap_ratio_bps / 10000`.
- Reads project interest to "today" without mutating the row; mutations persist the accrual
  up to the business date of the operation (`paid_on` for payments, today for plans).

### Payments

- Payload: `{"amount_cents": 100000, "paid_on": "2026-02-14"}` (`paid_on` optional, defaults to today).
- Allocation: **accrued interest first, then outstanding principal**.
- A payment greater than the total due is rejected with `422 overpayment` — overpayments are a
  business decision (refund/credit note), not something an API should silently absorb.
- An `Idempotency-Key` is mandatory. The first call creates the payment (`201`); a retry with
  the same key and payload returns the original payment (`200`, `"replayed": true`) without
  touching balances; the same key with a different assessment or amount returns `409 conflict`.
- If two requests with the same key race, the unique index on `payments.idempotency_key` makes
  the loser roll back and return the winner's payment.

### Status machine

```
            payment (partial)                 payment (total due)
   open ──────────────────────▶ partially_paid ─────────────────────▶ paid
     │                               ▲   │                              ▲
     │            start plan         │   │  cancel plan                 │
     └──────────────────────────────▶│   ▼                              │
                                  in_plan ────────── payment (total) ───┘
```

- Starting a plan freezes the balance (principal outstanding + interest arrears) into N
  monthly instalments; the last one absorbs rounding. At most **one active plan** per
  assessment, enforced by a partial unique index.
- Payments while `in_plan` keep the status `in_plan` unless the debt is fully paid.

### Audit trail

Every state change appends a row to `assessment_events` in the same transaction:
`assessment_created`, `payment_registered`, `payment_plan_started`, `payment_plan_cancelled`.
Nothing is ever updated or deleted in `payments` or `assessment_events`.

---

## Data model

| Table | Purpose | Key constraints |
|---|---|---|
| `assessments` | Current state of each tax debt | `reference UNIQUE`; checks on paid ≤ principal/accrued; `status IN (…)` |
| `payments` | Append-only payment ledger | `idempotency_key UNIQUE`; interest + principal = amount |
| `payment_plans` | Payment agreements | one active plan per assessment (partial unique index) |
| `plan_installments` | Plan schedule | `(plan_id, number)` primary key |
| `assessment_events` | Audit trail | `jsonb` payload, indexed by `(assessment_id, id)` |

Migrations live in `internal/store/migrations/` and are embedded in the binary. They are
idempotent (`CREATE TABLE IF NOT EXISTS`) and applied on start-up when `AUTO_MIGRATE=true`.

---

## Testing

```bash
make test                 # unit tests: domain rules + HTTP layer with an in-memory store
make test-integration     # store tests against a real PostgreSQL (needs the db container)
make test-race            # go test -race ./...
```

- `internal/domain`: table-driven tests for interest, the interest cap, allocation order,
  overpayment, early payoff, schedule rounding (Jan 31 + 1 month = Feb 28), plan lifecycle.
- `internal/httpapi`: end-to-end handler tests with `httptest` and an in-memory fake of the
  `Store` port: status codes, error mapping, idempotent replay, plan transitions, reports.
- `internal/store` (`-tags=integration`): the full lifecycle against PostgreSQL, including
  duplicate-reference conflict, idempotency replay and key-reuse conflict, the partial unique
  index on active plans and the audit trail.

CI runs vet, race tests and build on every push, and a second job runs the integration tests
against a `postgres:17-alpine` service.

---

## Design decisions and trade-offs

| Decision | Why | Trade-off |
|---|---|---|
| Integer cents, no floats | Money must be exact and auditable | Callers must send cents; formatting is a client concern |
| `net/http` ServeMux instead of a framework | Go 1.22+ patterns cover this API; zero dependencies | No built-in middleware ecosystem |
| `pgx/v5` + hand-written SQL | Explicit locking and query plans; no ORM surprises | More SQL to maintain |
| Business date passed in (`paid_on`) | Payments can be back-valued or tested deterministically | Caller is responsible for a sensible date |
| Idempotency stored in the same table as payments | One constraint, no extra table, race-safe | Replays must carry the same payload to be recognised |
| Planned instalments are informational | Scope control: the plan freezes the balance, but payments are not matched to individual instalments | Linking payments to instalments is the next step (roadmap) |
| Interest projected on reads | No nightly batch job required for the API to be correct | Long-running reports should be computed from a snapshot at scale |

### Out of scope (on purpose)

Authentication and rate limiting (the service sits behind a gateway in real deployments),
multi-currency, inflation-indexed adjustments (UVT/CPI), penalty fees, linking payments to
specific plan instalments, and enforcement workflow (seizure orders, remission letters).

---

## Roadmap

- Allocate payments to individual plan instalments and flag missed ones.
- `GET /v1/assessments?taxpayer_id=…` with cursor pagination.
- OpenTelemetry traces and Prometheus metrics (`/metrics`).
- Optimistic concurrency for read-modify-write clients (`ETag` / `If-Match`).
- Load test of the overdue report and index tuning with realistic volumes.
- `golangci-lint` in CI.

---

## License

MIT — see [LICENSE](LICENSE).
