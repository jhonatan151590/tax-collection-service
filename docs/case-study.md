# Case study: the 504 that came from a materialized view

> Sanitized write-up of a production incident on a municipal tax platform. No client names,
> no credentials and no real taxpayer data appear in this document.

## Context

The platform lets municipalities search taxpayers by document, entity and tax, and shows
their account status (assessed debt, payments, accrued interest, payment agreements). The
search endpoint went through a SQL view that, for each taxpayer, could lazily refresh an
expired materialized view of the account status.

One morning every search in one municipality started returning **504 Gateway Timeout** — for
any document, any tax. The database was not down: other modules kept working.

## Investigation

1. **Reproduce and isolate.** Every search through the same function timed out. Direct
   queries against the base tables were fast. The problem was inside the view.
2. **Read the plan.** `EXPLAIN (ANALYZE, BUFFERS)` showed the filter by entity, tax and
   document applied **after** a `LATERAL` function call that refreshed every expired row in
   the materialized view, regardless of which taxpayer was being searched.
3. **Understand the trigger.** The materialized view rows carry an `expiration_time`. The
   lazy branch refreshed *all* rows where `expiration_time <= CURRENT_TIMESTAMP`. After a
   batch of accrual runs, thousands of rows were expired at once, so the first search of the
   day tried to refresh all of them inside a single request.
4. **Root cause.** The refresh strategy was "refresh everything expired when someone reads",
   with no scoping to the entity/tax/document being searched. It worked at low data volumes
   and collapsed when the number of expired rows grew.

## Fix

- **Push the predicates down.** The view was rewritten so the taxpayer/entity/tax filters are
  applied *before* the refresh function is invoked — one expired row per search instead of
  thousands.
- **Keep correctness first.** The account status still reflects fresh data for the row being
  read; the change is *which* rows get refreshed in the context of a request, not *whether*
  the data is consistent.
- **Verify.** Plan before/after, row counts, and a rollback script. The endpoint went from
  a hard timeout to a normal response.

## What I took from it

- **A materialized view is a cache with an invalidation policy.** If the policy is "refresh
  on read", the read path must scope the refresh to what the reader needs.
- **Query plans are part of the product.** The SQL was syntactically fine; the plan was the
  bug. Reviewing plans is part of reviewing query changes.
- **`CURRENT_TIMESTAMP` inside a view hides a batch job.** Lazy refresh turns a background
  workload into request latency; when data grows, the bill arrives in the worst place.
- **The same discipline applies to writes.** On this platform, bulk operations on live
  financial data (reassigning enforcement cases across delegates, transitioning stages,
  suspending cases tied to payment agreements) are done with transaction-scoped scripts,
  pre-flight row-count assertions and documented rollback runbooks — because a wrong write on
  a tax bill is not a bug, it is a liability.

## How this repository reflects it

- `internal/domain` keeps the money rules pure and testable, including the rate cap.
- `internal/store` makes the locking and transaction boundaries explicit (`FOR UPDATE`,
  single transaction per mutation, audit event in the same transaction).
- `README.md` documents invariants and trade-offs instead of only endpoints.
