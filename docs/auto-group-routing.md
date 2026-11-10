# Auto group routing and funding

Auto routing resolves the ordered groups allowed by the user and token. An explicit token snapshot is filtered by current permissions and its configured group limit; it never widens to the global Auto list. Model discovery uses this permission list without filtering it by wallet balance.

## Selecting a payable candidate

Routing uses the same billing-model resolution and free-model predicate as pricing. With `quota_setting.enable_free_model_pre_consume=false`, ordinary zero-price or zero-model-ratio models remain usable in positive-ratio groups. Zero group ratios also bypass preconsume. A zero estimated reservation alone is not proof that a model is free; tiered expressions retain their existing free-model semantics.

Paid candidates respect wallet-only, subscription-only, wallet-first and subscription-first preferences, including wallet-overflow restrictions. Subscription eligibility accounts for remaining quota, unlimited plans, and due resets. Missing funding context defers to actual billing. Database failures remain query errors.

Capacity checks are preliminary. Before any upstream request, HTTP and the first Responses WebSocket request can advance to later permitted Auto groups when actual preconsume returns `insufficient_user_quota`. Pricing is recalculated for the selected group. Failed token reservations are refunded synchronously; a refund failure stops fallback. Token-quota failures do not trigger funding fallback.

Strict affinity, explicit channel pins, and established WebSocket connections retain their binding. Retries with an existing billing reservation do not reject themselves because their own reservation exhausted the funding source. Funding results are scoped to one selection, not cached across requests or WebSocket frames.

## Errors

- No configured permitted Auto groups: Auto configuration error.
- No candidate channel for the requested model: model/channel unavailable.
- Available channels but no permitted payable candidate: `insufficient_user_quota`.
- Funding or channel lookup failure: database/query error.

If actual preconsume fails and later groups have no suitable channel, the original funding error is retained.

## Channel cache refresh

A successful channels query supplies the complete routing snapshot and channel metadata. Groups are initialized from that snapshot, without depending on matching ability rows. Disabled channels are excluded from routing. A successful empty snapshot removes old routes; a failed query retains the last valid snapshot and reports the database error. Polling positions are retained. Startup no longer rebuilds abilities in response to a cache-construction panic. This does not introduce a readiness guarantee for an initial database read failure.

## Regression coverage

`relay/auto_funding_test.go` covers free-model parity, payment preferences, subscription capacity/reset/expiry, exact reservation shortages, token refunds, permissions, strict affinity, locked WebSocket behavior, and query failures. `TestAutoFundingTransportsFallbackBeforeUpstream` in `controller/responses_websocket_test.go` exercises authenticated HTTP and WebSocket requests through a local gateway and upstream, checks zero calls to the unaffordable upstream, and verifies the free-group log and unchanged token/subscription balances. `model/channel_cache_test.go` covers successful, empty, disabled, mismatched-ability, failed-read, and polling-position snapshots.
