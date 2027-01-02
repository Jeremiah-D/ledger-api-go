# ledger-api-go

> **Portfolio reconstruction** — a rebuild project created to demonstrate ledger/settlement engineering skills. This is not production code from any employer.

## Inspiration

The design borrows its posting semantics from a publicly described concept: **"idempotent fill settlement"** — the idea that re-submitting the same settlement must never book twice. Double-entry accounting is used here purely as this repo's own implementation pattern; no claim is made about any employer's systems.

## What this implements

- An in-memory double-entry ledger (`ledger` package) written with the Go standard library only.
- Money is represented as integer cents (`int64`); floating point is never used for amounts.
- Every journal entry touches exactly two accounts: the debit account's balance increases by the amount, the credit account's decreases by the same amount, so the sum of all balances is always zero.
- Entries are validated before booking: non-empty ID, distinct non-empty debit/credit accounts, and `amount_cents > 0`.
- Every post commits atomically under one mutex: the journal row, the idempotency index, both net balances, and both per-account debit/credit totals land together — readers never see a half-posted entry.
- The ledger tracks per-account total debits and total credits alongside net balances, so any account's trial balance is a single read. `VerifyAccountingEquation` checks the books: every account's net equals its debits minus its credits, and total debits equal total credits ledger-wide.
- Posting is idempotent: submitting an entry with a previously used `IdempotencyKey` returns the original entry and books nothing again. The retention TTL can be revised at runtime with `SetIdempotencyTTL` (a non-positive TTL disables expiry): the new TTL governs every later `ExpireIdempotencyKeys` sweep and `Post` lazy sweep immediately, since both read the live field, while already-evicted keys are never resurrected; the revision lands one `idempotency_ttl_amended` audit event and rides the `idempotency_ttl` config line through snapshots. The lazy sweep's throttle interval can be revised at runtime with `SetKeyPruneInterval` (LG-349, default 1m, non-positive intervals rejected): one valve paces the idempotency-key sweep and the monthly-spend, large-tx-report, and daily-outflow bucket sweeps, effective from the next lazy check, audited as `key_prune_interval_retuned`, and a restart restores 1m.
- All state is guarded by an `RWMutex`: reads (`Balance`, `Snapshot`, listings, chain verification) take the read lock and run concurrently, while `Post` and idempotency-key expiry take the write lock. Reads never block each other — only writers serialize.
- A per-account index maps each account to the IDs of the entries that touched it (as debit or credit leg), so per-account listing scans only that account's entries instead of the whole journal.
- Every post appends a tamper-evident audit-chain link: `SHA-256(prevHash || entry)` over a length-prefixed encoding of the entry's fields (standard library only). Rewriting a journaled entry, deleting a link, or splicing the chain breaks the hash continuity, and `VerifyChain` / `GET /entries/verify` detect it by recomputation.
- Snapshots commit to the balance sheet too: every export builds a deterministic Merkle tree over `(account, currency) -> balance` leaves (`SHA-256`, standard library) and writes the root into the snapshot header; `GET /accounts/{id}/merkle-proof` serves offline-verifiable inclusion proofs, the backup worker anchors the root with the snapshot version in the sealed audit trail, and `ImportSnapshot` rejects a header whose root does not recompute from the refolded balances. `GET /exports/snapshot` streams that same JSONL snapshot over HTTP (`application/x-ndjson`, one record per line, written straight to the response without buffering); because the meta row carries `ExportedAt`, two exports differ only in that row, and `ImportSnapshot` is its inverse.
- A thin `net/http` JSON API exposes the ledger: no external dependencies.
- Opt-in journal rules (`PUT /rules/{id}`): match raw postings on account/currency/amount range and auto-append derived journal legs (tax withholding, platform fees). Rules fire only after the principal clears the full `Post` check order; each derived leg re-runs the frozen/overdraft/daily-limit/period gates on the aggregate outflow, the commit is atomic, illegal rules are rejected at construction, rule changes land in the structured audit log, and the rule set round-trips through snapshots.

## API

### API versioning

The API negotiates versions two ways, with identical semantics:

- **Path prefix:** `GET /v1/entries` (preferred for servers)
- **Accept header:** `Accept: application/vnd.ledger.v1+json` (preferred for client negotiation)

A request that names no version keeps the legacy behavior exactly: it is
served the latest stable version (currently `v1`) with the legacy
bare-JSON response shape, so existing integrations keep working. A
request that names a version explicitly gets the versioned envelope
`{"api_version": "v1", "data": ...}` around every JSON response body.
Non-JSON surfaces (Prometheus exposition on `/metrics`, CSV/SQL exports,
JSONL audit streams, SSE) keep their own content types and carry the
resolved version in the `X-API-Version` header instead. Naming an unknown
version (e.g. `/v2/entries`) or conflicting signals (path says `v1`,
Accept says `v9`) is a `406` listing the supported versions.

Deprecated endpoints stay fully functional until their sunset date but
answer with `Deprecation: true`, a `Sunset` date, and a
`Link: <successor>; rel="successor-version"` header:

| Endpoint | Sunset | Successor |
|---|---|---|
| `POST /entries` | 2027-06-30 | `POST /entries/batch` (a one-entry batch carries identical semantics and gate coverage) |
| `POST /transfers/reviews/approve` | 2027-06-30 | `POST /transfers/{id}/approve` (bulk approval bypasses per-transfer review scrutiny) |

```bash
curl -s localhost:8080/v1/entries?limit=1 | head -c 120
# {"api_version":"v1","data":{"entries":[...],"next_cursor":...}}
curl -s -D - -o /dev/null -X POST localhost:8080/entries -d '{}' | grep -i -E 'deprecation|sunset|link|x-api-version'
# Deprecation: true / Sunset: Wed, 30 Jun 2027 00:00:00 GMT /
# Link: </entries/batch>; rel="successor-version" / X-API-Version: v1
```

### `POST /entries`

```bash
curl -s -X POST localhost:8080/entries \
  -H 'Content-Type: application/json' \
  -d '{"debit_account":"cash","credit_account":"equity","amount_cents":1000,"idempotency_key":"inv-001"}'
```

- First-time post → `201` with the entry JSON (the server generates `id` and `created_at`).
- Re-post with the same `idempotency_key` → `200` with the originally posted entry.
- Invalid entry (empty account, debit == credit, amount ≤ 0, malformed JSON,
  unknown JSON field, or trailing data after the JSON value) → `400` with an
  `{"error": ...}` body.
- Body larger than `LEDGER_MAX_BODY_BYTES` (default 1 MiB) → `413`. The cap
  can be revised at runtime with `SetMaxBodyBytes` (LG-334): tightening or
  loosening takes effect for the next request, a request already in flight
  keeps the cap it started under, and a non-positive value is rejected with
  the live cap unchanged. A restart restores the `LEDGER_MAX_BODY_BYTES`
  value. A revision is recorded only in the process log, not the audit
  chain — the chain records ledger-domain events only, and package main has
  no seam to append arbitrary events to it.
- Either leg of the entry names a **frozen** account → `403`
  `{"error":"ledger: account is frozen"}`. The rejection is counted in
  `ledger_frozen_rejections_total`.
- Either leg of the entry names an account on the **sanctions/denylist**
  (exact account ID or prefix pattern, see `POST /denylist`) → `422`
  `{"error":"ledger: account is on the sanctions/denylist: ..."}`. Screening
  runs before the idempotency replay check — a denied request leaves no
  idempotency trace — and the attempt is recorded as a `denylist_rejected`
  audit event. The rejection is counted in
  `ledger_denylist_rejections_total`.
- The credit (payer) account is **overdraft-protected** and the posting would
  take its balance below zero → `422`
  `{"error":"ledger: posting would overdraw a protected account"}`. The
  rejection is counted in `ledger_overdraft_rejections_total`.
- The credit (payer) account has a **daily outflow limit** and the posting
  would take its UTC-day cumulative outflow above the limit → `422`
  `{"error":"ledger: posting would exceed the account's daily outflow limit"}`.
  The rejection is counted in `ledger_daily_limit_rejections_total`.
- `memo`: optional free-form note, at most 255 UTF-8 characters (an order
  ID, an invoice reference, a reconciliation tag). It is journaled with
  the entry, covered by the audit-chain hash, queryable via
  `GET /entries?memo=`, and echoed by dry-run legs. Overlong memos → `400`.
- `external_ref`: optional external business reference, at most 64 UTF-8
  characters (a payment provider's transaction ID, an external order
  number). Unlike the memo it is a **uniqueness domain**: no two journal
  rows in the ledger may carry the same non-empty reference, so downstream
  systems can correlate journal rows with external records unambiguously.
  It is journaled with the entry, covered by the audit-chain hash,
  queryable via `GET /entries?ref=` (exact match), and rejected with `400`
  when overlong or duplicated. Independent of the idempotency-key
  namespace: an idempotent replay returns the original entry without
  consulting the reference index.
- `attachments`: optional evidence references for the entry (a receipt
  scan, an invoice PDF, a compliance document) — at most 8 `https` URIs,
  each at most 512 UTF-8 characters. They are journaled with the entry,
  covered by the audit-chain hash (rewriting a journaled attachment breaks
  the chain exactly like rewriting an amount), carried through snapshots
  and idempotent replays, and echoed by `GET /entries`. `POST /transfers`
  stamps them on the principal entry (the fee leg carries none);
  `POST /entries/{id}/reverse` inherits the original entry's attachments;
  `POST /holds/{id}/capture` stamps the capture's attachments on the
  settlement entry. Anything else — more than 8, a non-`https` URI, or an
  overlong URI — is rejected with `400` before anything is recorded.
- `metadata`: optional structured metadata for the entry — downstream
  reconciliation tags like `channel=alipay` or `risk_score=12`. At most 16
  pairs; keys are 1–64 characters of `[A-Za-z0-9._-]`, values at most 256
  UTF-8 characters. It is journaled with the entry, covered by the
  audit-chain hash (keys sorted, deterministic encoding; rewriting a
  journaled tag breaks the chain exactly like rewriting an amount —
  entries without metadata hash exactly as before), carried through
  snapshots and idempotent replays, queryable via
  `GET /entries?meta.<key>=<value>` (composes with `?memo=`, `?ref=`,
  the time window, and cursor pagination), and echoed by dry-run legs.
  `POST /transfers` stamps it on the principal entry (the fee leg, FX
  conversion legs, and the spread leg carry none — on cross-currency
  transfers it rides the `/fx` leg, mirroring the memo); each
  `POST /entries/batch` leg carries its own; `POST /entries/{id}/reverse`
  takes the caller's metadata (the original's is **not** inherited);
  `POST /holds/{id}/capture` stamps it on the settlement entry. Internal
  and system-derived postings (journal-rule legs, accruals, dividends)
  carry none. Anything else — more than 16 pairs, a malformed key, or an
  overlong value — is rejected with `400` before anything is recorded.

### `POST /entries/batch`

Atomic bulk settlement: one request commits several double-entry entries
(a payroll run, a merchant batch settlement) — either every new entry
lands or nothing does. One bad leg rejects the whole batch; the frozen /
overdraft / daily-limit risk controls apply per entry, evaluated
sequentially in batch order, so a batch cannot dodge a guard by splitting
one overdrawing outflow into small legs.

```bash
curl -s -X POST localhost:8080/entries/batch \
  -H 'Content-Type: application/json' \
  -d '{"batch_id":"payroll-2026-10","idempotency_key":"bk-001","entries":[
    {"entry_id":"p-001","debit_account":"alice","credit_account":"payroll","amount_cents":500000,"currency":"USD"},
    {"entry_id":"p-002","debit_account":"bob","credit_account":"payroll","amount_cents":450000,"currency":"USD"}
  ]}'
# 201 {"batch_id":"payroll-2026-10","entries":[...],"duplicate":false}
```

- First-time batch → `201` with the receipt. The server generates
  `batch_id` and per-entry `id` values when the client omits them.
- Re-post with the same batch `idempotency_key` → `200` with the original
  receipt (`duplicate: true`); nothing is booked again.
- Each entry's own `idempotency_key` shares the `POST /entries` key
  namespace: a key already posted resolves to the originally posted entry
  (returned in the receipt, booked nothing), while the batch's fresh
  entries commit normally.
- Invalid batch (empty batch, bad leg, duplicate entry IDs in the batch,
  an entry ID already journaled, or a duplicated new entry key) → `400`.
- A leg through a **frozen** account → `403`; a leg that would overdraw an
  **overdraft-protected** payer or breach a **daily outflow limit** →
  `422`. Rejections are counted in the same
  `ledger_frozen/overdraft/daily_limit_rejections_total` counters as
  single posts.
- Committed entries carry `batch_id`, so a bulk settlement traces back to
  its batch; each entry gets its own audit-chain link, so `GET
  /entries/verify` and `POST /reconcile` cover batch entries exactly like
  ordinary postings. Batch keys expire with the idempotency TTL like every
  other key namespace and survive disaster-recovery snapshots.
- Attempts and replays are counted in `ledger_batch_total` and
  `ledger_batch_idempotency_hits_total`.

### `POST /transfers/batch`

Atomic bulk transfers: one request commits several transfers (a payroll
run, a merchant batch settlement) — either every transfer lands or none
do (Go: `ledger.PostBatchTransfer`). Each transfer is a full
`POST /transfers` (fee resolution, FX conversion, idempotency replay,
frozen/overdraft/daily-limit/period risk controls, dual-control review);
the batch is the unit of atomicity.

```bash
curl -s -X POST localhost:8080/transfers/batch \
  -H 'Content-Type: application/json' \
  -d '{"batch_id":"payroll-2026-10","idempotency_key":"btk-001","transfers":[
    {"transfer_id":"t-001","from_account":"payroll","to_account":"alice","amount_cents":500000,"currency":"USD"},
    {"transfer_id":"t-002","from_account":"payroll","to_account":"bob","amount_cents":450000,"currency":"USD","fee_cents":200,"fee_account":"fees"}
  ]}'
# 201 {"batch_id":"payroll-2026-10","receipts":[{"transfer_id":"t-001","entries":[...]}, ...],"duplicate":false}
```

- Atomicity is two-phase: every transfer first runs the exact
  production code path on a private deep copy of the ledger (the LG-36
  dry-run twin pattern), in batch order, under the single write lock.
  Any rejection — validation, denylist, ID conflict, frozen,
  overdraft, daily-limit, budget, period, FX — aborts the whole batch
  with zero records. Only when every transfer commits on the twin does
  the live ledger commit them. A twin-accepted transfer is
  live-accepted: there is never a half-committed batch to roll back.
- First-time batch → `201` with the receipt (per-transfer receipts with
  leg detail: principal + fee + FX legs). The server generates
  `batch_id` and per-transfer `transfer_id` values when the client
  omits them.
- Re-post with the same batch `idempotency_key` → `200` with the
  original receipt (`duplicate: true`); nothing is booked again. The
  key lives in its own namespace (`transfer-batches` in
  `GET /idempotency-keys`), expires with the idempotency TTL, and
  survives disaster-recovery snapshots (full and incremental).
- Each transfer's own `idempotency_key` shares the `POST /transfers`
  key namespace: a key already posted resolves to the originally posted
  receipt (returned in the batch receipt, booked nothing); a batch may
  freely mix fresh transfers and replays.
- Invalid batch (empty batch, bad transfer, duplicate transfer IDs in
  the batch, or a duplicated new transfer key) → `400`. A transfer
  through a **frozen** account → `403`; a transfer that would overdraw
  an **overdraft-protected** payer, breach a **daily outflow limit**, hit
  a **closed period**, or miss an **FX rate** → `422`.
- A transfer at or above its payer's review threshold journals with the
  pending-review marker, atomically with the settled ones — approve or
  reject it with the usual review endpoints.
- The batch emits one `post_transfer_batch` audit event; each
  transfer's own audit events, metrics, balance hooks, and outbox
  events fire exactly as `POST /transfers` would emit them.
- Attempts and replays are counted in `ledger_transfer_batch_total`
  and `ledger_transfer_batch_idempotency_hits_total`.

### `POST /transfers`

The payment-domain view of a posting: instead of debit/credit legs, the
caller names the payer (`from_account`) and the payee (`to_account`) and
the ledger books the double-entry pair **atomically** — either both
balance effects land or nothing does. A transfer that fails on either leg
(frozen account, overdraft, validation) records nothing: no journal row,
no chain link, no version bump.

```bash
curl -s -X POST localhost:8080/transfers \
  -H 'Content-Type: application/json' \
  -d '{"transfer_id":"tx-2026-001","from_account":"alice","to_account":"bob","amount_cents":2500,"idempotency_key":"pay-001"}'
# 201 {"transfer_id":"tx-2026-001","entries":[{...}],"duplicate":false}
```

- First-time transfer → `201` with the receipt; the journal entry carries
  the transfer's ID (`entries[0].id == transfer_id`), so transfers are
  directly visible in journal exports and the audit chain.
- Re-post with the same `idempotency_key` → `200` with the originally
  posted receipt (the idempotency namespace is shared with `POST
  /entries`).
- `transfer_id` is optional — the server generates one when omitted.
- Invalid transfer (empty ID/accounts, from == to, amount ≤ 0, transfer ID
  colliding with an existing entry ID, malformed JSON, unknown field) →
  `400`.
- Either leg names a **frozen** account → `403`; the payer is
  **overdraft-protected** and the transfer would take it below zero →
  `422`, as is a transfer that would take the payer's daily outflow above
  its **daily outflow limit**. The payer has a **transfer beneficiary
  allowlist** installed and the payee is not on it → `403` (see
  `PUT /accounts/{id}/allowlist`). All are counted in the shared
  `ledger_frozen_rejections_total` / `ledger_overdraft_rejections_total` /
  `ledger_daily_limit_rejections_total` counters.
- `memo` (optional, ≤ 255 UTF-8 characters) is carried onto the principal
  journal entry (on cross-currency transfers, onto the `<id>/fx`
  source-currency leg); the fee leg carries no memo.
- `external_ref` (optional, ≤ 64 UTF-8 characters) follows the same leg
  as the memo — the principal entry, or the `<id>/fx` leg on
  cross-currency transfers; the fee leg carries none. A reference already
  journaled on another entry rejects the transfer with `400`.

#### Transfer fees

A transfer can carry a **fee leg**: the payer is charged `fee_cents` on
top of the transfer amount, booked to `fee_account` as a second journal
entry (`debit fee_account`, `credit from_account`, id
`<transfer_id>/fee`). The payee always receives the full transfer
amount; the payer's total outflow is amount + fee. Both entries commit
atomically — if the fee leg fails (frozen fee account, overdraft on the
payer's total outflow), the principal entry is not recorded either.

```bash
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"tx-2026-002","from_account":"alice","to_account":"bob","amount_cents":1000,"fee_cents":25,"fee_account":"fees"}'
# 201 {"transfer_id":"tx-2026-002","entries":[{...},{...}],"fee_cents":25,"duplicate":false}
```

A positive `fee_cents` requires `fee_account` (and vice versa); a
negative fee is rejected with `400`.

Without an explicit fee, the server-wide fee policy applies unless
`skip_fee` is set. The policy is an **amount-tiered schedule**: a transfer
of `A` cents falls into the last tier whose minimum does not exceed `A`
and is charged `floor(A * tierRateBps / 10000)` cents to the revenue
account. The receipt discloses the applied tier as `fee_tier_index`
(0-based; `-1` when no policy tier applied — explicit fee, `skip_fee`,
or no policy) and `fee_rate_bps`.

Configure it with `LEDGER_TRANSFER_FEE` in one of two forms:

```bash
# Flat (legacy): "<rateBps>:<revenueAccount>"
LEDGER_TRANSFER_FEE="250:fee-revenue"            # flat 2.5%

# Tiered: "<minCents>:<rateBps>,...@<revenueAccount>"
LEDGER_TRANSFER_FEE="0:0,10000:250,1000000:100@fee-revenue"
#   fee-free dust below $100, 2.5% from $100, 1% from $10k
#   (the cheap top band caps the fee curve on large transfers)
```

Each tier rounds down with overflow-safe integer arithmetic (no
intermediate product can overflow `int64` for any amount at rates up to
10000 bps); a computed fee of zero (a free dust tier, or a dust amount
under a low rate) posts no leg, while the receipt still discloses the
tier that produced it. An explicit fee always wins over the policy. A
malformed value fails the startup fast (`log.Fatal`) instead of
silently mispricing transfers. Total fee cents booked are exposed as
`ledger_transfer_fee_cents_total`.

The default schedule can also be revised at runtime without rebuilding
the ledger: `SetTransferFeeSchedule` installs a new tier table (or
`SetTransferFeePolicy` a flat rate) in place. Only transfers posted
after the call are charged under the new schedule; already-posted fee
legs are never rewritten, and an explicit fee or `skip_fee` still wins
over the new default. Validation is strict, unlike the construction
options: an empty tier list, an empty revenue account, a negative
minimum or rate, a rate above 10000 bps, a first tier not starting at
0, or non-increasing minimums is rejected and the previous schedule is
left exactly as it was (a fee-free policy is a 0 bps tier, not an empty
table). The revision lands one `transfer_fee_schedule_amended` audit
event and rides the `fee_tiers` config line through snapshots.

#### Fee splits

Instead of one `fee_account`, a transfer can divide its fee across
several recipients with `fee_splits` — the payment-fintech revenue-share
shape (platform fee split between the marketplace and payment
partners). Each entry names a recipient and its basis-point share; the
shares must sum to **exactly 10000** bps. The split applies to the
finally resolved fee — an explicit `fee_cents` or the policy's charge —
and each recipient's share is `floor(fee * bps / 10000)` in
overflow-safe integer arithmetic, with the dust remainder landing on the
first recipient so the shares always sum to the fee exactly.

```bash
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"tx-2026-003","from_account":"alice","to_account":"bob","amount_cents":10000,"fee_cents":101,
       "fee_splits":[{"account":"rev-marketplace","bps":7000},{"account":"rev-psp","bps":3000}]}'
# 201 {"transfer_id":"tx-2026-003","entries":[{...},{...},{...}],"fee_cents":101,
#      "fee_splits":[{"account":"rev-marketplace","bps":7000,"fee_cents":71},
#                    {"account":"rev-psp","bps":3000,"fee_cents":30}],"duplicate":false}
```

Each recipient gets its own fee leg (`debit recipient`, `credit
from_account`, id `<transfer_id>/fee/<i>`, memo
`fee-split:<i>/<n>:<account>:<bps>`) booked in the transfer's currency —
the fee stays in the source currency on cross-currency transfers. Every
leg walks the same gates as the single fee leg: the fee total is already
folded into the payer's total-outflow checks (amount + fee), and each
recipient gets the frozen/closed coverage the single fee account always
had. The split commits atomically with the principal — one failing leg
rejects the whole transfer and records nothing.

Rules: `fee_splits` replaces `fee_account` (the two are mutually
exclusive); it needs a fee to divide, so it is incompatible with
`skip_fee`, and a zero resolved fee with `fee_splits` set is rejected
(`400`) instead of silently dropping the recipients. Basis points must
be 1..10000 per recipient and sum to exactly 10000; a zero address or a
non-positive share is rejected. Fee splits are orthogonal to cost
allocations: allocation divides the principal, fee splits divide the
fee. They compose with `POST /transfers` (plain and cross-currency), not
with chunked split transfers.

The receipt discloses the per-recipient breakdown in `fee_splits`, and
idempotent replays return the same breakdown (rebuilt from the journaled
legs, nothing re-booked). The structured audit event for the transfer
carries the breakdown as `fee_splits` (`account`, `bps`, `fee_cents`
per recipient). Operators can query it any time:

```bash
curl -s localhost:8080/transfers/tx-2026-003/fee-split
# 200 {"transfer_id":"tx-2026-003","fee_cents":101,"splits":[...]}
```

A transfer that posted no fee split (no fee leg, or a single fee
account) returns `404` with a hint, like an unknown transfer ID.

#### Posting rules (event-driven derived legs)

Where the opt-in journal rules (`PUT /rules/{id}`) fire on raw `POST` entries, **posting rules**
fire on domain events — `transfer`, `capture`, and `sweep` — and append
derived journal legs that commit atomically with the event. The
payment-fintech automations: a channel fee on a merchant settlement
transfer, a tax withholding on a payout capture, a reserve on a treasury
sweep.

```go
l := ledger.New(ledger.WithPostingRules([]ledger.PostingRule{{
    Name:           "channel-fee",
    EventKind:      ledger.PostingEventTransfer, // "transfer" | "capture" | "sweep"
    AccountPrefix:  "merchant-",                 // payer must start with this (optional)
    MinAmountCents: 10000,                       // event amount must reach this (optional)
    Currency:       "USD",                       // event currency must equal this (optional)
    Legs: []ledger.PostingRuleLeg{{
        AccountTemplate: "channel-fee-revenue", // {payer} / {payee} interpolated from the event
        Side:            "debit",               // "debit": debit template, credit payer
        AmountExpr:      "bps:250",             // "bps:<1..10000>" or "fixed:<cents>"
    }},
}}))
```

Semantics:

- **Event context.** Transfer: payer `from_account`, payee
  `to_account`, amount the transfer amount, trigger the transfer ID.
  Capture: payer the hold account, payee the capture target, amount
  the captured cents, trigger the capture entry ID. Sweep: one
  evaluation per (source, currency) leg — payer the source, payee the
  sweep target, trigger the leg entry ID
  (`<sweep_id>/<source>/<currency>`).
- **Derived legs.** Each leg books its own journal entry: id
  `<trigger_id>/rule:<rule_name>` (`/<i>` appended when the rule
  defines several legs), `batch_id` = the trigger ID, memo
  `rule:<rule_name>`, in the event's currency. Side `debit` debits the
  resolved template account and credits the payer (the charge-on-top
  fee shape); side `credit` does the reverse.
- **Atomicity.** Rule legs are evaluated after every gate — including
  the dual-control review gate, so review-frozen transfers book no
  rule legs — and before the first mutation. A leg that fails any
  gate (frozen/closed/suspended account, overdraft on a protected
  payer, or an ID collision) rejects the whole event: no journal rows,
  no chain links, no version bump. Rule legs are excluded from the
  daily-outflow and monthly-spend accounting (the event's own gates
  already evaluated the principal outflow), and derived legs never
  re-trigger rules — one level deep, no cascades.
- **Receipt & audit.** Receipts (`transfer`, `capture`, `sweep`)
  disclose `rule_legs` (rule name, entry ID, accounts, cents);
  idempotent replays rebuild the same disclosure from the journaled
  `/rule:` IDs and book nothing new. The structured audit events
  carry `posting_rule_legs`. `POST /reconcile` lists the installed
  rules in `posting_rules`.
- **Config.** Rules are deployment config, like the fee policy:
  installed at construction, validated fail-fast (bad kind, unknown
  `{placeholder}`, `bps` outside 1..10000, duplicate names — all
  panic, mirroring the fee schedule), and round-tripped through the
  disaster-recovery snapshot config. With no rules installed the
  ledger posts exactly as before.
- **Runtime revision.** `SetPostingRules(rules)` /
  `SetPostingRulesCtx(ctx, rules)` replaces the whole rule set in
  place (LG-299): every rule is re-validated and the duplicate-name
  gate re-checked, validate-all-then-install, so any illegal or
  duplicate rule rejects the batch and leaves the old set untouched.
  An empty list clears all rules. Revising to a set deep-equal to the
  current one (including order) is a no-op with no audit event. Only
  later transfer/capture/sweep events book legs under the new set;
  already-posted rule legs are immutable journal entries, and
  idempotent replays still rebuild from the `/rule:` IDs. The
  revision is structural — no version bump, no journal entry, no
  outbox event — and lands one `posting_rules_replaced` audit event
  with the previous/current rule names and counts; the `Ctx`
  variant records the operator. The replaced set rides snapshots
  (restored in name order). Dry runs evaluate the live rule set. No
  HTTP endpoint.
- **Metrics.** `ledger_posting_rule_legs_total{rule}` counts committed
  derived legs per rule on `GET /metrics`.

A zero-cent derived leg (dust under a low bps rate) books nothing,
mirroring the fee policy. A rule ID containing `/` is rejected so the
derived-leg IDs stay unambiguous.

#### Large-transfer dual review

Opt-in maker-checker for big money movements (the fintech dual-control
flow). With a review threshold configured, a transfer whose principal
amount reaches the threshold does **not** settle: `POST /transfers`
returns `201` with a receipt carrying `review_status: "pending_review"`,
its legs journaled with the `pending_review` marker — visible in journal
exports, excluded from balances, totals, the ledger version, and the
audit chain — and the payer's funds **frozen atomically** (deducted from
`available_cents` like an authorization hold, and reserved against the
daily outflow budget).

An operator then decides, with their identity recorded in the structured
audit log's hash chain:

```bash
curl -s -X POST localhost:8080/transfers/tx-2026-007/approve \
  -H 'Content-Type: application/json' \
  -d '{"reviewer":"op-alice"}'
# 200 {"transfer_id":"tx-2026-007",...,"review_status":"approved","duplicate":false}

curl -s -X POST localhost:8080/transfers/tx-2026-007/reject \
  -H 'Content-Type: application/json' \
  -d '{"reviewer":"op-carol","reason":"sanctions screen"}'
# 200 {"transfer_id":"tx-2026-007","status":"rejected",...}
```

- `POST /transfers/{id}/approve` settles the review: the marker flips to
  effective and the legs commit exactly like a direct transfer (balances,
  version bumps, chain links — the chain hash covers the marker, so the
  effective form is tamper-evident). Frozen/overdraft/period checks
  re-run against current state; a leg through a now-frozen account
  (`403`), an overdraft-protected payer that can no longer cover the
  outflow (`422`), or legs dated in a now-closed period (`422`) leave the
  review pending for a later retry. Approval is **idempotent**:
  re-approving returns `200` with the original receipt
  (`duplicate: true`) and settles nothing twice.
- `POST /transfers/{id}/reject` drops the review without settling: the
  freeze is released back to `available_cents`. Idempotent; rejecting an
  approved review returns `409`.
- The review queue itself is listable (`GET /transfers/reviews`, every
  review sorted by transfer ID in a `{"transfer_reviews": [...]}`
  envelope — empty is `[]`, never null — with
  `?status=pending_review|approved|rejected|expired` narrowing to one
  lifecycle queue; an unknown status is `400` naming the enum, and the
  read never sweeps, so a pending review past its `expires_at` reads
  `expired` — expiry is lazy — while the stored record stays pending
  until the expire sweep marks it). One review is also readable on
  its own (`GET /transfers/reviews/{id}`, the full record in the same
  shape as a list row — frozen legs, threshold, decision provenance —
  with the same lazy-expiry read; an unknown transfer ID is `404` and
  a blank ID is `400`), so checking a single decision never means
  pulling the whole queue.
- Replaying the transfer's `idempotency_key` while the review is pending
  returns the review receipt (`duplicate: true`, `review_status:
  "pending_review"`) instead of freezing twice.
- Reviews can carry an opt-in expiry (`LEDGER_REVIEW_EXPIRY`, e.g.
  `"24h"`): `POST /transfers/reviews/expire` — or the background worker
  (`LEDGER_REVIEW_SWEEP_INTERVAL`) — auto-rejects lapsed reviews so
  frozen funds can never strand in dual-control limbo. The lifetime can
  be revised at runtime with `SetReviewExpiry` (a non-positive lifetime
  disables auto-expiry): the new lifetime governs every review created
  after the call, while already-pending reviews keep the `ExpiresAt`
  stamped at their creation; the revision lands one
  `review_expiry_amended` audit event and rides the `review_expiry`
  config line through snapshots. The sweeper's scan interval is a
  separate knob from a review's `ExpiresAt`: it is revisable at runtime
  without restarting the server via `ReviewSweeper.SetInterval(d)` (and
  the `SetIntervalCtx` variant for operator attribution) — the same
  goroutine keeps ticking, reviews and counters untouched, and the new
  interval governs from the next tick (a tick already in flight runs to
  completion). A non-positive interval is rejected with
  `ErrInvalidReviewSweepInterval` and the live interval untouched; a
  revision identical to the live interval is a no-op with no audit. Each
  revision is audited as `review_sweep_interval_retuned`
  (previous/current sweep interval in milliseconds). The interval only
  decides how often the review table is scanned — each review's
  `ExpiresAt` still decides when it lapses — and a revision is not
  carried by snapshots: a restart restores the env value.
- **Stalled-review escalation (LG-232):** an opt-in policy
  (`SetPendingReviewEscalationConfig`, enabled plus a threshold age)
  pages reviews that sit pending past the threshold: the sweep emits
  one `pending_review_escalated` audit event per stalled review and
  bumps the escalation counter, and nothing else — no approval, no
  rejection, no movement of the frozen amount or the hold, no version
  bump. Escalation is edge-triggered (a review pages once; the
  `escalated_at` stamp on the review record remembers it) and clears on
  decision: approve, reject, and expiry all reset the stamp, so a
  decided review carries no stale escalation state. The stamp rides the
  review record through disaster-recovery snapshots, so a restored
  ledger never re-pages an already-escalated review; the counter is
  operational state and does not round-trip.
- `Reconcile` lists every pending review (`pending_reviews`: frozen legs,
  reserved outflow, expiry — plus each review's named approve/reject votes
  under a quorum policy) and every per-account threshold
  (`review_thresholds`), and discloses the active quorum policy
  (`review_quorum`); reviews survive disaster-recovery snapshots with
  their statuses and votes, and `GET /metrics` exposes
  `ledger_review_pending_total` / `ledger_review_approved_total` /
  `ledger_review_rejected_total` plus
  `ledger_review_quorum_votes_total{approver,vote,outcome}`.
- **Batch approve:** `POST /transfers/reviews/approve` approves many
  reviews in one operator call (`{"reviewer": "op-alice", "review_ids":
  ["t1", "t2"]}`) — every review runs through the same approve path as
  the single-review endpoint, with full per-item failure isolation
  (unknown IDs, non-pending reviews, frozen accounts, overdraft,
  closed periods fail only their own item) and per-item idempotency.
  The response carries each item's outcome (`settled` / `duplicate` /
  `vote_recorded` / `failed` with the reason) in input order; every
  batch also emits one sealed-audit envelope event
  (`transfer_reviews_batch_approved`) listing all item outcomes.
  `GET /metrics` exposes `ledger_review_batch_requests_total`;
  settled items additionally count in
  `ledger_review_approved_total`, recorded quorum/chain votes in
  `ledger_review_quorum_votes_total`.
- Configure with `LEDGER_REVIEW_THRESHOLD` (global, cents, e.g. `"100000"`
  for $1,000.00) and/or `LEDGER_REVIEW_THRESHOLDS`
  (`"<account>:<cents>,..."`, e.g. `"treasury:1000000,ops:500000"` — a
  per-account threshold wins over the global one for that account's
  outbound transfers). Unset means no review; invalid values fail startup
  fast.
- **N-of-M quorum (four-eyes, hardened):** `SetReviewQuorumPolicy` installs
  an opt-in approver set (M named approvers) plus an approval threshold N
  — a single stolen operator credential can no longer move money alone.
  The same `approve`/`reject` endpoints become named-vote entry points:
  an approve call records one vote (returning `200` with
  `review_status: "pending_review"` and the live `quorum_tally`) until N
  distinct approvers have voted, and the Nth vote settles through the
  normal approval path. A reject vote is decisive at once when the policy
  is `RejectDecisive`; otherwise it is recorded as dissent and the review
  stays pending (approval or expiry still terminates it). Only policy
  members may vote (`403` otherwise); re-voting the same way is idempotent
  and voting the opposite way returns `400`. Every vote — with the
  approver identity, the tally, and the outcome
  (`recorded`/`settled`/`decisive`/`duplicate`) — lands in the structured
  audit chain and on
  `ledger_review_quorum_votes_total{approver,vote,outcome}`. The policy is
  structural config (no version bump) and round-trips through
  disaster-recovery snapshots.
- **Sequential approval chain (tiered maker → checker → controller):**
  `SetApprovalChain` installs an opt-in ordered list of stages, each
  stage its own approver set (M) and threshold (N). The review advances
  stage by stage — the same `approve`/`reject` endpoints become
  per-stage vote entry points: an approve vote that reaches the stage
  threshold advances the review (`200`, `review_status:
  "pending_review"`, the live `chain_tally` with outcome `advanced`),
  and the last stage's threshold settles through the normal approval
  path. A **reject vote is decisive at every stage**: it closes the
  review immediately through the normal rejection path (the recorded
  vote stays on the review). Only current-stage members may vote
  (`403`); re-voting the same way is idempotent, voting the opposite
  way returns `400`. Every vote lands in the structured audit chain
  with its stage number (`transfer_review_chain_vote`), and each
  review's stage plus per-stage votes ride the review record, the
  `Reconcile` report (`approval_chain`), and disaster-recovery
  snapshots. Stages may carry an opt-in `Timeout`: a stage that waits
  longer auto-rejects the review (lazy by predicate, swept by the same
  expiry worker), so funds can never strand on a silent approver.
  While a chain is configured it supersedes the flat N-of-M policy.
- **Per-transfer staged approval (tiered roles, one transfer at a time):**
  `SetApprovalStages` attaches an opt-in ordered role chain to one pending
  review — unlike the global chain, which decides every review alike, stages
  decide a single high-value transfer on its own terms. Each stage is signed
  by exactly one approver, in order: a stage approval advances the review
  (`transfer_review_staged_stage_advanced` in the audit chain), and only the
  last stage's approval settles through the normal approval path, so a review
  with unfinished stages can never settle — the flat `approve`/`reject`
  endpoints become stage votes while stages are installed. A reject at any
  stage closes the review at once. The approver of a stage must differ from
  the previous stage's approver, so tiered approval cannot collapse into one
  operator signing every rung. Every stage vote lands in the structured audit
  chain with its stage number and role, and the decided approvers ride the
  review record, the `Reconcile` report, and disaster-recovery snapshots.
  Stages install only on a fresh pending review — one already carrying chain
  progress or quorum votes belongs to that scheme — and role membership
  itself is enforced by the calling operator system (the ledger holds no
  identity-to-role registry); what the ledger guarantees is order, one
  signature per stage, no adjacent self-approval, and no early settlement.
  `SetStageTimeouts` adds an opt-in lifetime per stage, in stage order
  (one-shot, zero means that stage never times out): each stage's clock
  runs from its own start — the install instant for the current stage,
  the advance instant for later stages — and a stage that waits longer
  auto-rejects the review fail-closed (`transfer_review_staged_stage_timeout`
  in the audit chain, with the stage, role, and timeout), never advancing
  to the next stage. Timeout evaluation is lazy by predicate plus the
  `ExpireReviews` sweep, like the global chain timeout, but scoped to
  this one transfer; the timeouts ride the review record, the
  `Reconcile` pending-review list, and disaster-recovery snapshots.
  `SetStagedReviewDeadline` adds an orthogonal opt-in overall deadline
  for the whole staged review: a pending staged review past the deadline
  is auto-rejected fail-closed on whatever stage it sits on
  (`transfer_review_staged_deadline_expired` in the audit chain), never
  silently approved or advanced — the deadline must not be earlier than
  the install instant, and it rides the review record and
  disaster-recovery snapshots like the timeouts.
  `ReplaceFutureStageRoles` revises only the not-yet-started stages of
  an installed chain (the caller supplies exactly the future stages, in
  order): the current and decided stages, their recorded approvers, the
  stage count, the per-stage timeouts, and the overall deadline are all
  untouched, and the revision lands one
  `staged_future_roles_replaced` audit event — a renamed team can be
  fixed on a future rung without killing the review and starting over.
  `AmendFutureStageTimeouts` is the timeout counterpart: it revises only
  the not-yet-started stages' lifetimes of a review that already carries
  installed stage timeouts (the caller supplies exactly the future
  lifetimes, in order, each zero or positive, zero meaning that stage
  never times out): the current and decided stages' timeouts, the
  current stage's start instant, the stage count, the decided approvers,
  and the overall deadline are all untouched, and the revision lands one
  `staged_future_timeouts_amended` audit event — a future rung can be
  given more (or less) time without restarting the review or moving the
  clock of the stage already running.
- **Approver vote delegation (vote by proxy):** `DelegateVote` grants a
  delegatee the right to cast votes in the granter's place — on the
  flat review path, the quorum path, or the chain path (`scope:
  "review" | "quorum" | "chain"`), optionally narrowed to one review
  and/or bounded by an expiry (`RevokeDelegation` ends it early). A
  delegated vote counts exactly as the principal's own (the
  one-vote-per-approver rule applies to the principal), but the audit
  trail attributes both hands: the standard decision events carry
  `delegate` + `principal`, and a dedicated `vote_by_delegate` event
  records the delegation exercise. Delegation chains are allowed but
  cycles are rejected at grant time (`A→B→A` fails) so the "whose vote
  was it" question always has an answer. Delegations are structural
  config (no version bump) and round-trip through disaster-recovery
  snapshots — including the ever-granted counter behind
  `ledger_review_delegations_total` — with `delegation_granted` /
  `delegation_revoked` in the audit chain. The fintech use case: an
  approver on leave delegates their four-eyes vote to a colleague
  instead of the payment stalling in dual-control limbo.
- **N-of-M Ed25519 multi-signature approval (cryptographic quorum):**
  `RegisterMultisigApprover` binds an approver ID to an Ed25519 public
  key and `SetMultisigPolicy` installs a per-operation-type (`transfer`
  / `payout` / `reversal`) N-of-M policy. `RevokeMultisigApprover`
  removes an approver's key — refused for an unknown ID and for an
  approver still named by any live policy (remove them from the policy
  first, so revocation never silently rewrites a threshold); past votes
  stay on their operations and a pending op's vote count is unchanged,
  and re-registering the same ID under a new key restores it.
  `SubmitMultisigOperation`
  parks a large operation in the `pending_multisig` queue and freezes
  its funds with a hold (available drops, journal untouched); approvers
  vote with `VoteMultisig`, each vote an Ed25519 signature over the
  operation's canonical bytes (domain-separated, binding op ID, amount,
  payee, expiry, and vote direction — a signature cannot be transplanted
  to another operation or replayed for the opposite vote). N distinct
  approve signatures execute the operation through the standard write
  paths (`PostTransfer` / `CreatePayout` / `ReverseEntry`) under an
  op-derived idempotency key, so retries never double-book; one reject
  signature rejects the op at once and releases the freeze. Expired ops
  are swept by `ExpireMultisigOperations` (lazy on votes too). Every
  submission, vote, approval, rejection, expiry, and execution lands in
  the structured audit chain, and `GET /metrics` exposes
  `ledger_multisig_submitted_total` / `ledger_multisig_approved_total` /
  `ledger_multisig_rejected_total` / `ledger_multisig_expired_total`.
  `GET /multisig-operations/{id}` reads one operation back — amount,
  payload, votes cast, expiry, and status from `pending` through
  `executed` / `execute_failed` — with the transfer's
  `travel_rule_originator_id` / `expected_payee_name` and the
  payout's `idempotency_key` redacted on a deep copy (the payout
  destination stays visible for approver verification); submission,
  voting, and expiry sweeps stay on the Go API.
  Complements the named-vote quorum above: quorum trusts the
  caller-supplied approver identity, multisig verifies the key.

### Scheduled transfers (`POST /transfer-schedules`)

Recurring transfer plans — payroll, rent, loan servicing. `POST
/transfer-schedules` registers a plan (`schedule_id`, legs, amount,
currency, optional fee/FX fields like a transfer, `interval` as a Go
duration string such as `"24h"`, `next_run_at` RFC3339, optional
`ends_at`); the background sweeper (`LEDGER_SCHEDULE_SWEEP_INTERVAL`,
e.g. `"1m"`) fires every due plan via `Ledger.SweepDue`. Each run posts
through the full `PostTransfer` validation chain (frozen, overdraft,
daily-limit, period, fee policy) under the idempotency key
`"<schedule_id>/run/<seq>"`, so a crash between the commit and the
schedule-state advance replays instead of double-booking. A failed run
is recorded (run history + `schedule_run_failed` audit event) and keeps
its `NextRunAt` so the next sweep retries the same run — one plan's
rejection never blocks the others, and missed runs are skipped (counted
as `skipped_runs`) rather than caught up. Plans support
pause/resume/cancel (`POST /transfer-schedules/{id}/pause|resume|cancel`;
cancelled/completed are terminal), a plan inventory (`GET
/transfer-schedules`, every plan sorted by ID in a
`{"transfer_schedules": [...]}` envelope — empty is `[]`, never null —
with `?status=active|paused|cancelled|completed` narrowing to one
lifecycle queue; an unknown status is 400 naming the enum, and the
read never sweeps, so an active plan past its `ends_at` still reads
active until a sweep completes it), run history (`GET
/transfer-schedules/{id}/runs`, newest first, `?limit=` caps the rows
and `?status=fired|failed` narrows to one run outcome — the failed
queue an operator works when a recurring payment keeps rejecting, with
the status predicate applied before the limit cap so newer successes
can never hide older failures; an unknown status is 400, validated
before the schedule lookup), and the
`Reconcile` report counts active plans (`active_transfer_schedules`).
Fired runs increment `ledger_scheduled_transfers_total`. Schedules are
structural state: they survive disaster-recovery snapshots (run history
does not). Run history is bounded to the newest 100 runs per plan by
default, revisable live in place via
`ledger.SetScheduleRunHistoryDepth` (audited as
`schedule_runs_retuned`): tightening trims every plan's stored
history immediately, widening only affects later runs, and a restart
restores the 100-run default. The sweeper interval only sets the scan cadence — how often
the schedule table is checked — while each plan's own `interval` sets
how often that plan fires; the two are independent, and revising one
never moves the other. An operator can retune the live sweeper interval
in place via `ScheduleSweeper.SetInterval` (no restart): a sweep already
in progress runs to completion and the new interval governs from the
next tick, a non-positive interval is rejected with the live value
untouched (a runtime revision never silently disables the worker), a
same-value revision is a no-op, and every real revision lands one
`schedule_sweep_interval_retuned` audit event (`previous`/`current`
sweep interval in milliseconds; the `Ctx` variant attributes the
operator). A sweeper that was never started (env unset or invalid) has
no handle to revise, and a revision does not survive a restart — the env
value governs the next start.

With `"business_day_cadence": true` on the create request, the plan
advances T+N business days after each firing (N = the interval in whole
days; a sub-day interval advances one business day) instead of a fixed
duration — payroll and settlement runs never land on a holiday. Missed
nominals are still skipped (counted as `skipped_runs`), and the flag
survives snapshots.

**Per-run amount amendment (LG-253):**
`AmendTransferScheduleAmount` revises a live plan's per-run amount in
place. Only active or paused plans may be amended (cancelled or
completed plans fail closed with `ErrScheduleBadTransition`); the new
amount must be positive, reusing the creation gate
(`ErrScheduleNonPositiveAmount`), and a rejected revision leaves the
original amount untouched. Only the amount changes — legs, currency,
fee, interval, next run time, end time, run sequence, and run history
are untouched, and already-fired runs are never rewritten: the sweep
snapshot is taken at fire time, so the new amount governs the next
successful firing, and a failed run's retry reads the amended amount
(the failed run posted nothing, so the retry books exactly once under
the same `"<schedule_id>/run/<seq>"` key). Amending to the current
amount is a no-op that emits no audit event; a real revision is
audited as `transfer_schedule_amount_amended` (previous and new
amounts, currency, run sequence) and rides the schedule row through
snapshots.

**Interval amendment (LG-254):**
`AmendTransferScheduleInterval` revises a live plan's cadence in
place, orthogonal to the amount amendment (LG-253): each touches only
its own field. Only active or paused plans may be amended (cancelled
or completed plans fail closed with `ErrScheduleBadTransition`); the
new interval must be positive, reusing the creation gate
(`ErrScheduleBadInterval`), and a rejected revision leaves the
original interval untouched. Only the interval changes — legs, amount,
currency, fee, next run time, end time, run sequence, and run history
are untouched. `NextRunAt` is not recomputed, so the next release
moment does not move: the new interval takes effect on the advancement
after that next release (the sweep snapshot is taken at fire time, so
no firing-path change is needed), and a business-day cadence plan's
day conversion reads the new interval at fire time (T+N business days
where N is the new interval in whole days). `EndsAt` completion is
still judged on the advanced `NextRunAt`, so a plan whose post-firing
advance (under the new interval) lands past `EndsAt` completes.
Amending to the current interval is a no-op that emits no audit event;
a real revision is audited as `transfer_schedule_interval_amended`
(previous and new intervals, currency, run sequence) and rides the
schedule row through snapshots.

**End-time amendment (LG-255):**
`AmendTransferScheduleEndsAt` revises a live plan's cutoff in
place, orthogonal to the amount amendment (LG-253) and the interval
amendment (LG-254): each touches only its own field. Only active or
paused plans may be amended (cancelled or completed plans fail
closed with `ErrScheduleBadTransition`); a zero end time is legal
and removes the cutoff, turning the plan open-ended, while a non-zero
end time must be after the plan's live `NextRunAt`, reusing the
creation gate (`ErrScheduleBadEndsAt`) — live, not creation-time:
`NextRunAt` advances on every firing, so the gate is judged against
the `NextRunAt` at amendment time, and a rejected revision leaves
the original end time untouched. Only the end time changes — legs,
amount, currency, fee, interval, next run time, run sequence, and
run history are untouched, and `NextRunAt` is not recomputed.
Completion is still judged on the advanced `NextRunAt` with no
firing-path change (the sweep reads the live end time at fire time),
so a plan whose post-firing advance lands past the amended end time
completes, and a plan whose cutoff was cleared never completes on
end time again. Amending to the current end time is a no-op that
emits no audit event; a real revision is audited as
`transfer_schedule_ends_at_amended` (previous and new end times as
RFC3339 strings, currency, run sequence) and rides the schedule row
through snapshots, with a cleared end time round-tripping as zero.

**Fee amendment (LG-256):**
`AmendTransferScheduleFee` revises a live plan's per-run fee in
place, orthogonal to the amount amendment (LG-253), the interval
amendment (LG-254), and the end-time amendment (LG-255): each
touches only its own field. Only active or paused plans may be
amended (cancelled or completed plans fail closed with
`ErrScheduleBadTransition`); the new fee reuses the creation gate
(`ErrScheduleBadFee`): it must be non-negative, and a positive fee
requires an existing fee account — the fee account itself is never
changed by this amendment, so a positive fee on a plan with no fee
account is rejected and the original fee is left untouched, while
amending to zero is always legal and keeps the fee account for a
later positive revision. Only the fee changes — legs, amount,
currency, fee account, `SkipFee` flag, interval, next run time, end
time, run sequence, and run history are untouched, and
already-fired runs are never rewritten: the sweep snapshot is taken
at fire time, so the new fee governs the next successful firing,
and a failed run's retry reads the amended fee (the failed run
posted nothing, so the retry books exactly once under the same
`"<schedule_id>/run/<seq>"` key). Amending to the current fee is a
no-op that emits no audit event; a real revision is audited as
`transfer_schedule_fee_amended` (previous and new fees, fee
account, currency, run sequence) and rides the schedule row through
snapshots, with a fee cleared to zero round-tripping as zero.

**Fee-account amendment (LG-257):**
`AmendTransferScheduleFeeAccount` revises a live plan's fee
account in place, orthogonal to the fee amendment (LG-256): that
changes the fee amount, this changes where the fee books — each
touches only its own field. Only active or paused plans may be
amended (cancelled or completed plans fail closed with
`ErrScheduleBadTransition`); the new account reuses the creation
gate (`ErrScheduleBadFee`): when the plan's current fee is
positive, the new account must be non-empty — clearing it would
strand a positive fee with nowhere to book — so a clearing attempt
is rejected and the original account is left untouched, while
when the fee is zero an empty value is legal and clears the
account back to ledger-fee policy, and a later amendment can
restore an account before any positive fee is set again. Only the
fee account changes — legs, amount, currency, fee amount,
`SkipFee` flag, interval, next run time, end time, run sequence,
and run history are untouched, and already-fired runs are never
rewritten: the sweep snapshot is taken at fire time, so the new
account governs the next successful firing, and a failed run's
retry reads the amended account (the failed run posted nothing, so
the retry books exactly once, to the new account, under the same
`"<schedule_id>/run/<seq>"` key). Amending to the current account
is a no-op that emits no audit event, checked before the fee gate
so restating the current account never errors; a real revision is
audited as `transfer_schedule_fee_account_amended` (previous and
new fee accounts, fee amount, currency, run sequence) and rides
the schedule row through snapshots, with an account cleared to
empty round-tripping as empty.

**Skip-fee amendment (LG-258):**
`AmendTransferScheduleSkipFee` revises a live plan's skip-fee
switch in place, orthogonal to the fee amendment (LG-256) and the
fee-account amendment (LG-257): those change what fee books and
where it books, this changes whether any fee books at all — each
touches only its own field. Only active or paused plans may be
amended (cancelled or completed plans fail closed with
`ErrScheduleBadTransition`); a boolean is always legal, so there
is no new validation gate — switching on is legal on a plan with
a positive fee, a zero fee, or no fee account, and switching off
restores exactly the fee behaviour the plan had before, since the
fee amount and fee account are never changed by this amendment.
Only the switch changes — legs, amount, currency, fee amount, fee
account, interval, next run time, end time, run sequence, and run
history are untouched, and already-fired runs are never
rewritten: the sweep snapshot is taken at fire time, so the new
switch governs the next successful firing — while it is on, a
firing books no policy fee leg (`SkipFee` suppresses the ledger's
default fee policy only; an explicit `FeeCents` still applies
exactly as for a one-off transfer, so the switch on an
explicit-fee plan does not silently drop that fee) and the fee
account is untouched by the switch itself — and a failed run's
retry reads the amended switch (the failed run posted nothing, so
the retry books exactly once, with or without a policy fee leg as
the amended switch dictates, under the same
`"<schedule_id>/run/<seq>"` key). Amending to the current switch
value is a no-op that emits no audit event; a real revision is
audited as `transfer_schedule_skip_fee_amended` (previous and new
switch values, fee amount, fee account, currency, run sequence)
and rides the schedule row through snapshots, with a switch
flipped back off round-tripping as false.

**Memo amendment (LG-259):**
`AmendTransferScheduleMemo` revises a live plan's memo in place,
orthogonal to the amount (LG-253), interval (LG-254), end-time
(LG-255), fee (LG-256), fee-account (LG-257), and skip-fee (LG-258)
amendments — each touches only its own field, and rewording the
memo never moves a leg, an amount, a fee, or a date. Only active or
paused plans may be amended (cancelled or completed plans fail
closed with `ErrScheduleBadTransition`); the new memo reuses the
creation length gate, so a memo over 255 UTF-8 characters fails
with `ErrMemoTooLong` and the live memo is untouched. An empty
string is legal and clears the memo, and the no-op judgement is by
equality, not by emptiness — amending to the memo the plan already
carries (including `""` on a memo-less plan) is a no-op that emits
no audit event. Only Memo changes — legs, amount, currency, fee
amount, fee account, skip-fee switch, interval, next run time, end
time, run sequence, and run history are untouched, and already-fired
runs are never rewritten: the sweep snapshot is taken at fire time,
so the new memo governs the next successful firing (the fired
transfer's principal entry carries it) and a failed run's retry
reads the amended memo (the failed run posted nothing, so the retry
books exactly once, with the amended memo, under the same
`"<schedule_id>/run/<seq>"` key). A real revision is audited as
`transfer_schedule_memo_amended` (previous and new memos, currency,
run sequence) and rides the schedule row through snapshots, with a
memo cleared back to `""` round-tripping as empty. (Payments
fintech: recurring-transfer governance.)

**Business-day cadence amendment (LG-260):**
`AmendTransferScheduleBusinessDayCadence` revises a live plan's
advance rhythm in place, orthogonal to the interval amendment
(LG-254): that changes how far apart runs are, this changes
whether the gap counts calendar days or business days — each
touches only its own field, and flipping the rhythm never moves
a date by itself. Only active or paused plans may be amended
(cancelled or completed plans fail closed with
`ErrScheduleBadTransition`); a boolean is always legal, so there
is no new validation gate — switching on is legal on any plan,
and switching off restores exactly the fixed-duration advance
the plan had before, since the interval itself is never changed
by this amendment. Only the rhythm changes — legs, amount,
currency, fee amount, fee account, skip-fee switch, memo,
interval, next run time, end time, run sequence, and run history
are untouched, and already-fired runs are never rewritten: there
is no recomputation at amend time, so `NextRunAt` keeps its
nominal value and the new rhythm only decides how the next
firing advances it (a Friday run's next run lands on Monday
instead of Saturday once switched on, and back to a fixed
duration once switched off) — the sweep snapshot is taken at
fire time, so the new rhythm governs the next successful firing,
and a failed run's retry reads the amended rhythm (the failed
run posted nothing and advanced nothing, so the retry books
exactly once and advances under the amended rhythm, under the
same `"<schedule_id>/run/<seq>"` key). A paused plan's revision
waits with the plan and governs the first run after resume.
Amending to the current rhythm value is a no-op that emits no
audit event; a real revision is audited as
`transfer_schedule_business_day_cadence_amended` (previous and
new rhythm values, interval, currency, run sequence) and rides
the schedule row through snapshots, with a rhythm flipped back
off round-tripping as false. (Payments fintech:
recurring-transfer governance.)

**FX-pair amendment (LG-261):**
`AmendTransferScheduleFxPair` revises a live plan's FX settlement
pair in place, orthogonal to the amount (LG-253), interval
(LG-254), end-time (LG-255), fee (LG-256), fee-account (LG-257),
skip-fee (LG-258), memo (LG-259), and business-day cadence
(LG-260) amendments — each touches only its own fields, and
moving the settlement pair never moves a leg, an amount, a fee,
or a date. Only active or paused plans may be amended
(cancelled or completed plans fail closed with
`ErrScheduleBadTransition`); the pair is revised atomically:
(empty target, empty account) clears back to same-currency
settlement, (non-empty target, any account) sets the pair, with
an empty account falling back to the ledger-level FX account at
fire time exactly as `PostTransfer` treats an empty
`Transfer.FXAccount`, and (empty target, non-empty account) is
an orphan settlement account that fails closed with
`ErrScheduleBadFXPair` and leaves the original pair untouched.
The new target currency reuses the creation gate, so a malformed
code fails with `ErrInvalidCurrency` and a target equal to the
schedule's own currency fails with `ErrCrossCurrencyTransfer`,
and an explicit settlement account equal to From or To fails
with `ErrInvalidFXAccount` under `PostTransfer`'s own rule —
every rejection leaves the original pair untouched. Only
ToCurrency and FXAccount change — legs, amount, currency, fee
amount, fee account, skip-fee switch, memo, interval, next run
time, end time, run sequence, and run history are untouched, and
already-fired runs are never rewritten: the sweep snapshot is
taken at fire time, so the new pair governs the next successful
firing and a failed run's retry reads the amended pair (the
failed run posted nothing, so the retry books exactly once, at
the amended pair, under the same `"<schedule_id>/run/<seq>"`
key). Amending to the current pair (compared after normalizing
the new target currency) is a no-op that emits no audit event;
a real revision is audited as
`transfer_schedule_fx_pair_amended` (previous and new target
currencies and settlement accounts, currency, run sequence)
and rides the schedule row through snapshots, with a pair
cleared back to empty round-tripping as empty. (Payments
fintech: recurring-transfer governance.)

**Next-run-time amendment (LG-262):**
`AmendTransferScheduleNextRunAt` revises a live plan's next
release moment in place, orthogonal to the amount (LG-253),
interval (LG-254), end-time (LG-255), fee (LG-256), fee-account
(LG-257), skip-fee (LG-258), memo (LG-259), business-day cadence
(LG-260), and FX-pair (LG-261) amendments — each touches only its
own field, and moving the next release never moves a leg, an
amount, a fee, a pair, or a date bound. Only active or paused
plans may be amended (cancelled or completed plans fail closed
with `ErrScheduleBadTransition`); the new time reuses the creation
gates, judged against the live counterpart — the symmetric mirror
of the end-time amendment: a zero value fails with
`ErrScheduleBadNextRunAt`, and a new time later than the plan's
live end time (when one is set) fails with `ErrScheduleBadEndsAt`,
since a next run past the cutoff could never fire. Only NextRunAt
changes — no recomputation, no immediate firing, no immediate
completion: completion is still judged on the NextRunAt advanced
after a firing, against the live end time. The sweep reads the
live NextRunAt, so a moved-up time fires on the next sweep with
missed nominal runs counted as skipped (never backfilled), a
moved-out time simply delays the next firing, and a paused plan's
revision waits for resume. Amending to the current next run time
is a no-op that emits no audit event; a real revision is audited
as `transfer_schedule_next_run_at_amended` (previous and new next
run times, currency, run sequence) and rides the schedule row
through snapshots. (Payments fintech: recurring-transfer
governance.)

**Currency amendment (LG-263):**
`AmendTransferScheduleCurrency` revises a live plan's base
currency in place, orthogonal to the amount (LG-253), interval
(LG-254), end-time (LG-255), fee (LG-256), fee-account (LG-257),
skip-fee (LG-258), memo (LG-259), business-day cadence (LG-260),
FX-pair (LG-261), and next-run-time (LG-262) amendments — each
touches only its own field, and moving the booking currency never
moves a leg, an amount, a fee, a pair, or a date. Only active or
paused plans may be amended (cancelled or completed plans fail
closed with `ErrScheduleBadTransition`); the new currency reuses
the creation gate, so an empty code normalizes to the default
currency exactly as at creation and a malformed code fails with
`ErrInvalidCurrency`, and a new currency equal to the plan's live
FX settlement target (when one is set) fails with
`ErrCrossCurrencyTransfer` — the symmetric mirror of the FX-pair
amendment's gate, judged against the live counterpart, so a plan
with no pair amends freely. Only Currency changes — the per-run
fee amount rides along as a bare number of cents, charged in the
new currency from the next run, like the principal. The sweep
snapshot is taken at fire time, so the new currency governs the
next successful firing and a failed run's retry reads the amended
currency (the failed run posted nothing, so the retry books
exactly once, in the amended currency, under the same
`"<schedule_id>/run/<seq>"` key). Amending to the current
currency (compared after normalizing the new code) is a no-op
that emits no audit event; a real revision is audited as
`transfer_schedule_currency_amended` (previous and new
currencies, live settlement target, run sequence) and rides the
schedule row through snapshots. (Payments fintech:
recurring-transfer governance.)

**Parties amendment (LG-364):**
`AmendTransferSchedulePayer` / `AmendTransferSchedulePayee`
revise a live plan's payer or payee in place, completing the
single-field amendment family (LG-253..263 cover amount,
interval, end time, fee, fee account, skip-fee, memo,
business-day cadence, FX pair, next run time, and currency — the
legs were the last mutable field with no revision entry). Only
active or paused plans with zero fired runs may be amended
(cancelled or completed plans, and plans with a fired run, fail
closed with `ErrScheduleBadTransition` — a fired run's journaled
legs must not be split from the plan's future legs); the new
party reuses the creation gate, so an empty party fails with
`ErrScheduleEmptyAccount` and a party equal to the live other leg
fails with `ErrScheduleSameAccount` (including the cross-leg
cases: new payer equal to the current payee, new payee equal to
the current payer). Only the amended leg moves — amount,
currency, fee fields, interval, next run time, end time, run
sequence, and status are untouched — and the sweep snapshot is
taken at fire time, so the new legs govern the next successful
firing and a failed run's retry reads the amended legs (the failed
run posted nothing, so the retry books exactly once, against the
new accounts, under the same `"<schedule_id>/run/<seq>"` key).
Amending to the current party is a no-op that emits no audit
event; a real revision is audited as
`transfer_schedule_payer_amended` /
`transfer_schedule_payee_amended` (previous and new party,
currency, run sequence — always zero) and rides the schedule row
through snapshots. (Payments fintech: recurring-transfer
governance.)

A plan can be rehearsed before the sweeper touches it: `GET
/transfer-schedules/{id}/preview?horizon=<duration>` (e.g. `?horizon=72h`;
default `24h`, max `8760h` by default, revisable live in place via
`ledger.SetSchedulePreviewMaxHorizon` (audited as
`schedule_preview_horizon_retuned`)) lists the nominal firing times inside the
horizon — same recurrence arithmetic the sweeper uses (fixed `interval`
cadence from `next_run_at`, `ends_at` truncation, no backfill of missed
runs; paused/cancelled/completed plans preview zero firings) — and
dry-runs each firing's transfer on a private copy of the ledger through
the full `PostTransfer` admission chain (frozen, overdraft, daily-limit,
budget, period). Each firing reports `admitted`, a stable failure
`code` (e.g. `account_frozen`, `overdraft_not_allowed`,
`daily_limit_exceeded`) with the exact rejection `reason`, and the
simulated per-leg balance movement plus budget impact when admitted;
firings are evaluated in nominal order so an admitted run's movement is
visible to the later ones. The preview is strictly read-only: no journal
writes, no version bump, no audit events, no idempotency keys consumed,
and the schedule's `next_run_at`/`run_seq`/status are never mutated —
the sweeper never sees a preview run. The per-preview firing count is
bounded to 10000 by default, revisable live in place via
`ledger.SetSchedulePreviewMaxFirings` (audited as
`schedule_preview_firings_retuned`): tightening or loosening takes
effect on the next preview, and a restart restores the 10000 default.
The horizon cap is likewise live: `8760h` by default, revisable in
place via `ledger.SetSchedulePreviewMaxHorizon` (audited as
`schedule_preview_horizon_retuned`), and a restart restores the
`8760h` default.

### Scheduled reports (`Ledger.CreateReportSchedule`)

Recurring report subscriptions — compliance packs, client statements,
treasury snapshots. `Ledger.CreateReportSchedule` registers a
subscription (`id`, `kind: "reconcile"|"statement"`, kind-specific
`params`, `interval` as a Go duration string such as `"24h"`,
`next_run_at` RFC3339, optional `ends_at`, and a delivery `sink`); the
background sweeper (`LEDGER_REPORT_SWEEP_INTERVAL`, e.g. `"1h"`) fires
every due subscription via `Ledger.SweepReportsDue` (also callable
directly). The sweeper interval only sets the scan cadence — how often
the subscription table is checked — while each subscription's own
`interval` sets how often that subscription fires; the two are
independent, and revising one never moves the other. An operator can
retune the live sweeper interval in place via
`ReportSweeper.SetInterval` (no restart): a sweep already in progress
runs to completion and the new interval governs from the next tick, a
non-positive interval is rejected with the live value untouched, a
same-value revision is a no-op, and every real revision lands one
`report_sweep_interval_retuned` audit event (`previous`/`current`
sweep interval in milliseconds; the `Ctx` variant attributes the
operator). Each run generates its report **read-only** — no version
bump, no journal entries, no audit-chain links — and delivers it:

- `sink: {url, secret}` — one signed HTTPS POST per sweep,
  `HMAC-SHA256(secret, body)` as `X-Ledger-Signature: sha256=<hex>`
  (the exact `audit sink` convention, so the same receiver
  infrastructure works), plus `X-Ledger-Event-Type: report_generated`,
  `X-Ledger-Report-Schedule`, and `X-Ledger-Report-Run` headers. The
  secret is mandatory with a URL: unsigned webhooks can be forged, so
  creation fails fast without one. One attempt per sweep; a failed
  delivery records the run as failed and the next sweep retries it with
  `NextRunAt` unchanged (at-least-once delivery).
- `sink: {dir}` — the report JSON is written atomically to
  `<dir>/<schedule-id>-<run-seq>.json` (temp file + rename); retries
  overwrite the same path, so dir delivery is idempotent.

Kind params: `reconcile` takes an optional `base_currency` (every
currency row folded into it, LG-31); `statement` takes `account`
(required) and an optional `[from, to)` RFC3339 window (defaults to the
current UTC month, LG-71). Missed runs are skipped (counted as
`skipped_runs`) rather than caught up, runs are recorded
(`report_generated` / `report_run_failed` audit events), and schedules
support pause/resume/cancel with the same lifecycle states as transfer
schedules. Run history is bounded to the newest 100 runs per
schedule by default, revisable live in place via
`ledger.SetReportRunHistoryDepth` (audited as
`report_runs_retuned`): tightening trims every subscription's
stored history immediately, widening only affects later runs, and
a restart restores the 100-run default.
Report subscriptions are process-lifetime operational state: they do not
survive disaster-recovery snapshots (recreate them after a restore).

Runtime revision (`Ledger.ReviseReportSchedule`, `Ctx` variant with
operator attribution): an operator revises a live subscription's
`interval`, `next_run_at`, `ends_at`, `params`, or `sink` in place —
only the patched fields move; `kind`, `id`, `status`, `run_seq`,
`created_at`, and the idempotency key are immutable, and status moves
only via pause/resume/cancel. Unknown IDs are rejected, cancelled and
completed subscriptions cannot be revised, paused ones can (the
revision waits with the schedule; the first run after resume uses the
new values). Every field reuses the creation gates, and a rejected
revision leaves the live subscription untouched. An empty patch, or a
patch identical to the live values, is a no-op with no audit event.
An interval change never moves `next_run_at` — the new cadence applies
from the next advance; a revision that lands after a sweep has
snapshotted a schedule but before that run finalizes still advances
that run by the snapshot interval, and the new interval governs from
the following advance. A revised `next_run_at` moves the next trigger
(a past value fires on the next sweep); `ends_at` may be widened, or
cleared with a zero value, but never tightened to at or before the
effective `next_run_at`. A sink revision affects only the next
delivery. Each real revision emits one `report_schedule_revised`
audit event (previous/current per changed field; sink by name only —
the URL secret never appears in audit or serialization). Revisions
are structural config: no version bump, no journal entries, no outbox
events, and snapshots do not carry them — a revision shares its
subscription's fate and is lost on restore along with it.

### `POST /sweeps`

Treasury sweep: atomically moves the positive per-currency balances of the
source accounts into the target account — one journal entry per
`(source, currency)`, all under the sweep ID. The classic shape is a
merchant sweeping its sub-merchants' settlement balances (see
`GET /accounts/{id}/rollup` for the subtree) into the master account at
the end of the day.

```bash
curl -X POST localhost:8080/sweeps -d '{
  "sweep_id": "sweep-2026-10-08",
  "from_accounts": ["sub-merchant-1", "sub-merchant-2"],
  "to_account": "treasury",
  "idempotency_key": "sweep-day-2026-10-08"
}'
# 201 {"sweep_id":"sweep-2026-10-08",
#      "legs":[{"from_account":"sub-merchant-1","currency":"USD","amount_cents":10000,
#               "entry_id":"sweep-2026-10-08/sub-merchant-1/USD"}, ...],
#      "entries":[{...}],"duplicate":false}
```

Each leg reuses transfer semantics (debit target, credit source) but a
sweep **never charges a fee** — sweeps are internal treasury movements,
so the `LEDGER_TRANSFER_FEE` policy does not apply. Sweep legs are marked
by their entry-ID prefix `<sweep ID>/<source>/<currency>`, so they are
directly visible in journal exports and the audit chain.

Only positive balances move: zero balances are skipped, and negative
balances are skipped too (a negative balance means the account owes money;
sweeping it would move debt into the treasury account). A sweep whose
sources all have non-positive balances succeeds with an empty receipt.
Overdraft protection needs no check — each leg moves its source's full
positive balance, so every source lands at exactly zero. Holds are
advisory reservations, not journaled money: a sweep moves the full journal
balance, so settle or release holds before sweeping.

Validation mirrors `POST /transfers`: a first-time sweep returns `201`
with the receipt; a duplicate idempotency key returns `200` with the
original receipt (its own key namespace, expiring with the TTL); invalid
sweeps return `400`; a sweep touching a frozen account returns `403`.

#### Cross-currency sweep (`POST /sweeps/fx`)

The FX twin of `POST /sweeps`: every source's positive per-currency
balance is converted into one target currency at the ledger's configured
FX rate table and moved to the target account — one FX leg-pair per
`(source, currency)`, all under the sweep ID, atomically. A `(source,
currency)` already in the target currency sweeps same-currency (no rate
lookup, one entry). The shape is a regional treasury sweeping
multi-currency sub-merchant balances into one home-currency master
account.

```bash
curl -X POST localhost:8080/sweeps/fx -d '{
  "sweep_id": "fxsweep-2026-10-20",
  "from_accounts": ["sub-merchant-1", "sub-merchant-2"],
  "to_account": "treasury",
  "to_currency": "EUR",
  "idempotency_key": "fxsweep-day-2026-10-20"
}'
# 201 {"sweep_id":"fxsweep-2026-10-20","to_currency":"EUR","fx_account":"fx-clearing",
#      "legs":[{"from_account":"sub-merchant-1","source_currency":"USD","amount_cents":10000,
#               "converted_cents":10800,"principal_entry_id":"fxsweep-2026-10-20/sub-merchant-1/USD",
#               "fx_entry_id":"fxsweep-2026-10-20/sub-merchant-1/USD/fx"}, ...],
#      "fx":[{"from_currency":"USD","to_currency":"EUR","source_cents":10000,
#             "converted_cents":10800,"rate_num":108,"rate_den":100,"direction":"sell",...}],
#      "entries":[{...}],"duplicate":false}
```

Each converted leg reuses transfer-FX semantics (see the `FX transfers`
section below): the principal books the converted
amount in the target currency (debit target, credit the FX clearing
account) and the `/fx` leg books the source amount in the source currency
(debit FX clearing account, credit source). Pricing is the transfer
default — the sweep "sells" its foreign balances at the pair's bid (a
mid-only rate deals at mid). Unlike a transfer, no spread leg is booked:
the target receives the full dealing-price conversion; the spread is
disclosed on the receipt, never taken. A missing rate (or an expired
one) for a `(source, target)` pair rejects the whole sweep with `422` —
nothing is recorded. The FX clearing account defaults to the
ledger-wide one (`LEDGER_FX_ACCOUNT` / `WithFXAccount`) and may be
overridden per sweep with `fx_account`; it must differ from every source
and the target. The receipt's `fx` array discloses the conversion behind
each leg (rate, effective version, dealing side, settled amounts on both
sides) — idempotent replays omit it, because the rate table may have
moved since (the replayed journal entries are the authoritative record).
Sweep reserve floors, the monthly spend budget, the period gate, posting
rules, balance watches, and the idempotency/snapshot/audit chains all
behave exactly like the plain sweep.

#### Sweep reserve floors (`PUT/GET/DELETE /sweep-reserves`)

An opt-in per-`(account, currency)` minimum balance that sweeps leave
behind: only the excess over the floor moves to the target. The shape is
a merchant's sub-merchant keeping its settlement float for next-day
refunds while the surplus still rolls up at day end. A floor that meets
or exceeds the balance drops the leg entirely — the sweep still succeeds
with an empty receipt.

```bash
curl -X PUT localhost:8080/sweep-reserves -d '{
  "account": "sub-merchant-1", "currency": "USD", "floor_cents": 300000
}'
# 200 {"account":"sub-merchant-1","currency":"USD","floor_cents":300000}

curl localhost:8080/sweep-reserves
# 200 {"sweep_reserves":[{"account":"sub-merchant-1","currency":"USD","floor_cents":300000}]}

curl -X DELETE 'localhost:8080/sweep-reserves?account=sub-merchant-1&currency=USD'
# 200 {"status":"cleared"}
```

The floor must be positive (use `DELETE` to clear; a zero or negative
floor is `400`); reserve changes are structural — they never bump the
journal version — and are audited as `sweep_reserve_set` /
`sweep_reserve_changed` / `sweep_reserve_cleared`. Reserves survive
disaster-recovery snapshots and are disclosed on the reconcile report
(`sweep_reserves`).

### Automatic sweep rules (Go API: `RegisterAutoSweepRule` / `RunAutoSweepRules`)

Scheduled treasury sweeps: register a rule once, then fire it from the
operator's scheduler (cron/systemd). Three trigger kinds:

- `threshold` — when a source's balance exceeds `threshold_cents`, sweep
  the excess down to `target_cents` (e.g. sweep nightly when a
  sub-merchant's settlement balance tops 800.00, leaving a 500.00 float).
- `periodic` — once per UTC day at `cutoff` (`"HH:MM"`, e.g. `"23:55"`),
  sweep every source's full positive balances: the day-end cutoff sweep.
- `target-balance` — whenever a source's balance exceeds `target_cents`,
  sweep the excess down to `target_cents`, keeping the account at its
  target float.

```go
l := ledger.New()
err := l.RegisterAutoSweepRule(ledger.AutoSweepRule{
    ID:             "eod-cutoff",
    Kind:           ledger.AutoSweepPeriodic,
    From:           []ledger.AccountID{"sub-merchant-1", "sub-merchant-2"},
    To:             "treasury",
    Cutoff:         "23:55",
    Enabled:        true,
})

// Scheduler entry point, e.g. every 5 minutes from cron/systemd
// driving the embedding process (there is no HTTP trigger):
results := l.RunAutoSweepRules(time.Now().UTC())
for _, r := range results {
    if r.Fired && r.Error != nil {
        log.Printf("auto-sweep %s rejected: %v", r.RuleID, r.Error)
    }
}

// Dry-run: plan the legs without booking anything.
preview, _ := l.PreviewAutoSweepRule("eod-cutoff", time.Now().UTC())
fmt.Println(preview.Eligible, preview.Legs) // true [{sub-merchant-1 USD 12500}]
```

Execution reuses the `POST /sweeps` machinery: every firing books
through the same gate chain (frozen/closed/suspended accounts, monthly
spend budgets, the period gate, automatic posting rules) and the same
atomic commit — a rule firing never charges a fee, and sweep-reserve
floors do not apply (the rule's own target is the authoritative floor).
Thresholds are evaluated per `(account, currency)` balance in that
currency's minor units.

Each firing emits an `autosweep_triggered` audit event (rule id, kind,
sweep id, leg count) next to the sweep's own `sweep` event; rule
registration and removal are audited as `autosweep_rule_registered` /
`autosweep_rule_unregistered`. Rules are in-memory operational config —
they do not round-trip through disaster-recovery snapshots, so register
them at process start alongside the other operator wiring.

Because the rules live only in the running process, operators inventory
what is actually live over HTTP: `GET /autosweep/rules` lists every
registered rule sorted by ID with its `last_run_at` firing time
(disabled rules included), narrowable with `?kind=threshold|periodic|target-balance`
and `?enabled=true|false` (the two filters intersect; an invalid value
is a 400). The read is pure — it never fires a rule and writes no audit
event — and needs the usual `read:ledger` API-key scope.

A live rule can be revised in place with `ReviseAutoSweepRule` /
`ReviseAutoSweepRuleCtx` — no unregister/re-register gap, no lost
`lastRunAt`, one `autosweep_rule_revised` audit event instead of two
lifecycle events:

```go
// Tighten the nightly threshold from 800.00 to 500.00 and lower the
// sweep-down-to target to 400.00; the next evaluation fires under
// the new values. Nil fields keep the live value; Kind is not
// revisable (changing kinds is unregister + register).
threshold, target := int64(50000), int64(40000)
revised, err := l.ReviseAutoSweepRule("nightly", ledger.AutoSweepRuleRevision{
    ThresholdCents: &threshold,
    TargetCents:    &target,
})
// Disable a rule without removing it; it stays listed and can be
// re-enabled later.
disabled := false
_, err = l.ReviseAutoSweepRule("nightly", ledger.AutoSweepRuleRevision{
    Enabled: &disabled,
})
```

The patch merges over the live rule and the merged rule is re-validated
with the registration-time gates; an illegal merge returns
`ErrInvalidAutoSweepRuleRevision` with the live rule untouched (a
runtime revision never silently normalizes). An unknown id returns
`ErrAutoSweepRuleNotFound`; a same-value revision is a no-op with no
audit event. Revisions are structural — no version bump, no journal
entry, no outbox event — and govern only future `RunAutoSweepRules`
evaluations. The `Ctx` variant attributes the operator (LG-73).

### `POST /merges`

Account merge: atomically moves **every** currency balance of the source
account into the target account — one journal entry per currency,
`<merge ID>/<currency>` — and freezes the source in the same commit. The
shape is a merchant entity changing hands: the old account is drained to
exactly zero in every currency and decommissioned, so it can never move
money again.

```bash
curl -X POST localhost:8080/merges -d '{
  "merge_id": "merge-2026-10-09",
  "from_account": "old-corp",
  "to_account": "new-corp",
  "idempotency_key": "merge-old-corp-2026-10-09"
}'
# 201 {"merge_id":"merge-2026-10-09","from_account":"old-corp","to_account":"new-corp",
#      "legs":[{"from_account":"old-corp","to_account":"new-corp","currency":"USD",
#               "amount_cents":10000,"debt_absorbed":false,"entry_id":"merge-2026-10-09/USD"}],
#      "entries":[{...}],"source_frozen":true,"duplicate":false}
```

Unlike a sweep, a merge also consolidates **negative** balances: a
negative source balance (the account owes money) is absorbed as debt —
the leg zeroes the source by debiting it and crediting the target, so the
target's balance decreases. Debt legs are flagged `"debt_absorbed":true`
in the receipt so readers never mistake them for ordinary credits. When
the target is overdraft-protected, a merge that would take it below zero
in any currency — only possible via debt absorption, since positive
balances only ever grow the target — is rejected with `422`.

Check order is validation, then the idempotency replay check, then the
merge-ID conflict check, then the frozen check on **both** accounts, then
the overdraft check on the target. A duplicate idempotency key returns
`200` with the original receipt even though the source is now frozen
(the replay books nothing new). A merge from an already-frozen source
returns `403`. A merge whose source held no balances still succeeds and
still freezes the source — decommissioning an empty account is the point —
with an empty leg list. Holds are advisory (as with sweeps): settle or
release them before merging; daily outflow limits do not apply to merges.

`POST /reconcile` reports every committed merge in its `merges` list, and
the frozen source shows up in `frozen_accounts` for cross-checking.

### `POST /accounts/{id}/split`

Account split: the inverse of a merge — atomically moves **specified**
amounts out of the source account (`{id}`) into the target account, one
journal entry per leg, `<split ID>/<currency>`, while the source keeps
operating on the remainder. The shape is a merchant spinning a product
line into its own sub-account: the source is **not** frozen or closed —
splitting is a reorganization, not a decommission. Each leg names either
a fixed `amount_cents` or a `ratio_bps` share (1–10000 basis points,
floored) of the source's balance in that currency at split time; exactly
one sizing mode per leg, one leg per currency.

```bash
curl -X POST localhost:8080/accounts/parent-corp/split -d '{
  "split_id": "split-2026-10-20",
  "to_account": "child-corp",
  "legs": [{"currency":"USD","amount_cents":4000},{"currency":"EUR","ratio_bps":5000}],
  "idempotency_key": "split-parent-corp-2026-10-20"
}'
# 201 {"split_id":"split-2026-10-20","from_account":"parent-corp","to_account":"child-corp",
#      "legs":[{"from_account":"parent-corp","to_account":"child-corp","currency":"USD",
#               "amount_cents":4000,"entry_id":"split-2026-10-20/USD"}, ...],
#      "entries":[{...}],"duplicate":false}
```

Only positive balances are splittable: a leg's effective amount must be
positive and must not exceed the source's balance in its currency — a
dust ratio that floors to zero or a fixed amount above the balance is
rejected, never clamped. Check order is validation, then the idempotency
replay check, then the split-ID conflict check, then the
closed/frozen/suspended checks on **both** accounts, then the overdraft
check on the target (a documented no-op: legs move positive money into
the target, which can never take it below zero), then the
accounting-period gate — a backdated split landing in a closed period
returns `422`. A duplicate idempotency key returns `200` with the
original receipt. Split keys live in their own namespace and honor
`LEDGER_IDEMPOTENCY_TTL`; the split registry itself survives pruning and
round-trips through full and incremental snapshots. Like merges, holds
are advisory and daily outflow limits do not apply. `POST /reconcile`
reports every committed split in its `splits` list.

### `POST /entries/{id}/reverse` (reversal / 冲正)

Reverses a posted journal entry: appends a new entry with the debit and
credit legs swapped (`<entry ID>/reversal`), netting the original's
balance effects to zero. The original entry is never modified — the audit
chain stays append-only, so both the mistake and its correction remain
visible forever. The shape is a payment-operations correction: a
fat-fingered amount, a duplicate posting found after the fact, a transfer
sent to the wrong account.

```bash
curl -X POST localhost:8080/entries/9f2c.../reverse -d '{}'
# 201 {"id":"9f2c.../reversal","debit_account":"bank","credit_account":"alice",
#      "amount_cents":1000,"currency":"USD","memo":"reversal_of:9f2c...","duplicate":false}
```

The reversal ID is deterministic, so the operation is idempotent:
repeating the request (no key, or the same `idempotency_key`) returns
`200` with the existing reversal instead of booking again — even if an
involved account was frozen afterwards, because the replay books nothing
new. A *new* idempotency key on an already-reversed entry returns `409`
(the deterministic ID cannot express a second reversal of the same
entry). Reversals run the full `POST` risk gate order — frozen `403`,
overdraft `422`, daily-limit `422`, closed period `422` — and never
trigger journal rules or enter dual-control review. Reversing a transfer
reverses one journal entry at a time: reverse the principal entry and its
`<transfer ID>/fee` leg individually, each by its journal entry ID. A
pending-review entry cannot be reversed (`409` — approve or reject the
review instead). The reversal entry's memo is `reversal_of:<entry ID>`,
and a reversed entry that carried an `external_ref` passes it on as
`external_ref:"reversal_of:<original ref>"` (no reference when the
original had none; if the prefixed value would exceed 64 UTF-8
characters the reversal is rejected with `400` — references are never
truncated). Reversals are searchable via `GET /entries?memo=reversal_of:`
and, formally, via the auto-declared `reversal_of` entry link
(`GET /entries/{id}/links` — the tamper-evident replacement for memo-text
matching, see "Entry links" below); both are counted by
`ledger_reversals_total{kind="full"}`.

### `POST /entries/{id}/reverse-partial` (partial reversal / 部分冲正)

Corrects an entry in smaller slices: appends a new entry reversing
`amount_cents` of the original amount, legs swapped, with the
deterministic ID `<entry ID>/reversal/<n>` (`n` the 1-based index of
this entry's n-th partial reversal) and memo
`reversal_of:<entry ID>/partial/<n>`. The net outstanding correction —
genuine reversals minus their own reversal-of-reversal corrections —
can never exceed the original amount: anything over the cap returns
`409`, as does a full reversal while any correction is outstanding (it
would over-correct — reverse the partials individually first, which
re-opens the full path). A *new* idempotency key on an over-cap entry
also returns `409`; repeating with the same key returns `200` with the
existing partial. Keyless requests always book the next index, so pass
an `idempotency_key` for retry safety.

```bash
curl -X POST localhost:8080/entries/9f2c.../reverse-partial \
  -d '{"amount_cents":300}'
# 201 {"id":"9f2c.../reversal/1","debit_account":"bank","credit_account":"alice",
#      "amount_cents":300,"currency":"USD","memo":"reversal_of:9f2c.../partial/1","duplicate":false}
```

Partial reversals run the same full `POST` risk gate order as full
reversals (idempotency replay → closed/frozen/suspended `403` →
overdraft/daily-limit/period `422`), never trigger journal rules or
enter dual-control review, and are counted by
`ledger_reversals_total{kind="partial"}`. An inherited `external_ref`
becomes `reversal_of:<original ref>/partial/<n>` (distinct per index,
so partials never collide in the reference index).

A transfer-level correction rides on the same mechanism (LG-231,
`ReverseSettledTransfer(transferID, amountCents, reason,
idempotencyKey)`): it books a partial reversal of a *settled*
same-currency transfer's principal, returning the slice to the payer.
Only a posted transfer qualifies — an unknown ID, a raw journal post,
or a cross-currency transfer (two FX legs, no single-currency
principal) is rejected, as is a pending-review principal (the money
never moved — cancel through the review instead). The slice can never
exceed the principal minus everything already reversed against it,
including upheld dispute refunds and prior independent reversals; the
operator's reason is recorded on the `settled_transfer_reversed` audit
event (with the remaining reversible amount), not on the journal entry,
which keeps the deterministic reversal memo. The fee leg, when the
transfer carried one, is reversed individually like any other leg.

### Entry links (`GET /entries/{id}/links`)

Explicit directed associations between journal entries — the
tamper-evident replacement for fragile memo-text matching
(`reversal_of:<id>` in a memo tells you two entries are related; a link
*proves* it). A link says "entry A is the `reversal_of` / `adjustment_of`
/ `fee_of` / `refund_of` entry B", declared through
`ledger.DeclareEntryLink(from, to, linkType)` (both endpoints must already
be journaled; unknown link types, empty IDs, and self-links are rejected).

`POST /entries/{id}/reverse` and `POST /entries/{id}/reverse-partial`
declare their `reversal_of` link automatically, atomically with the
reversal commit — the memo stays searchable, the link stays verifiable.
`adjustment_of` / `fee_of` / `refund_of` links are declared explicitly
after the operation (e.g. a refund transfer declares `refund_of` against
the original payment). Declaring the identical link twice is a silent
no-op, and declarations never bump the journal version — a link is
structural config, not money movement.

```bash
curl -s localhost:8080/entries/<reversal-id>/links
# 200 {"entry_id":"<reversal-id>","links":[
#   {"from_entry_id":"<reversal-id>","to_entry_id":"<original-id>",
#    "link_type":"reversal_of","declared_at":"2026-10-18T07:31:00Z",
#    "direction":"outgoing"}]}
```

The query is bidirectional: from the reversal the link reads `outgoing`,
from the original the same link reads `incoming`. An entry with no links
returns an empty list (`404` only for an unknown entry ID — entry IDs
containing `/`, like `<id>/reversal`, must be URL-escaped). Every
declaration appends to a dedicated tamper-evident link chain, verified by
`GET /entries/verify` alongside the entry chain: rewriting a declared
link breaks verification exactly like rewriting a journaled amount. The
`Reconcile` report discloses every link as `entry_links` plus the
per-root `link_chains` expansion of the `reversal_of`/`adjustment_of`
correction history, and declarations are counted by
`ledger_entry_links_total`. `mandate_of` links (see "Direct-debit
mandates" below) are disclosed flat in `entry_links` like the other
associations — they never enter `link_chains`, which is reserved for
corrections.

### Direct-debit mandates (`POST /mandates`, 代扣协议)

Standing pull authorizations — the SEPA-direct-debit / autopay agreement
behind subscription billing. `POST /mandates` installs a mandate: the
payer (customer) and payee (merchant), the per-debit cap
(`max_amount_cents`), one currency, a rate cap (`frequency`:
`per-day` / `per-week` / `per-month` — at most one debit per UTC day,
ISO week, or calendar month), and the validity window (`valid_from` /
`valid_until`, RFC3339).

```bash
curl -X POST localhost:8080/mandates -d '{
  "id":"sub-acme","payer":"cust-42","payee":"acme",
  "max_amount_cents":5000,"currency":"USD","frequency":"per-month",
  "valid_from":"2026-10-01T00:00:00Z","valid_until":"2027-10-01T00:00:00Z"}'
# 201 {"id":"sub-acme","status":"active",...}
```

`GET /mandates` lists the registry — every mandate with its effective
status (lazy expiry applied), sorted by ID, as
`{"mandates": [...]}` (empty is `[]`, never `null`). Four optional
filters narrow it, composing as an intersection: `?status=` (one of
`active` / `suspended` / `cancelled` / `expired`, matched against the
effective status, so a lapsed-but-unswept mandate matches
`?status=expired`, never `?status=active`; any other value is `400`
naming the enum), `?payer=`, `?payee=`, and `?currency=` (exact,
case-sensitive, no normalization — an unknown payer/payee or a
lowercase `usd` is an empty list, never `400`). A single mandate reads
back at `GET /mandates/{id}`.

```bash
curl -s 'localhost:8080/mandates?status=active&payer=cust-42'
curl -s 'localhost:8080/mandates?payee=acme&currency=USD'
```

`POST /mandates/{id}/debits` pulls under the mandate — the only way to
debit against it. The mandate gates run first (the mandate must exist
and be active, the debit's booking timestamp must fall in its validity
window, the amount must not exceed the cap, the currency must match, the
frequency window must be free — violations are `404`/`422`), then the
debit posts through the **full** `POST` validation sequence (frozen,
overdraft, daily limit, budget, period, journal rules), so a mandate
debit can never dodge a booking control the operator's own `POST` would
hit. The legs come from the mandate itself — the entry debits the payee
and credits the payer — so a caller can never pull the wrong pair of
accounts. Every debit is annotated on two channels, like reversals: the
memo is stamped `mandate_of:<id>` (appended after any caller memo,
searchable via `GET /entries?memo=mandate_of:`) and a `mandate_of` entry
link is declared from the debit entry to the mandate's reference record.

On the link's `To` endpoint, an honest-design note: mandates are
structural config, not journal rows, so `mandate_of` is the one link type
whose `To` endpoint is the mandate's reference record (the mandate ID)
rather than a journal entry — journaling a zero-amount marker entry at
mandate creation just to give the link an entry-shaped endpoint would
fabricate money movement. The declaration is validated against the
mandates registry and hashed into the link chain exactly like the
entry→entry links.

Lifecycle: `active → suspended | cancelled | expired`
(`POST /mandates/{id}/suspend`, `POST /mandates/{id}/cancel`; expiry is
lazy by predicate plus `POST /mandates/expire` for observability).
A suspended mandate resumes with `POST /mandates/{id}/resume` — suspended
only, and a suspended mandate whose `valid_until` has passed is refused
(the window is dead; resuming it would only have the next read report it
expired), so the operator can bring a paused authorization back without
rebuilding it under a new ID.
`AmendMandateMaxAmount` revises a live mandate's per-debit cap in place
— active mandates only (suspended, cancelled, or expired mandates fail
closed, lazy expiry included), and a non-positive cap is rejected with
the same gate creation applies — without touching payer, payee,
currency, frequency, or the validity window. Past debits stay journaled
even if they exceed the new cap, and the new cap gates the very next
debit, because `DebitWithMandate` reads the live cap; the revision is
audited as `mandate_max_amount_amended` and rides the mandate record
through snapshots.
`AmendMandateFrequency` revises a live mandate's pull frequency in
place — active mandates only (suspended, cancelled, or expired
mandates fail closed, lazy expiry included), and only to `per-day`,
`per-week`, or `per-month`, the same three values creation allows —
without touching payer, payee, cap, currency, or the validity
window. There is no window state to migrate: windows are derived
from each debit's booking timestamp, so the new frequency gates the
very next debit, and the recomputation cuts both ways — tightening
to a longer window can block a pull an earlier debit in that window
now covers, while loosening to a shorter window can unblock a pull
an earlier debit in the old window used to block. Past debits stay
journaled. The revision is audited as `mandate_frequency_amended`
and rides the mandate record through snapshots.
`AmendMandateValidUntil` extends a live mandate's validity end in
place — extension only, never a shortening: an equal, earlier, or
zero end is refused with `ErrMandateInvalidWindow`, and suspended,
cancelled, or expired mandates fail closed (lazy expiry included, so
an expired mandate is never resurrected by an extension) — without
touching payer, payee, cap, currency, frequency, `ValidFrom`, or
status. Past debits stay journaled, and the new end gates the very
next debit, because `DebitWithMandate` reads the live `ValidUntil`;
a debit rejected under the old window books nothing, so it can simply
be retried under the extended window. The revision is audited as
`mandate_valid_until_amended` and rides the mandate record through
snapshots.
`AmendMandatePayee` revises a live mandate's payee in place — active
mandates only (suspended, cancelled, or expired mandates fail closed,
lazy expiry included), and the new payee must be non-empty and differ
from the payer, the same gates creation applies — without touching
payer, cap, currency, frequency, or the validity window. Amending to
the current payee is a no-op that writes no audit event. Past debits
stay journaled to the old payee, and the new payee governs the very
next debit, because `DebitWithMandate` reads the live payee; the
revision is audited as `mandate_payee_amended` and rides the mandate
record through snapshots.
`AmendMandatePayer` revises a live mandate's payer in place — the
other half of the payee revision (LG-340 names it explicitly as the
later item): active mandates only (suspended, cancelled, or expired
mandates fail closed, lazy expiry included), and the new payer must be
non-empty and differ from the payee, the same gates creation applies —
without touching payee, cap, currency, frequency, or the validity
window. Amending to the current payer is a no-op that writes no audit
event. Past debits stay journaled from the old payer, and the new
payer governs the very next debit, because `DebitWithMandate` reads the
live payer; the revision is audited as `mandate_payer_amended` and
rides the mandate record through snapshots.
`AmendMandateCurrency` revises a live mandate's settlement currency in
place — active mandates only (suspended, cancelled, or expired mandates
fail closed, lazy expiry included), and the new code must be a
three-letter uppercase ISO 4217 code, the same gate creation applies; an
empty code is refused rather than defaulted, and amending to the current
currency is a no-op that writes no audit event — without touching payer,
payee, cap, frequency, or the validity window. This is the remedy when a
merchant changes settlement currency or an old currency is retired: the
alternative was void-and-recreate, a fresh mandate ID that breaks the
debit history. Past debits stay journaled in the currency they were
booked in — entries carry their own currency, and the revision is not FX
conversion, so no amount is recomputed and no posted entry is restated —
while the new currency governs the very next debit, because
`DebitWithMandate` reads the live currency; a pull in the old currency
fails with `ErrMandateCurrencyMismatch`. The revision is audited as
`mandate_currency_amended` (previous and new currencies, payer, payee)
and rides the mandate record through snapshots.
`AmendMandateValidFrom` revises a live mandate's validity start in
place — the last window edge with no revision entry (the validity-end
amendment names it explicitly as untouched): only active mandates
with zero posted debits may be amended (suspended, cancelled, or
expired mandates fail closed, lazy expiry included, and a mandate
with a posted debit fails with `ErrMandateHasDebits` — moving the
start would restate the window that debit was pulled under), and the
new start must be strictly before the live `ValidUntil`, the same
gate creation applies, so a start at or after the live end fails
with `ErrMandateInvalidWindow` (a zero start passes the gate and
means effective since the beginning of time, exactly as at
creation) — without touching payer, payee, cap, currency,
frequency, `ValidUntil`, or status. Past debits stay journaled, and
the new start gates the very next debit, because
`DebitWithMandate` reads the live `ValidFrom`; a debit rejected
under the old window books nothing, so it can simply be retried
under the new window. Amending to the current start is a no-op that
writes no audit event. The revision is audited as
`mandate_valid_from_amended` (previous and new validity starts,
currency, cap) and rides the mandate record through snapshots.
`GET /mandates/{id}` reads a mandate with its effective status;
`GET /mandates/{id}/debits` is the per-mandate reconciliation query —
the debits in debit order, paged by `limit`/`cursor`. Repeating a debit
`idempotency_key` returns the original receipt (`200`,
`duplicate: true`) without re-evaluating mandate state, because a replay
books nothing new. The `Reconcile` report discloses every mandate as
`mandates` (payer/payee, cap, currency, frequency, window, effective
status, total and in-window debit counts), mandates round-trip through
disaster-recovery snapshots, and `GET /metrics` exposes
`ledger_mandate_debits_total`.

**Automatic retry for failed debits (autopay recovery):**
`SetMandateRetryPolicy` installs an opt-in retry policy per mandate —
`max_retries` plus a `backoff` table. When a debit fails with a
*retryable* error — insufficient funds (`ErrAccountOverdraft` /
`ErrInsufficientAvailableFunds`), the daily outflow limit, or the
monthly spend budget — the failure is recorded as a pending retry
(`next_retry_at` from the backoff table) instead of dropped; the error
is still returned to the caller, so the failure is never silent.
`SweepMandateRetries(now)` is the single entry point that fires due
retries (the `SweepDue` convention: snapshot under the lock, fire
without it, per-retry firing flag). Every attempt `n ≥ 1` fires under
an independent idempotency key — the original key (or the debit ID)
suffixed `#attempt-<n>` — so attempts never replay each other and a
crash between commit and finalization replays safely. The full
mandate-gate and Post validation sequence runs on every attempt.
Validation and risk-control rejections (sanctions, frozen/suspended
accounts, mandate gates) are terminal and never retry. Attempt
outcomes — scheduled, rescheduled, succeeded, exhausted, terminal —
enter the structured audit chain; when the attempts run out, a
`mandate_retry_exhausted` outbox event fires so downstream consumers
can wire it into dunning escalation. Retry policies and pending
retries are in-memory operational state (like sweeper flags): they do
not round-trip through snapshots. The pending queue reads back over
HTTP at `GET /mandate-retries` — every scheduled retry in
`(next_retry_at, id)` order as `{"mandate_retries": [...]}` (empty is
`[]`, never `null`), each row carrying the failed debit, the policy
snapshot, `next_attempt`, `next_retry_at`, and `last_error`;
`?mandate_id=` narrows to one mandate (an unknown ID is an empty
list, never `404`). The read is pure — it never fires a sweep — so
queue depth and the next firing time are visible before exhaustion,
not only after it.

**Pre-authorizations on mandates (`POST /mandates/{id}/preauth`,
代扣预授权 — auth/capture for direct debits):** the fintech
pre-authorization flow on top of a mandate: the merchant reserves a
slice of the mandate's pull limit *before* the money moves (check the
customer can pay, settle later). This is deliberately not a hold:
holds reserve an account's *available balance* against arbitrary
postings, while a pre-authorization is an authorization-domain
reservation against the mandate's *frequency window and per-debit cap*
— it never touches balances, available funds, or the journal, and the
two designs stay orthogonal.

`POST /mandates/{id}/preauth` freezes `amount_cents` inside the
mandate's limits (the mandate must be active and cover now, the amount
must fit the per-debit cap, the currency must match, the account pair
must not be frozen/suspended/closed). The reservation occupies the
mandate's frequency window exactly like a posted debit: an active
pre-authorization blocks both a parallel `POST /mandates/{id}/debits`
and a parallel pre-authorization in the same window (all fail
`422` `ledger: mandate frequency window already used`).
`POST /mandates/{id}/preauth/{preauth_id}/capture` converts the
reservation into a real debit — the settlement posts through the exact
same path as a direct debit (the mandate gates are re-run at the
capture timestamp, the mandate must still authorize the pull, and the
full `Post` validation sequence — frozen, overdraft, daily limit,
budget, period, journal rules — guards the booking), so a capture can
never dodge a control the direct debit would hit. The debit memo
carries both stamps, `preauth_of:<preauth ID> mandate_of:<mandate
ID>`, and the usual `mandate_of` entry link is declared, so a capture
is indistinguishable from a direct debit in every index. Captures are
single-shot and full-amount (no partial capture: a merchant wanting
two settlements issues two pre-authorizations); a mandate cancelled
or expired after the authorization refuses the capture (`422`), like
a card scheme refuses settlement after the auth window.
`POST /mandates/{id}/preauth/{preauth_id}/release` drops the
reservation without settling (idempotent on terminal states);
`GET /mandates/{id}/preauth/{preauth_id}` reads one,
`GET /mandates/{id}/preauth` lists the mandate's (the optional
`?status=active|captured|released|expired` narrows it to one
effective lifecycle state — the active queue still reserving limit,
the expired queue awaiting cleanup — matched on the effective
status, so a lazily expired authorization reads as expired, never
active; an unknown status is `400`, validated before the mandate
lookup, and a valid status with no match is an empty list), and
expiry is lazy
by predicate (`ExpiresAt` is required — authorizations are always
time-bound) plus `POST /mandates/preauth/expire` for observability.
An active, unexpired authorization's deadline can be lengthened in
place with `ExtendPreAuthExpiry` (Go API: the new deadline must be
strictly later than the current one and in the future; unknown,
captured, released, and expired authorizations are rejected; the
amount, currency, and status are untouched; audited as
`preauth_expiry_extended`); the lazy predicate and the expire sweep
read the live deadline, so an extended authorization survives sweeps
up to its new deadline.
An active, unexpired authorization's reserved amount can be revised
in place with `AmendPreAuthAmount` (Go API: the new amount must be
positive and fit the mandate's `MaxAmountCents` cap; unknown,
captured, released, and expired authorizations are rejected; the
currency, expiry, and status are untouched, and a later capture
settles the amended amount; audited as `preauth_amount_amended`).
The same reservation's currency can be revised in place with
`AmendPreAuthCurrency` (Go API: the new currency must be a
three-letter uppercase ISO 4217 code and must equal the mandate's
live currency — the mandate moves first via `AmendMandateCurrency`,
then each of its pre-authorizations is brought in line; unknown,
captured, released, and expired authorizations are rejected, an
empty code is rejected rather than defaulted, and amending to the
current currency is a no-op; the amount, expiry, and status are
untouched, and a later capture settles in the new currency; audited
as `preauth_currency_amended`).
The same reservation's deadline can be re-set to an exact instant
with `AmendPreAuthExpiry` (Go API: `ExtendPreAuthExpiry` only
lengthens — strictly later — while `AmendPreAuthExpiry` re-sets the
deadline in either direction, shortening included; the new deadline
must be in the future, unknown, captured, released, and expired
authorizations are rejected, and amending to the current deadline
is a no-op; the amount, currency, and status are untouched; audited
as `preauth_expiry_amended`); the lazy predicate and the expire
sweep read the live deadline, so a shortened authorization expires
sooner and a lengthened one survives past its old deadline.
Idempotency keys live in their own namespace (authorize vs. capture),
isolated from entry/transfer/hold keys and pruned with the same TTL.
Every lifecycle move enters the structured audit chain and emits a
`preauth_authorized` / `preauth_captured` / `preauth_released` /
`preauth_expired` outbox envelope; `GET /metrics` exposes
`ledger_preauth_authorized_total`,
`ledger_preauth_captured_total`, and
`ledger_preauth_released_total`; the `Reconcile` report discloses the
`preauths` table. Pre-authorizations are in-memory operational state
(like holds): they do not round-trip through snapshots.

### Request for Payment (`POST /rfp`, RfP 即时支付收款请求)

The pull-side dual of a transfer: instead of the payer pushing money,
the creditor (merchant/biller) issues a request and the debtor
(customer) accepts or rejects each request individually — the
FedNow/RTP "request for payment" flow. 与代扣协议（mandate）正交：
mandate 是长期有效的自动扣款授权，RfP 是逐笔请求、逐笔接受的
即时支付。

生命周期：`issued -> paid | rejected | expired`。`POST /rfp`
签发请求（creditor/debtor/amount_cents/currency/expires_at；
`id` 可选，缺省服务端生成；rfpID 即幂等键，重复签发返回原记录
`200`）；`POST /rfp/{id}/accept` 接受——授权与 payout 落账原子
完成（debtor -> creditor 的 transfer 走完整 `PostTransfer` 门控：
denylist/frozen/overdraft/daily-limit/period……；payout 落账失败时
RfP 保持 issued，错误原样返回）；`POST /rfp/{id}/reject` 拒绝。

语义：
- 接受前零分录、零 version bump、零哈希链：RfP 是纯结构态
  （hold 同惯例），只有 payout 落账才记账。
- 过期惰性失效（hold 同惯例）：`expires_at` 必填且必须在未来；
  过期后 accept/reject 一律 `422`；`ExpireRfPs` 显式清扫供运维
  观测。
- 接受前可修订条款（Go: `ledger.AmendRfP`，LG-363）：issued 态的
  金额/币种/到期日可原地改（`RfPAmendment` 指针字段，nil 不动；
  creditor/debtor 是请求身份、不可改）；过期的先惰性标 expired
  再报 `422`，已 paid/rejected 的修订报 `422`，非法合并值
  （非正金额、非 3 位大写币种、非未来到期日）报 `400` 且原记录
  不动；与现任三项全同为 no-op 不审计；修订记 `rfp_amended`
  （previous/current 三条款），零分录、零 version bump。
- payout transfer ID 确定性：`rfp/<id>/payout`，memo
  `rfp_of:<id>`（`GET /entries?memo=` 可检索）；重复 accept 重放
  原 receipt（`duplicate: true`）。
- 审计：`rfp_issued` / `rfp_accepted` / `rfp_paid` /
  `rfp_rejected` / `rfp_expired` / `rfp_amended` 进结构化审计链；`x-ledger-actor`
  透传操作员身份。
- 内存态：RfP 记录不进灾难恢复快照（payout 指令同惯例）——落账
  的 transfer 行在 journal 里，钱是安全的。
- `400` 字段非法；`404` 未知 RfP；`422` 已过期/非 issued 状态；
  accept 时 payout 被风控门控拦下按 `POST /transfers` 同口径映射
  （frozen `403`、overdraft/limit/period `422`）。

`GET /rfp` lists the registry — every request for payment sorted
by ID, as `{"rfps": [...]}` (empty is `[]`, never `null`). Four
optional filters narrow it, composing as an intersection:
`?status=` (one of `issued` / `paid` / `rejected` / `expired`,
matched against the effective status, so a lapsed-but-unswept
issued request matches `?status=expired`, never `?status=issued`;
any other value is `400` naming the enum), `?creditor=`,
`?debtor=`, and `?currency=` (exact, case-sensitive, no
normalization — an unknown creditor/debtor or a lowercase `usd`
is an empty list, never `400`). The read never sweeps: the stored
record keeps its issued status until the `ExpireRfPs` sweep marks
it. `GET /rfp/{id}` reads back one request as `{"rfp": {...}}`
(blank id `400`, unknown id `404`); it likewise never sweeps, so a
lapsed-but-unswept issued request reads back with the effective
`expired` status while the stored record stays `issued` until the
sweep marks it.

```bash
curl -s -X POST localhost:8080/rfp -H 'Content-Type: application/json' \
  -d '{"id":"rfp-1","creditor":"merchant","debtor":"customer","amount_cents":5000,"expires_at":"2030-01-01T00:00:00Z"}'
# 201 {"id":"rfp-1","status":"issued",...}
curl -s -X POST localhost:8080/rfp/rfp-1/accept -H 'Content-Type: application/json' -d '{}'
# 200 {"transfer_id":"rfp/rfp-1/payout",...}
curl -s 'localhost:8080/rfp?status=issued&debtor=customer'
```

Go: `ledger.CreateRfP` / `ledger.AcceptRfP` / `ledger.RejectRfP` /
`ledger.ExpireRfPs` / `ledger.GetRfP` / `ledger.ListRfPs` (with
`ListRfPsByStatus` / `ListRfPsByCreditor` / `ListRfPsByDebtor` /
`ListRfPsByCurrency` filters).

### What-if dry-run (`POST /entries/dry-run`, `POST /transfers/dry-run`, `POST /sweeps/dry-run`)

Answers "what would happen if I submitted this now?" without changing
anything. The request body is decoded exactly like the real endpoint, and
the ledger runs the **full** check sequence — field validation, idempotency
replay, frozen, overdraft, period, and daily-limit checks, plus fee
resolution and FX conversion for transfers, leg planning for sweeps —
against a private deep copy of its state, then discards the copy. Because
the simulation executes the same code path as the real call, the result
cannot drift from it.

A dry run that would succeed returns `200` with the balance and version
changes the real call would cause:

```bash
curl -X POST localhost:8080/entries/dry-run -d '{
  "debit_account": "cash", "credit_account": "equity", "amount_cents": 500
}'
# 200 {"would_succeed":true,"duplicate":false,
#      "version_before":0,"version_after":1,
#      "legs":[{"entry_id":"...","debit_account":"cash","credit_account":"equity",
#               "amount_cents":500,"currency":"USD",
#               "debit_balance_before_cents":0,"debit_balance_after_cents":500,
#               "credit_balance_before_cents":0,"credit_balance_after_cents":-500}]}
```

A dry run that would fail returns **the same status code the real call
would return** — `400` for bad fields, `403` for frozen accounts, `422`
for overdrafts, closed periods, and daily-limit breaches — so a client can
swap the `/dry-run` suffix for the real endpoint and keep its error
handling unchanged. Zero side effects either way: no journal row, no chain
link, no version bump, no idempotency-key registration, no audit event.
Idempotent replays are reported honestly (`"duplicate":true`, zero balance
movement), exactly what the real call would return.

The result is advisory: it describes the ledger at the instant the
simulation ran. A concurrent writer can change the outcome between the dry
run and the real submission, so the real call must still handle
rejections. Dry-run requests are counted in `ledger_dry_runs_total`.

### Fee estimation (`POST /transfers/fee-estimate`)

All-in cost quote before a transfer is submitted: the ledger's own fee
leg (explicit `fee_cents` or the tiered transfer fee policy — the tier
index and rate are disclosed), the FX dealing spread the desk would keep
(`fx_spread_cents`, in the settlement currency, bid/ask by `fx_side`),
and the corridor's flat correspondent-banking fee (`correspondent_cents`,
configured with `SetCorrespondentFee`; an unconfigured corridor estimates
zero, never a guess). `total_cents` is the source-currency all-in number:
fee + correspondent + spread converted back at the reference mid
(`fx_mid_num`/`fx_mid_den`, exactly disclosed).

Read-only by construction: no journal rows, no version bump, no
idempotency registration, no audit events, no hash-chain links. It is
the read-only twin of the fee/FX math `PostTransfer` runs — a missing
or expired FX rate rejects like the real submission (`422`), bad
fields reject as `400`. Risk gates (frozen, overdraft, daily limits,
periods, dual-control review) are not evaluated: this is a price quote,
not a submission preview — use `POST /transfers/dry-run` for the full
check sequence. Requests are counted in `ledger_fee_estimates_total`.

### Smart payment routing (`POST /routing/decide`)

Picks the settlement rail for a payment of an amount in a currency with
an optional deadline, under a routing strategy: `cost` (cheapest
feasible rail, the default), `speed` (fastest feasible rail), or
`deadline` (deadline is a hard filter, cheapest of the rails that
settle before it). The six rails of the closed vocabulary are
considered — `fednow`, `rtp`, `sepa`, `swift`, `gpi`, `ach` — each with
supported currencies, per-payment amount caps, expected settlement
duration, and an operator cost model (flat + bps), all overridable at
runtime with `SetRailConfig` (`RailConfig` reads the effective table;
`ResetRailConfig` restores the default). The default cost figures are
operator estimates, documented in the defaults table.

Every decision is written to the structured audit log as a
`routing_decision` event with the strategy, the request, the chosen
rail and reason, and the full per-rail feasibility list
(`currency-not-supported`, `amount-exceeds-cap`, `deadline-missed`).
The journal, version, balances and idempotency state are untouched:
routing decides, it never books. A routed transfer posts with
`Transfer.Rail` set, which opens the LG-185 SLA watch for its
settlement deadline. Requests are counted in
`ledger_routing_requests_total`; decisions in
`ledger_routing_decisions_total{rail,reason}` (a `422` still returns the
decision with the feasibility list, so the caller can see the blocking
constraint).

### `POST /accounts/{id}/freeze` and `POST /accounts/{id}/unfreeze`

Risk-control stop for an account (fintech wind-down / fraud hold). A frozen
account rejects every new `POST /entries` that names it as debit or credit
leg with `403`, while balance, snapshot, trial-balance, per-account
entries, chain verification, and the end-of-day reconcile keep working —
risk and reconciliation tooling can keep watching a stopped account.
Freezing is idempotent, never bumps the ledger version (balances are
unchanged by a freeze), and never touches the journal or the audit chain.

Ordering note: the frozen check runs *after* the idempotency-key replay
check. A key posted before the freeze still replays to its original entry
after the freeze (the replay books nothing new); only fresh bookings
through the frozen account are refused.

**Partial freeze (amount-level, not account-level):**
`FreezeAmount` / `FreezeAmountIn` freeze a specified amount of an
account's available funds while the rest keeps posting — unlike `Freeze`,
which stops the whole account, and unlike a dispute hold, which reserves
through the hold machinery with an expiry and a capture path (a partial
freeze has neither: it lasts until explicitly released and never settles
into a posting). The amount must fit inside available funds at freeze
time (over-available freezes fail closed with `422`); the frozen amount
deducts from `Available` exactly once, as its own term — it is never also
recorded as a hold, so the same reservation is never deducted twice
(a hold and a partial freeze on one account deduct as their sum).
`UnfreezeAmount` releases part of the frozen amount; releasing more than
is frozen is rejected (`422`) and releases nothing. A full `Unfreeze`
also clears any partial freeze on the account. For overdraft-protected
accounts, the frozen amount raises the posting floor: a posting that
would take the balance below the frozen amount is rejected
(`ErrPartialFreezeBlockedPosting`); unprotected accounts keep the sign
convention, with the freeze advisory for `Post` like a hold. Partial
freezes round-trip through disaster-recovery snapshots, appear on the
reconcile report (`partial_frozen`, sorted by account and currency),
and are audited (`partial_freeze` / `partial_freeze_released`).
A partial freeze can also carry an opt-in automatic-release deadline
(LG-225, `SetPartialFreezeExpiry(account, currency, expiresAt)`):
the deadline may only be set on a freeze that already exists, and a
past deadline is rejected with the freeze untouched. While a deadline
is set, `FreezeAmount` for that same (account, currency) is rejected
(`ErrPartialFreezeExpirySet`) — a pending release must never sweep up
funds frozen after the deadline was set — until the deadline releases
or is manually cleared (`ClearPartialFreezeExpiry`, which leaves the
frozen amount itself untouched). `ExpirePartialFreezes(now)` releases
every due freeze, restoring Available and auditing
`partial_freeze_expired` (distinct from a manual
`partial_freeze_released`); it bumps no version and posts nothing. A
partial release keeps the deadline for the remaining amount; a full
release (or a whole-account `Unfreeze`) clears it. A deadline can be
lengthened before it lapses (LG-230, `ExtendPartialFreezeExpiry(account,
currency, newExpiresAt)`): only a pair that already carries a deadline
may be extended — a freeze with no deadline is rejected, so an extension
never invents one — and the new deadline must be strictly later than
the current one and in the future, so an extension only lengthens,
never shortens, a reservation. The frozen amount is unchanged, the
`FreezeAmount` gate stays in place while the (extended) deadline is
pending, and the extension is audited as
`partial_freeze_expiry_extended`; the sweep reads the live deadline,
so an extended freeze releases only at its new deadline. The deadline
round-trips through snapshots on the `partial_frozen` row
(`expires_at`) and is disclosed on the reconcile report. The frozen
amount itself can be revised in place to a new absolute value
(`AmendPartialFreezeAmount(account, currency, newAmountCents)`):
only a pair that already carries a freeze may be amended, zero
clears the record, a negative amount is rejected, an increase
must fit the available-before-partial funds while a decrease is
always safe, and a pair carrying a deadline refuses amendment
(`ErrPartialFreezeExpirySet`); the posting gate and `Available`
read the live amount, and the revision is audited as
`partial_freeze_amount_amended`. HTTP:
`POST /accounts/{id}/partial-freeze` and `POST
/accounts/{id}/partial-unfreeze` with `{"amount_cents", "currency"?}`;
`GET /accounts/{id}/balance` reports `partial_frozen_cents`.

```bash
curl -s -X POST localhost:8080/accounts/cash/freeze
# {"account":"cash","frozen":true}
curl -s -X POST localhost:8080/accounts/cash/unfreeze
# {"account":"cash","frozen":false}
```

A freeze can be *timed*: pass `{"until": "<RFC3339>"}` to schedule the
freeze to lift automatically at that time (`ledger.FreezeUntil`).
A zero/absent `until` is a manual freeze, exactly as before; a non-future
timestamp is rejected with `400`. When the deadline passes, the freeze is
released either lazily — every write path (`POST /entries`, transfers,
batches, reversals, holds) checks for expired timed freezes before its
frozen gate — or by the background freeze sweeper
(`LEDGER_FREEZE_SWEEP_INTERVAL`, Go duration string; unset/disabled by
default), or an explicit `ExpireFrozenAccounts` call. Every automatic
release is recorded as a `frozen_auto_released` structured audit event
and counted by `ledger_freeze_auto_releases_total` on `GET /metrics`.
The sweeper's scan cadence itself can be retuned at runtime in place
(LG-319, `FreezeSweeper.SetInterval` / `SetIntervalCtx`, no restart):
the interval only decides how often the table is scanned — it never
moves any account's `frozenUntil` deadline (that is what LG-229's
`ExtendFreezeUntil` is for) — and a revision never silently disables
the worker (a non-positive interval is rejected, unlike the
startup-time "non-positive disables" reading).
A manual `Freeze` clears any scheduled deadline, so a manual freeze never
auto-releases; timed-freeze deadlines round-trip through snapshots.
A timed freeze's deadline can be lengthened before it lapses
(LG-229, `ExtendFreezeUntil(account, newUntil)`): only a freeze that
already carries a deadline may be extended — manual freezes are rejected —
and the new deadline must be strictly later than the current one and in
the future, so an extension only lengthens, never shortens, a stop.
The frozen state itself is unchanged, the version is not bumped, and the
extension is audited as `freeze_until_extended`; the lazy release and
the sweeper read the live deadline, so an extended freeze survives
sweeps up to its new deadline and releases after it.

```bash
curl -s -X POST localhost:8080/accounts/cash/freeze \
  -H 'Content-Type: application/json' -d '{"until":"2026-10-12T08:00:00Z"}'
# {"account":"cash","frozen":true,"auto_unfreeze_at":"2026-10-12T08:00:00Z"}
```

### `POST /accounts/{id}/suspend` and `POST /accounts/{id}/resume`

Reversible operational pause for an account (fintech investigation hold /
maintenance window). A suspended account rejects every write path that
would book a new journal entry through it — posts, batches, transfers
(principal, fee, and split legs), FX transfers, reversals, holds and
captures, sweeps, merges, closing and revaluation entries, term-deposit
opens, allocations, rule-derived legs, and the system postings
(accruals, dividends, dormancy fees) — with `403`, while balance,
snapshot, trial-balance, per-account entries, chain verification, and
the end-of-day reconcile keep working. Suspending is idempotent (a
repeat returns the original record with `already_suspended: true` and
emits nothing new), never bumps the ledger version, and records a
`suspend`/`resume` structured audit event plus an
`account_suspended`/`account_resumed` outbox event.

Suspension is orthogonal to the frozen risk-control stop and the
terminal close: the three states can stack, and the gate order is
closed → frozen → suspended, so a frozen-and-suspended account still
reports the frozen `403` it reported before. New suspensions are
counted by `ledger_account_suspends_total` on `GET /metrics`;
suspended rejections by `ledger_suspended_rejections_total`; the
reconcile report lists them under `suspended_accounts`. Suspension
records round-trip through snapshots.

```bash
curl -s -X POST localhost:8080/accounts/cash/suspend
# {"account":"cash","suspended":true,"already_suspended":false,"suspended_at":"2026-10-18T06:55:00Z"}
curl -s -X POST localhost:8080/accounts/cash/resume
# {"account":"cash","suspended":false,"resumed":true}
```

**Operator attribution (`x-ledger-actor`).** Every operator action —
freeze/unfreeze, suspend/resume, transfer-review approve/reject, account
close/reopen, period close/reopen — records *who* invoked it in the audit event's `actor`
field. Send the operator identity as the `x-ledger-actor` request header;
it defaults to `"system"` when absent (overlong values or control
characters are rejected with `400`). In-process ledger callers use the
`Ctx` variants (`FreezeCtx`, `ApproveTransferReviewCtx`,
`CloseAccountCtx`, …) or `ledger.ContextWithActor`; plain calls keep the
entrypoint name as before. The actor is sealed into the audit hash chain
like every other field, so forging or editing it breaks chain
verification — but it is pure metadata: it never enters balance math,
version bumps, journal entries, or snapshots.

The reconcile report lists frozen accounts (`frozen_accounts`), annotates
timed freezes with their deadline (`frozen_account_auto_unfreeze_at`),
and each trial balance carries a `frozen` flag, so the day-end job shows
which accounts were stopped.

### `POST /accounts/{id}/close` — account lifecycle close

The terminal lifecycle state of an account (Go: `ledger.CloseAccount`,
`ledger.IsClosed`). Where the freeze above is a *reversible* risk-control
stop, closing is a lifecycle stop lifted only by an explicit reopen
(`ledger.ReopenAccount`, LG-362): there is no silent unclose. A closed account
rejects every write path that would book a new journal entry through it —
`POST /entries`, batches, transfers (principal *and* fee legs), FX
transfers, reversals, sweeps, merges, holds and hold captures, closing
entries, revaluation entries, and journal-rule derived legs — with
`403` (`ledger.ErrAccountClosed`, counted separately as
`ledger_closed_rejections_total`). Reads are unaffected by design:
balance, snapshot, trial-balance, per-account entries, chain verification,
and reconcile keep working, so risk and reconciliation tooling can keep
watching a closed account forever.

```bash
curl -s -X POST localhost:8080/accounts/cash/close
# {"account":"cash","closed":true,"already_closed":false,"closed_at":"2026-10-12T05:56:05Z","cascade":false}
```

Closing is idempotent: re-closing returns the original closure record
(`already_closed: true`) instead of an error, mirroring the idempotency
replay contract — an operator retry after a crash never creates a second
record. The idempotency-key replay check also runs *before* the closed
gate, so a key posted before the closure still replays to its original
entry (the replay books nothing new). Closing never bumps the ledger
version (balances are unchanged) and never touches the journal or the
audit chain; it is recorded as an `account_close` structured audit event
plus one `account_closed` outbox event per closed account, and closures
round-trip through snapshots (a disaster-recovery restore must not
silently reopen closed accounts). The trial balance carries a `closed`
flag and the reconcile report lists `closed_accounts`.

With `{"cascade": true}`, the close propagates to the whole sub-account
subtree (`POST /accounts/{id}/parent` hierarchy) in the same call — the
merchant-offboarding path; each member gets its own closure record with
the same `closed_at`.

Reopening (`ledger.ReopenAccount`, `ReopenAccountCtx`) restores the write
paths immediately — a reopened account accepts new postings at once, and
reopening a never-closed or unknown account is a no-op (`wasClosed:
false`, no audit event). With `cascade: true` the whole subtree reopens;
with `false` only the root reopens and independently closed descendants
stay closed. A reopen is audited as `account_reopen` (with the original
`closed_at`, `reopened_at`, and `cascade`) plus one `account_reopened`
outbox event per reopened account; it bumps no version, books nothing,
and never resurrects postings rejected while the account was closed.
Freeze and dormancy are orthogonal: reopening a frozen account leaves it
frozen, and reopening a dormant account leaves the dormancy mark in place.

### Dormant accounts (Go API: `DetectDormant` / `ReactivateAccount` / `IsDormant` / `ChargeDormancyFee`)

The inactive-account lifecycle marking (fintech compliance). Dormancy is
a *state marking*, not fund control — it is orthogonal to the freeze
above: freezing is a reversible risk-control stop on fund movement,
dormancy marks that the account itself has gone quiet. Marking never
freezes funds, never touches balances, totals, the ledger version, or the
audit chain; it is structural config (like the frozen-account list) and
round-trips through snapshots.

```go
// Mark every account with no journal activity in the last 30 days.
report, err := l.DetectDormant(30)
// report.Marked: the newly marked accounts, sorted, each with
// {account, marked_at, last_activity}. Already-dormant accounts are
// left alone; accounts with no journal history are never marked.
l.IsDormant("old-customer") // true
// Lift the stop (audited as dormant_reactivated).
l.ReactivateAccount("old-customer")
```

`GET /dormant-accounts` (LG-607) lists every account currently marked
dormant in a `{"dormant_accounts": [...]}` envelope, sorted by account,
each row `{account, marked_at, last_activity}` (empty is `[]`, never
null), so an operator can see who is marked without probing accounts
one by one after a rejected booking. It is a pure read: it never runs
`DetectDormant` (a quiet but unmarked account stays unmarked), never
reactivates, charges, or escheats, and there is no lazy clearing — a
system adjusting entry posting through a dormant account leaves the
mark in place until `ReactivateAccount` clears it.

A dormant account rejects operator `Post` and `Transfer` bookings with
`ledger.ErrAccountDormant` until reactivated. The gate sits after the
idempotency replay check (a replay of a pre-dormancy key still returns
its original entry) and before the frozen check — lifecycle stops
(closed, dormant) precede risk-control stops. Reads are unaffected.
Each marking and reactivation is a structured audit event
(`dormant_marked` / `dormant_reactivated`); only transfers' own legs
(From/To) are gated, not system-routed fee legs.

The opt-in monthly inactivity fee follows the accrual convention:

```go
// Deterministic ID "dormant-fee/<account>/<YYYY-MM>": re-charging the
// same month replays (duplicate == true). capCents caps the cumulative
// net fee (zero disables); reversible via the generic ReverseEntry.
l.ChargeDormancyFee("old-customer", "fee-income", 500, asof, capCents)
l.DormancyFeeTotal("old-customer", "fee-income", since, until)
```

The fee is an ordinary journal entry (own chain link, version bump) that
runs the full `Post` gate order but never fires journal rules nor
enters dual-control review. It deliberately skips the dormant-account
stop itself — the fee exists to charge dormant accounts — posting
through the same system path as accruals and dividends, which likewise
keep posting through dormant accounts.

#### Escheatment (Go API: `EscheatDormant` / `ReverseEscheatment`)

The compliance end of the dormancy lifecycle: unclaimed-property sweep.
`EscheatDormant(thresholdDays, escheatAccount)` scans the dormant set
(`DetectDormant` must have run first — unmarked accounts are never
swept) and, for every dormant account whose last activity is strictly
older than `thresholdDays` days, books one entry per (account, currency)
with a positive balance — credit the dormant account, debit the escheat
account — for the full balance, then freezes the swept account so no
further writes land on it.

```go
// Sweep every account dormant 365+ days into the unclaimed-property account.
report, err := l.EscheatDormant(365, "unclaimed-property")
// report.Escheated: [{account, currency, amount_cents, entry_id, ...}]
// report.Skipped: positive balances that could not be swept, with reasons
// (frozen account, gate rejection). Zero/negative balances are out of scope.
```

Entry IDs are deterministic —
`escheat/<account>/<currency>/<YYYY-MM-DD>` — so the idempotency key is
(account, currency, day). Each entry is a full journal row (own
audit-chain link, version bump, memo `escheat`), each swept account gets
an `escheat` audit event plus the `freeze` audit, and `Reconcile`
discloses every sweep in `escheats` (recovered from the journaled rows,
with a `reversed` flag). A mistaken sweep is undone with
`ReverseEscheatment(escheatID, asof)`: it books the mirror entry under
`<escheat ID>/reversal` and unfreezes the account — the original entry
is never deleted, the audit chain stays append-only, and the dormant
mark stays (the money is back but the account is still quiet).

#### Bad-debt write-off (Go API: `WriteOff`)

The accounting end of the receivables lifecycle: an uncollectible
receivable leaves the books instead of lingering as an asset the
balance sheet pretends is real. `WriteOff(receivableAccount,
amountCents, currency, reason)` books one atomic journal entry —
debit the configured bad-debt expense account, credit the
receivable account — for exactly the written-off amount, with the
reason journaled as the entry's memo. No cash moves: this is not a
payment, and it is not a reversal — the original sale entry stays
journaled, and the write-off entry is the auditable record that the
receivable was abandoned.

```go
// Expense a receivable nobody will ever pay.
l.SetBadDebtExpenseAccount("bad-debt-expense")
posted, dup, err := l.WriteOff("receivable-acme", 40000, "USD",
    "invoice INV-9 uncollectible after 180 days")
// posted: debit bad-debt-expense 40000, credit receivable-acme 40000.
// receivable-acme's USD balance drops by exactly 40000.
```

The expense account is ledger-wide configured (like the ECL
expense account): with none configured, `WriteOff` is fail-closed
rather than expensing into an unconfigured account. Entry IDs are
deterministic —
`writeoff/<account>/<currency>/<amount>/<reason-hash>` — so a
retried write-off replays the original entry instead of expensing
twice, including when the receivable's balance has since fallen
below the amount. A write-off can never exceed the receivable's
current balance in that currency: expensing more than is owed would
drive the receivable negative and invent a liability the books never
had. A partial write-off is the normal case — write off what is
uncollectible, leave the collectible remainder — and a second
write-off for the remainder is a new entry with its own reason. The
reason is mandatory: a write-off without a stated reason is
unauditable. Each write-off is a full journal row (own audit-chain
link, version bump) audited as `writeoff` with the post-write-off
receivable balance in the details, and the configured expense
account survives disaster-recovery snapshots. Orthogonal to
escheatment above: escheatment sweeps dormant accounts' balances to
the state and freezes the account; write-off expenses an
uncollectible receivable and leaves the account open.

#### Bad-debt write-off recovery (Go API: `RecoverWriteOff` / `RecoverWriteOffFor`, LG-219)

The other end of the receivables lifecycle: a receivable written
off as uncollectible sometimes pays after all, and that cash is
real income — but it is not a payment of the receivable, which
was already expensed and removed. `RecoverWriteOff(account,
amountCents, currency)` books one atomic journal entry — debit
the configured cash account, credit the configured bad-debt
recovery income account — and touches neither the original sale
nor the write-off row: the written-off receivable's balance never
moves, so recovery can never resurrect an asset the books already
abandoned.

```go
// Cash arrives for a receivable already written off.
l.SetWriteOffRecoveryConfig(ledger.WriteOffRecoveryConfig{
    CashAccount: "cash-operating",
    RecoveryIncomeAccount: "bad-debt-recovery-income",
})
posted, dup, err := l.RecoverWriteOff("receivable-acme", 25000, "USD")
// posted: debit cash-operating 25000, credit bad-debt-recovery-income 25000.
// receivable-acme's USD balance is unchanged; only cash and recovery income move.
```

The cap is cumulative and read off the journal: a single recovery
may never exceed total written off for that (account, currency)
minus total already recovered, so partial recoveries drain a pool
that can never be over-drawn, and a recovery against an account
with nothing written off fails closed. Entry IDs are deterministic
— `writeoff-recovery/<account>/<currency>/<writeoff-id>/<seq>`
— and are also the idempotency keys, so repeating an ID replays
the original entry instead of booking cash twice, including after
the pool is exhausted. `RecoverWriteOff` derives both components
from the journal (the latest write-off's reason hash, the next
sequence number); `RecoverWriteOffFor` takes them from the caller
to anchor a recovery to one specific write-off. Booking is
fail-closed without configured, distinct accounts, and accounts
equal to the receivable account are refused — crediting income
into the receivable itself would restore its balance by the back
door. Each recovery posts through the system path, so a frozen or
denylisted booking account refuses it through the full Post gate
and books nothing, and every recovery is a full journal row (own
audit-chain link, version bump) audited as `writeoff_recovery`
with the recovered total and the remaining written-off balance.
Orthogonal to write-off above: that expenses an uncollectible
receivable out of the books, this books cash back in after the
fact. The pool itself is readable over HTTP:
`GET /accounts/{id}/write-off-recovery?currency=` (LG-616) returns
`{account, currency, written_off_cents, recovered_cents,
remaining_cents}` for one receivable account — the recovery cap's
pre-check surface — with `?currency=` defaulting to the ledger
default currency (case-insensitive). An account never written off
in that currency reads back 200 with all three figures zero, not
404: the totals are journal-derived, so an empty pool is a real
answer. The read is purely read-only — it never writes off,
recovers, or changes the recovery configuration.

#### Client-money segregation (Go API: `MarkClientMoneyAccount` / `UnmarkClientMoneyAccount` / `SegregationReport`, LG-220)

Client-money protection (payment fintech): some accounts hold
money that belongs to customers, not to the operator, and that
money must never mix with the operator's own funds.
`MarkClientMoneyAccount(account)` opts an account into the
client-money class; every other account is own money by default.
A movement between the two classes — in either direction, via
`Post` or `PostTransfer` (including split, batch, forward, and
cross-currency transfers) — is rejected fail-closed with
`ErrClientMoneySegregationViolation` and zero side effects: no
journal row, no balance change, no version bump. Same-class
movements keep working. `UnmarkClientMoneyAccount` is the
symmetric opt-out: it moves no money, it only reclassifies the
account for future movements. Both operations are audited
(`client_money_marked` / `client_money_unmarked`) and do not bump
the journal version. The gate is orthogonal to freeze, suspend,
and close: those are account state gates that stop all movement,
this is a fund-ownership gate, and the state gates keep their
precedence (a frozen account still reports `ErrAccountFrozen`).
`SegregationReport()` lists every marked account's balance per
currency with per-currency totals, and asserts a zero segregation
gap: required segregated funds (the marked accounts' balances)
against the same total recomputed independently from the journal
rows, so the report reconciles the segregated pool with the books.

```go
l.MarkClientMoneyAccount("client-acme") // opt in; own accounts stay unmarked
// client-acme -> operating: rejected, ErrClientMoneySegregationViolation, nothing booked.
// client-acme -> client-beta: allowed, both marked.
report := l.SegregationReport() // per-account balances, per-currency totals, GapZero == true
l.UnmarkClientMoneyAccount("client-acme") // symmetric opt-out, audited, moves no money
```

Marks are in-memory only and do not round-trip through
disaster-recovery snapshots (the operator re-marks on restore);
the journaled rows and audit events are the durable record.

### Period close (`POST /periods/{id}/close` / `POST /periods/{id}/reopen`)

Accounting-period lock for month-end close (fintech compliance). A period
is a UTC calendar month (`"YYYY-MM"`); closing it locks the books for that
month: every journal-writing operation — `POST /entries`,
`POST /entries/batch`, `POST /transfers`, `POST /sweeps`, `POST /merges`,
hold capture — rejects an entry whose timestamp falls in the closed month
with `422` (`ErrPeriodClosed`). A posting dated in any open month keeps
working, and reads (balances, snapshots, trial balances, the audit chain,
reconcile) are unaffected — a closed month is final, not invisible.

Closing is idempotent, and reopening a never-closed period is a no-op.
Neither bumps the ledger version (no money moves), but both are recorded
in the structured audit log's hash chain (`period_close` / `period_reopen`
events) so the lock action itself is tamper-evident. Replays are exempt:
an idempotency key posted before the close still replays to its original
entry after the close, because the replay books nothing new — the same
replay-first ordering as frozen accounts. The close applies to the entry's
timestamp, not the account, so backdated postings into a closed month are
rejected while current-month traffic continues.

```bash
curl -s -X POST localhost:8080/periods/2025-05/close
# {"period":"2025-05","closed":true}
# ... POST /entries with a May timestamp now returns 422 ...
curl -s -X POST localhost:8080/periods/2025-05/reopen
# {"period":"2025-05","closed":false}
```

The reconcile report lists the locked periods (`closed_periods`), and
period locks survive disaster-recovery snapshots like the frozen-account
list — a restore never silently reopens a closed month.

#### Closing entries (`POST /periods/{id}/close?closing=true`)

The standard period-end close: with `?closing=true`, closing the period
first books closing entries that zero the period's profit-and-loss
accounts into a retained-earnings account, then locks the month. The P&L
set and the retained-earnings account are opt-in structural config (the
chart-of-accounts types are a separate, optional control — see "Chart of
accounts" below):

```bash
curl -s -X PUT localhost:8080/closing-accounts \
  -d '{"pl_accounts":["revenue","expenses"],"retained_earnings":"retained"}'
curl -s -X POST 'localhost:8080/periods/2026-09/close?closing=true'
# {"period":"2026-09","closed":true,"closing":true,"entries":[...]}
```

Each (P&L account, currency) with a non-zero balance books one entry —
debit-normal balances (expenses) post `{debit: retained, credit:
account}`, credit-normal balances (revenue) post `{debit: account,
credit: retained}` — dated at the next month's first instant
(`2026-10-01T00:00:00Z`), so the locked month's books stay final and the
new month opens with zeroed P&L accounts. Entry IDs are deterministic
(`2026-09/closing/revenue/USD`) and each carries the memo
`closing:2026-09`, so closes are idempotent and closing entries are
queryable via `GET /entries?memo=closing:2026-09`.

Closing entries are ordinary journal entries: they append audit-chain
links, bump the version, and are covered by `VerifyAccountingEquation`
and the reconcile report like any other posting. Two deliberate
differences from `POST`: they do not fire the opt-in journal rules
engine (derived business legs must not attach to a mechanical close),
and they are never routed into dual-control review. Every entry clears
the normal gate order (frozen → overdraft → daily limit → next-month
period gate); the first failing gate aborts the whole close and the
period **stays open** — never a silent half-close. Closing without
configured accounts fails `400` (`ErrClosingNotConfigured`); re-closing
an already-closed period is a no-op. The mapping survives
disaster-recovery snapshots, and the close is recorded in the audit
chain (`period_close` with closing details).

#### Close preflight (`POST /periods/{id}/preflight`, `?preflight_clean=true`)

The period lock is cheap and idempotent — which made it easy to
discover, *after* locking, that the month still had a pending
dual-control review, an unexpired hold, an unsettled FX forward, or a
receivable at dunning level L3. The preflight scan answers "what would
block a clean close?" before anything locks:

- **Blockers** (refuse a gated close): `pending_reviews`,
  `active_holds`, `booked_forwards`, `dunning_level3`. Lapsed forwards
  do not count — expiry *is* cancellation.
- **Warnings** (smells, not refusals): `empty_period` (no journal rows
  dated in the month), `no_closing_accounts` (a `?closing=true` close
  would fail).

The scan is pure read — one RLock, no version bump, no journal rows, no
audit events — so it is safe to run as a readiness probe. With
`?preflight_clean=true` on the close, any blocker refuses the close with
`422` (`ErrPeriodPreflightBlocked`): the period stays open and nothing
is recorded, and the refusal is audit-logged (`period_preflight_blocked`).
The gate is off by default — `POST /periods/{id}/close` behaves exactly
as before — and it also applies to the `?closing=true` path (refused
before booking anything). `ledger_period_preflight_runs_total` counts
the probe calls.

```bash
curl -s -X POST localhost:8080/periods/2026-09/preflight
# {"period":"2026-09","blockers":[...],"warnings":[...],"clean":false}
curl -s -X POST 'localhost:8080/periods/2026-09/close?preflight_clean=true'
# 422 {"error":"ledger: period close blocked by preflight findings: 1 blocker(s), first: pending_reviews"}
```

#### Period auto-close plans (`POST /periods/{id}/auto-close`, `.../auto-close/cancel`, `GET /periods/auto-close`)

Month-end compliance without an operator at the terminal at midnight: a
plan registers a period to close at a scheduled UTC instant, and the
background worker fires it through the same close path as `POST
/periods/{id}/close` — identical gates, identical audit events:

```bash
curl -s -X POST localhost:8080/periods/2026-09/auto-close \
  -d '{"at":"2026-10-01T00:00:00Z","closing":true}'
# 201 {"period":"2026-09","close_at":"2026-10-01T00:00:00Z","with_closing":true,"status":"pending"}
curl -s -X POST localhost:8080/periods/2026-09/auto-close/cancel
# 200 {"period":"2026-09","status":"cancelled"}
curl -s localhost:8080/periods/2026-09/auto-close   # one plan
curl -s localhost:8080/periods/auto-close            # all plans, sorted
curl -s 'localhost:8080/periods/auto-close?status=failed'  # one status only
```

The list takes an optional `?status=` filter — `pending`, `executed`,
`cancelled`, or `failed` — so the month-end operator can pull just the
failed queue (each plan carries its `failure_reason`) or what is still
pending, in the same period order; an unknown status is a `400` naming
the four values, and a valid status with no plans is `{"plans": []}`.

With `"closing":true` the fired close books the LG-48 closing entries;
without it the plan just locks the period. The close instant must be in
the future; only one pending plan per period is allowed (a duplicate is
`409`, a missing plan is `404`). A failed fire — the same gates that
fail a manual close (frozen account, overdraft, unconfigured closing
accounts, next month closed) — marks the plan `failed` with the reason,
audits `period_autoclose_failed`, and **keeps the period open**: a failed
plan is never retried by the sweeper, so the operator closes the month
by hand after fixing the gate. Every transition (`scheduled`,
`cancelled`, `executed`, `failed`) lands in the structured audit chain,
and plans round-trip through disaster-recovery snapshots, so a restore
never silently cancels a month-end close. The worker is opt-in via
`LEDGER_PERIOD_AUTOCLOSE_INTERVAL` (see [Environment](#running));
`ledger_period_autocloses_total` counts fired plans, executed and
failed. The scan interval is revisable at runtime without restarting
the server: `PeriodAutoCloseSweeper.SetInterval(d)` (and the
`SetIntervalCtx` variant for operator attribution) moves the live
cadence in place — the same goroutine keeps ticking, plans and
counters untouched — and the new interval governs from the next tick
(a tick already in flight runs to completion). A non-positive
interval is rejected with `ErrInvalidPeriodAutoCloseSweepInterval`
and the live interval untouched; a revision identical to the live
interval is a no-op with no audit. Each revision is audited as
`period_autoclose_sweep_interval_retuned` (previous/current sweep
interval in milliseconds). The interval only decides how often the
plan table is scanned — each plan's `CloseAt` still decides when it
becomes due — and a revision is not carried by snapshots: a restart
restores the env value.

### Idempotency key registry query (`GET /idempotency-keys`)

Every journal-writing operation keeps its own idempotency namespace, and
an operator chasing "why did my retry return a duplicate?" currently has
to guess which one the key landed in. This endpoint is the read-only
cross-namespace listing: the key, its namespace, what it maps to (an
operation ID — never a payload or an amount), and when it expires under
the idempotency TTL:

```bash
curl -s 'localhost:8080/idempotency-keys?namespace=transfers&limit=50'
# {"keys":[{"namespace":"transfers","key":"op-2026-10-001",
#           "maps_to":"tx-2026-001","expires_at":"2026-10-21T13:00:00Z"},...],
#  "count":1}
```

`?prefix=` filters keys by prefix, `?namespace=` restricts to one
namespace (unknown names fail `400` and the response names the valid
ones), `?limit=` bounds the result (default 100, capped at 1000). The
listing is operator tooling: it requires the operator API-key scope even
though it is a `GET` (`read:ledger` keys are refused when API-key auth
is enabled), and it never exposes business payloads — amounts,
accounts, and memo text are not in the response.

The lazy sweep that evicts expired keys is throttled by one interval
shared with the monthly-spend, large-tx-report, and daily-outflow
bucket sweeps: `SetKeyPruneInterval` (LG-349) revises it live (default
1m; a non-positive interval is rejected, since 0 would make every `Post`
full-scan the key table). The new interval governs the next lazy check;
the revision itself evicts nothing, resets no last-prune timestamp, and
never changes the TTL (LG-242) — only how often dead keys are swept.
Audited as `key_prune_interval_retuned`; a restart restores 1m.

### Overdraft protection

Per-account guard against negative balances (fintech risk control —
customer cash accounts that must never go negative). Enable it with the
`LEDGER_NO_OVERDRAFT_ACCOUNTS` environment variable (comma-separated
account IDs) or the `ledger.WithOverdraftProtection` / 
`EnableOverdraftProtection` API. A `POST /entries` that would take a
protected credit (payer) account's balance below zero is rejected with
`422`; draining the account to exactly zero is allowed.

Protection is opt-in per account on purpose: internal accounts (suspense,
revenue, settlement) routinely carry negative balances under this
ledger's sign convention, so a blanket rule would break ordinary
bookkeeping. Check order inside `Post`: field validation → idempotency
replay → frozen (`403`) → overdraft (`422`). Like frozen rejections, an
overdraft rejection books nothing — no journal row, no chain link, no
version bump — and reads (balance, snapshot, trial balance, reconcile)
keep working. The reconcile report lists protected accounts
(`overdraft_protected_accounts`) and each trial balance carries an
`overdraft_protected` flag.

```bash
LEDGER_NO_OVERDRAFT_ACCOUNTS="cust-123,cust-456" ./ledger-api-go
curl -s -X POST localhost:8080/entries \
  -d '{"debit_account":"cash","credit_account":"cust-123","amount_cents":1000}'
# 422 {"error":"ledger: posting would overdraw a protected account"}
```

### KYC/尽调状态门控 (Go API: `SetKyc` / `GetKyc` / `ExpireKyc` / `SetKycThreshold`)

Per-account KYC (know-your-customer / 尽调) profiles gate the posting
paths — a fintech compliance control for counterparty due diligence.
Each profile carries a status (`unverified` / `pending` / `verified` /
`expired`), an optional risk tier, and optional verification/expiry
timestamps.

Gate policy: an account whose profile is **expired** blocks *all* new
`POST /entries` / `POST /transfers` through it (`422`), whatever the
amount — a lapsed KYC means the ledger no longer knows the
counterparty, so the account is stopped until re-verified. An account
with **no profile** (or an `unverified` / `pending` profile) is rejected
only when the posting amount exceeds the ledger's opt-in KYC threshold
(`SetKycThreshold`, cents; `0` disables the threshold gate, the
default) — small-value activity may proceed while a review is pending,
but material amounts need a verified counterparty.

Check order inside `Post`: field validation → idempotency replay →
frozen (`403`) → overdraft (`422`) → **KYC (`422`)** → daily limit →
budget → period. Like the other risk controls, a KYC rejection books
nothing, and idempotent replays return the original entry instead of
failing (the replay books nothing new). Expiry is lazy: every write
path sweeps lapsed profiles before the gate, and `POST /kyc/expire`
runs the same sweep explicitly (the scheduled "到期复核").

```bash
curl -s -X POST localhost:8080/accounts/acme/kyc \
  -d '{"status":"verified","risk_tier":"low","expires_at":"2027-01-01T00:00:00Z"}'
curl -s localhost:8080/accounts/acme/kyc          # query the profile
curl -s -X POST localhost:8080/kyc/expire         # {"expired": N}
```

The reconcile report discloses the KYC position (`kyc`: threshold,
profile counts by state, expired accounts), profiles and the threshold
round-trip through disaster-recovery snapshots, and rejections are
counted on `ledger_kyc_rejections_total`.

### UBO/受益所有人登记与穿透 (Go API: `SetUbo` / `GetUbo` / `ResolveUbos` / `SetUboControlThreshold`)

Per-account beneficial-ownership declarations map who ultimately owns
the counterparty — orthogonal to KYC by construction: KYC identifies
the account holder (尽调, "who is the counterparty"), UBO maps the
ownership graph behind it ("who ultimately owns the counterparty").
Each declaration lists the account's direct owners as natural persons
(`kind: "person"`, terminal nodes) or legal entities (`kind: "entity"`,
penetrated through their own declarations), with each link's share in
basis points (1..10000, links per entity summing to at most 100%).

`GET /accounts/{id}/ubo/resolved` penetrates multi-layer chains down to
the ultimate natural persons and reports each one's effective share,
flagging the ones that reach the ledger-wide substantive-control
threshold (default 25% = 2500bp, tunable via `POST /ubo/threshold`).
A penetration that revisits an account is refused as a cycle
(`422`) — ownership graphs are DAGs — and an entity owner with no
declaration reports as unresolved rather than silently dropped.

Declarations never gate postings and never bump the journal version;
every change lands in the audit chain (`ubo_set` /
`ubo_threshold_set`), and declarations plus the threshold round-trip
through disaster-recovery snapshots.

```bash
curl -s -X POST localhost:8080/accounts/corp-a/ubo \
  -d '{"owners":[{"name":"Alice","kind":"person","share_bp":6000},{"name":"HoldCo","kind":"entity","share_bp":4000}]}'
curl -s localhost:8080/accounts/corp-a/ubo/resolved   # penetration report
curl -s -X POST localhost:8080/ubo/threshold -d '{"threshold_bp":5000}'
```

Go: `ledger.SetUbo(account, owners)`,
`ledger.ResolveUbos(account)` → `UboResolution{Owners []ResolvedUbo{EffectiveBP, Controlling, Unresolved}}`.

### Chart of accounts (Go API: `RegisterAccountType`)

Opt-in five-category classification — `asset`, `liability`, `equity`,
`revenue`, `expense` — with posting-direction enforcement on
`POST /entries`, `POST /entries/batch`, and their dry-run twins. The
debit leg must name an asset or expense account (a debit increases them)
and the credit leg a liability, equity, or revenue account (a credit
increases them); a reverse-direction posting is rejected with `422`
(`ErrAccountDirectionMismatch`) and books nothing — no journal row, no
chain link, no version bump.

```go
l.RegisterAccountType("cash", ledger.AccountTypeAsset)
l.RegisterAccountType("loan", ledger.AccountTypeLiability)
// debit loan / credit cash now fails: debiting a liability is the
// reverse direction.
```

Unregistered accounts skip the check entirely, so a ledger that never
registers anything posts exactly as before. Contra and clearing accounts
that legitimately book both directions — a payable credited by accruals
and debited by their reversals, an FX clearing account, suspense —
should stay unregistered or use dedicated contra accounts: this is the
strict statement-account control accounting software applies, not a
blanket double-entry rule.

Ordering: the direction check runs after the idempotency replay check
and before the frozen check — a key posted before the account was
registered still replays to its original entry, because the replay books
nothing new. Registrations are structural config like the frozen-account
list: they don't bump the journal version and they survive
disaster-recovery snapshots (a tampered type fails the import instead of
installing a classification that could never have been created). Each
trial balance carries an `account_type` field, the reconcile report
aggregates per-category books in `account_type_totals` (sorted by type
and currency — total assets, total liabilities, and so on), and
`GET /metrics` exposes `ledger_chart_direction_rejections_total`.

### Accruals (Go API: `AccrueInterest` / `AccrueFee` / `AccruedTotal` / `ReverseAccrual`)

Systematic adjusting entries for interest and fees (fintech month-end
accruals). One entry per (kind, expense account, payable account, UTC
calendar day): debit the expense account, credit the payable account.
Entry IDs are deterministic —
`accrual/<kind>/<expense>/<payable>/<YYYY-MM-DD>` — so re-running a day's
accrual is idempotent: the second call returns the original entry and
books nothing new.

```go
// Daily interest at 5%/yr on a $10,000 principal: floor(1000000*500/10000/365).
l.AccrueInterest("interest-expense", "interest-payable", 1000000, 500, asof, capCents)
// A fixed fee accrual of exactly 2500 cents.
l.AccrueFee("fee-expense", "fee-payable", 2500, asof, capCents)
// Cumulative net accrual for the triple, over a time window.
l.AccruedTotal("fee-expense", "fee-payable", ledger.AccrualKindFee, since, until)
// Reverse one accrual: books the mirror entry under "<accrual ID>/reversal".
l.ReverseAccrual(accrualID, asof)
```

`capCents` caps the cumulative net accrual: a run that would push the
total over the cap is rejected with `ErrAccrualCapExceeded` and books
nothing (zero disables capping; the cap check and the post run under the
same write lock, so concurrent accruals cannot both slip past it).
`ReverseAccrual` admits exactly one reversal per accrual — reversing
twice returns the existing reversal — and `AccruedTotal` is net of
reversals.

#### Tiered deposit rates (Go API: `SetInterestTiers` / `AccrueInterestTiered`)

Real deposit products price balance bands differently — the first
$10,000 at 5.00%/yr, the next at 3.00%/yr. `SetInterestTiers` installs
that ladder (first band must start at 0, minima strictly ascending,
rates 1–10000 bps); `AccrueInterestTiered` then books one day's
interest as the per-band sum of
`floor(band_principal * rateBps / 10000 / 365)` — overflow-safe integer
math, no floats anywhere.

```go
l.SetInterestTiers([]ledger.InterestTier{
    {MinCents: 0, RateBps: 500},         // 5.00%/yr on the first $10,000
    {MinCents: 1_000_000, RateBps: 300}, // 3.00%/yr above that
})
// $15,000 principal: 136 + 41 = 177 cents for the day.
l.AccrueInterestTiered("interest-expense", "interest-payable", 1_500_000, asof, capCents)
```

Tiered accruals are their own accrual kind (`interest-tier`): entry IDs
`accrual/interest-tier/<expense>/<payable>/<date>`, memo
`accrual:interest-tier`, queryable via
`AccruedTotal(..., ledger.AccrualKindInterestTiered)` and reversible
via `ReverseAccrual`. The table is structural config — setting it does
not bump the version, every change is audited as `interest_tiers_set`
/ `interest_tiers_cleared`, and it round-trips through snapshots.
Clearing the table (empty slice) returns tiered accrual to "not
configured". Negative principals are rejected — overdraft balances
price through `AccrueOverdraftInterest`, not deposit bands.

Accruals are ordinary journal entries — own audit-chain link, version
bump, covered by `VerifyAccountingEquation` and `Reconcile` — with two
deliberate differences, mirroring the closing-entries design: they never
fire the journal rules engine (system adjustments must not cascade
operator-configured rules) and never enter dual-control review. They
otherwise run the full `Post` gate order (validation, idempotency
replay, chart direction, frozen, overdraft, daily-limit, period). The
memo `accrual:<kind>` makes accrual rows discoverable via
`GET /entries?memo=accrual:fee`.

Note the chart interaction: accruals debit an expense and credit a
liability — the normal direction under a registered chart — but their
reversals debit the liability, which a strict chart rejects with
`ErrAccountDirectionMismatch`. Reversing against a registered chart must
route through a dedicated contra account; accounts that book reversals
stay unregistered.

#### Interest capitalization (Go API: `CapitalizeInterest`)

The compound-interest step: moves the outstanding accrued interest for
an `(interest, expense, payable)` triple into the principal account —
debit the interest payable, credit the principal — so the next accrual
round prices off the larger principal. The entry is an ordinary journal
row (own audit-chain link, version bump, full `Post` gates, no rules
cascade, no dual-control — like accruals) and emits an
`interest_capitalized` audit event. The entry ID is deterministic —
`accrual-capitalization/interest/<expense>/<payable>/<principal>/<YYYY-MM-DD>` —
so re-running the day's capitalization is idempotent. `AccruedTotal`
nets out capitalized amounts: after capitalization the triple's
outstanding total is zero, and capitalizing frees cap room for new
accruals. Reversing a capitalization (`ReverseAccrual` accepts
capitalization IDs) restores the payable and the total. Capitalizing a
triple with zero outstanding accrual is rejected with
`ErrNothingToCapitalize`; unlike the daily accruals, capitalization is
not subject to the business-day gate — it is a period-end adjustment.

```go
// Move 3 days of accrued interest into the loan principal.
l.CapitalizeInterest("interest-expense", "interest-payable", "loan-principal", asof)
```

#### Overdraft interest (Go API: `AccrueOverdraftInterest`)

Prices a negative balance: one entry per (account, currency, UTC calendar
day) — debit the interest expense account, credit the interest payable
account — for `floor(principal * rateBps / 10000 / 365)` cents, where
`principal` is the day's overdrawn amount. The charged account is not a
journal leg (accrual convention); its negative balance is only read to
size the charge. The entry ID is deterministic —
`accrual/overdraft-interest/<account>/<currency>/<YYYY-MM-DD>` — so the
idempotency key is (account, currency, day): re-running the day returns
the original entry.

```go
// 10%/yr on a -$10,000 USD balance: floor(1000000*1000/10000/365) = 273c.
// compound=true adds previously accrued (unreversed) interest to the
// principal: end-of-day compounding without a capitalization entry.
l.AccrueOverdraftInterest("borrower", "od-interest-expense", "od-interest-payable", "USD", 1000, false, asof)
```

A non-negative balance is rejected with `ErrAccountNotOverdrawn`; a dust
charge that rounds to zero books nothing (`ErrNonPositiveAmount`).
Overdraft protection does not block the charge — protection guards the
account's own postings, and this entry never touches it. The entry is an
ordinary journal row (own audit-chain link, version bump, full `Post`
gates, no rules cascade, no dual-control, dormant stop skipped) with the
memo `accrual:overdraft-interest`, reversible via `ReverseAccrual`.

#### Funds transfer pricing (Go API: `SetFtpCurve` / `SetFtpAccounts` / `FtpRateBps` / `FtpPreview` / `ChargeFtp`)

Internal funding priced like a market: business units with a funding
shortfall pay the treasury pool for funding; units with surplus funding
get paid by the pool. One annualized rate curve per currency —
`(tenorMonths, rateBps)` buckets, e.g. `{{1, 100}, {12, 500}}` —
with linear interpolation between buckets and flat clamping outside the
curve. `ChargeFtp` books one entry per (account, currency, tenor, UTC
day): debit the FTP expense / credit the pool for a gap (positive
`gapCents`), debit the pool / credit the FTP revenue for a surplus
(negative) — the entry ID `ftp/<currency>/<account>/<tenor>/<YYYY-MM-DD>`
makes the day's charge idempotent. `FtpPreview` prices with zero side
effects. Curves are versioned (every `SetFtpCurve` bumps the version,
stamps `SetAt`, and emits an `ftp_curve_set` audit event — the version
on each charge names the curve that priced it), and curves plus the
internal counterparties (`WithFtpAccounts`) round-trip through
snapshots. The counterparties can be revised at runtime with
`SetFtpAccounts` (or `SetFtpAccountsCtx` for operator attribution):
the new triple governs later previews and charges only, already-booked
charges keep their legs, an invalid triple is rejected with
`ErrInvalidFtpAccounts` and leaves the old triple untouched, there is
no way to clear the accounts (the zero triple fails validation, so an
unconfigured ledger stays fail-closed), and revising to the current
triple is a no-op with no audit event. A real revision is structural
config — no version bump, no journal entry, no outbox event — and lands
one `ftp_accounts_amended` audit event carrying the previous and new
pool/expense/revenue accounts. Charges are system adjusting entries: full `Post` gates, own
audit-chain link, no rules cascade, no dual-control. The charge is
`floor(|gap| * rateBps / 10000 * tenorMonths / 12)` cents, overflow-safe;
a dust charge that rounds to zero books nothing. `Reconcile` discloses
per-currency `ftp_totals` (cost/revenue/charges, journal-derived so the
section can never disagree with the books) and `ftp_curve_versions`.

`GET /ftp-curves` (LG-576) lists every configured curve sorted by
currency (tenor points, version, and last-set time included) in a
`{"ftp_curves": [...]}` envelope, with a `?currency=` filter; it is
a pure read that never prices or books a charge — `SetFtpCurve`,
`FtpPreview`, and `ChargeFtp` stay on the Go API.

```go
l := ledger.New(ledger.WithFtpAccounts(ledger.FtpAccounts{
    PoolAccount: "treasury-pool", ExpenseAccount: "ftp-expense", RevenueAccount: "ftp-revenue",
}))
l.SetFtpCurve("USD", []ledger.FtpTenorPoint{{TenorMonths: 1, RateBps: 100}, {TenorMonths: 12, RateBps: 500}})
l.FtpPreview("bu-lending", "USD", 12, 1_200_000) // read-only price
l.ChargeFtp("bu-lending", "USD", 12, 1_200_000, asof) // books 60000c: debit ftp-expense / credit treasury-pool
```

### Fixed-asset depreciation (`GET /fixed-assets/{id}`; registration and booking on the Go API: `RegisterFixedAsset` / `Depreciate`)

Systematic monthly amortization of capitalized assets — the complement
of accruals (accruals pre-accrue expenses; depreciation amortizes
capitalized assets). One entry per (asset, UTC calendar month): debit
the depreciation expense account, credit the accumulated depreciation
(contra-asset) account. Entry IDs are deterministic —
`depr/<assetID>/<YYYY-MM>` — so re-running a month's depreciation is
idempotent: the second call returns the original entry and books nothing
new.

```go
l.RegisterFixedAsset(ledger.FixedAsset{
    ID: "srv-001", Account: "fixed-assets:servers",
    CostCents: 1_200_000, Currency: "USD", SalvageCents: 0,
    UsefulLifeMonths: 36, Method: ledger.DepreciationStraightLine,
})
// Books 33333c for March 2026: debit depr-expense / credit accum-depr.
l.Depreciate("srv-001", "depr-expense", "accum-depr", asof)
// Net depreciation booked to date (reversals net out).
l.AccumulatedDepreciation("srv-001")
```

Two methods: `straight-line` (`floor((cost-salvage)/months)` per month,
trued up in the final month so the lifetime total is exact) and
`double-declining` (`floor(bookValue*2/months)` against the declining
book value). The charge is capped at the remaining depreciable base —
depreciation never takes the book value below salvage — and a fully
depreciated asset books nothing (empty entry, nil error). Depreciation
entries are ordinary journal rows (own audit-chain link, version bump,
full `Post` gates, covered by `VerifyAccountingEquation` and
`Reconcile`) with two deliberate exceptions, mirroring accruals: they
never fire the journal rules engine and never enter dual-control review.
The memo `depreciation:<method>` makes rows discoverable via
`GET /entries?memo=depreciation:straight-line`. One asset's master record plus its
accumulated depreciation and remaining depreciable base
(cost − salvage − accumulated, exactly 0 once fully depreciated)
reads back over HTTP at `GET /fixed-assets/{id}` (404 for an
unregistered ID) — the month-end pre-check before booking or
amending; registration, `Depreciate`, and the `AmendFixedAsset*`
revisions stay on the Go API. Reversing a month with
`ReverseEntry` nets against it in `AccumulatedDepreciation`, so the
month can be corrected and re-run. The asset register is in-memory
structural config — re-register assets after a disaster-recovery
restore (the booked entries themselves round-trip as ordinary rows).
Useful life is revisable in place with `AmendFixedAssetUsefulLife`
(LG-268): the new life governs from the next `Depreciate`
(straight-line `base/new-life`, double-declining
`bookValue*2/new-life`, still capped at the remaining base, so a life
shortened below the months already booked converges exactly to
salvage); booked months are never recomputed, a fully depreciated
asset rejects the revision with `ErrFixedAssetFullyDepreciated`, and
the change is audited as `fixed_asset_useful_life_amended`. Salvage
value is revisable in place with `AmendFixedAssetSalvageValue`
(LG-269): the new salvage governs from the next `Depreciate`
(straight-line `(cost-new salvage)/life`, double-declining still
capped at the new remaining base, so the lifetime total converges
exactly to the new salvage); a revision that leaves no future
depreciation under the new salvage is rejected with
`ErrFixedAssetFullyDepreciated`, while lowering the salvage can
reopen a fully depreciated asset (the gate is evaluated against the
post-amendment base), and the change is audited as
`fixed_asset_salvage_amended`. Depreciation method is revisable in
place with `AmendFixedAssetDepreciationMethod` (LG-270): the new
method governs from the next `Depreciate` (straight-line
`base/life`, double-declining `bookValue*2/life`, still capped at
the remaining base with the dust true-up, so the schedule converges
exactly to salvage in either direction); months already booked keep
their old-method amounts and are never restated, a fully
depreciated asset rejects the revision with
`ErrFixedAssetFullyDepreciated`, an invalid method is rejected with
`ErrInvalidDepreciationMethod` leaving the original method
untouched, and the change is audited as
`fixed_asset_method_amended`. Capitalized cost is revisable in place
with `AmendFixedAssetCost` (LG-341): only before the first
depreciation month is posted — an asset with any month posted
rejects the revision with `ErrFixedAssetDepreciationPosted`
(following the installment `PostedPeriods == 0` precedent, so a
booked-then-reversed month still counts, since the month was posted);
the new cost must be positive and above the salvage (otherwise
`ErrInvalidAssetCost` / `ErrInvalidSalvage`, original cost untouched);
the new cost governs from the next `Depreciate` (straight-line
`(new cost-salvage)/life`, double-declining `bookValue*2/life`), and
the change is audited as `fixed_asset_cost_amended`. No `Ctx`
variant: the fixed-asset module has none (LG-264 precedent), like
LG-268/269/270.

### Business-day calendar (LG-95)

A configurable holiday calendar for interest accrual and settlement
(fintech). Weekend days (default Saturday/Sunday — e.g. Friday/Saturday
in some regions) plus a custom holiday table of UTC dates:

```bash
LEDGER_BUSINESS_DAY_WEEKEND="Fri,Sat" LEDGER_BUSINESS_DAY_HOLIDAYS="2026-01-01,2026-10-01"
```

The calendar drives three opt-in behaviors:

- **Accruals skip non-business days** — `LEDGER_ACCRUAL_BUSINESS_DAYS_ONLY=1`
  (or `WithAccrualBusinessDaysOnly(true)` / `SetAccrualBusinessDaysOnly`):
  `AccrueInterest`, `AccrueFee`, and `AccrueTermInterest` reject a
  non-business-day `asof` with `ErrNotBusinessDay` instead of booking.
  Interest accrues per business day, not per calendar day. Off by
  default (backward compatible).
- **Schedules fire on a business-day cadence** — `"business_day_cadence":
  true` on `POST /transfer-schedules`: after firing, `next_run_at`
  advances T+N business days (N = interval in whole days) instead of a
  fixed duration, so payroll/settlement runs never land on a holiday.
- **Term deposits settle maturity on business days** —
  `"business_day_maturity": true` on `POST /term-deposits`: a `MaturesAt`
  landing on a non-business day moves to the next business day at open
  time; the stored date is the contractual one.

The calendar carries a version counter bumped on every change
(`SetBusinessDayCalendar` / `AddHoliday` / `RemoveHoliday`; changes are
audited), and both the table and the version round-trip through
disaster-recovery snapshots. Go API: `IsBusinessDay`, `NextBusinessDay`,
`PrevBusinessDay`, `AddBusinessDays`, `BusinessDayCalendar`,
`BusinessDayCalendarVersion`.

### Dividend declaration (Go API: `DeclareDividend` / `Dividends`)

Corporate-action dividend bookings (fintech corporate actions). One
double-entry row per shareholder: debit the retained-earnings pool,
credit the holder, for `floor(total * sharesBps / 10000)` cents each —
the dust remainder lands on the first holder, so the declared total is
always fully distributed and the books stay balanced. Shares must sum to
exactly 10000 bps.

```go
r, err := l.DeclareDividend("retained-earnings", 1000000, "USD",
    []ledger.DividendHolder{
        {Account: "holder-a", SharesBps: 6000},
        {Account: "holder-b", SharesBps: 4000},
    }, recordDate)
// r.DividendID == "dividend/retained-earnings/2026-10-15"
// r.Payouts[i].EntryID == "dividend/retained-earnings/2026-10-15/<i>"
// List every declared dividend, sorted by dividend ID:
l.Dividends()
```

The declaration is idempotent by construction: the dividend ID is
deterministic — `dividend/<pool>/<YYYY-MM-DD>` (recordDate, UTC) — and
each holder's row carries `<dividendID>/<index>`. Re-running a
declaration replays the original rows (`Duplicate == true`) instead of
double-booking; a declaration interrupted by a failed leg is resumable —
the retry skips the rows already journaled and books the rest. The
record-date shareholding snapshot is tamper-evident: the holder table
(account, sharesBps) is journaled (the share rides in the memo
`dividend:<bps>bps`) and the audit-chain hash covers every journaled
field, so a later-changed holder table cannot silently replace a
declared dividend.

Each leg runs the full `Post` gate order (validation, idempotency
replay, chart direction, frozen, overdraft, daily-limit, budget,
period) but, like accruals, never fires the journal rules engine and
never enters dual-control review: dividends are system-generated
corporate actions. Dividend legs post through the system path, so the
dormant-account stop does not apply — paying a declared dividend to a
dormant holder is the corporation's action, not operator activity.
Every leg is an ordinary journal entry — own
audit-chain link, version bump, entry_posted outbox event — and
`Reconcile` discloses every declared dividend (pool, record date,
total, per-holder payouts) in its `dividends` section.

Voiding a declaration (LG-360): `VoidDividend(dividendID, actor)`
reverses every leg through `ReverseEntry` — deterministic
`<leg>/reversal` IDs, full `Post` gate order per leg — netting the
declaration to zero while leaving the original legs and their
reversals in the journal. The void is atomic: every leg is first
validated against a dry-run twin, so a rejection on any leg (frozen
holder, overdraft on the way back, daily limit, closed period)
aborts the whole void with zero records. Re-voiding returns the
original receipt with `Duplicate == true` and books nothing;
re-declaring the same (pool, recordDate) still replays the original
receipt — the void does not release the declaration ID. `Dividends()`
and `Reconcile` carry the void marker (`VoidedAt`) on fully reversed
declarations, and the void is audited as `dividend_voided`. Voiding
reverses only the journaled legs; it does not claw money back from
holders already paid out.

`GET /dividends` (LG-577) lists every declared dividend sorted by
dividend ID (pool, total, currency, record date, per-holder payouts,
and `voided_at` on fully reversed declarations) in a
`{"dividends": [...]}` envelope, with `?currency=`, `?pool=`, and
`?voided=true|false` filters that intersect (any other `voided`
value is 400); it is a pure read that never declares or voids —
`DeclareDividend` and `VoidDividend` stay on the Go API.

`GET /client-money/accounts` (LG-578) lists the sorted IDs of
every account carrying the client-money mark in an
`{"accounts": [...]}` envelope (empty is `[]`, never 404);
account IDs only, no balances, and it is a pure read that never
marks or unmarks — `MarkClientMoneyAccount` and
`UnmarkClientMoneyAccount` stay on the Go API.

`GET /client-money/segregation-report` (LG-606) returns the
segregation report in a `{"segregation_report": {...}}`
envelope: per-(account, currency) client-money balances
(sorted by account, then currency), per-currency totals
(`client_money_cents`, `required_cents`, `segregated_cents`
recomputed independently from the journal rows, and
`gap_cents`), and `gap_zero`. An empty report is 200 with
`accounts` and `totals` as `[]` and `gap_zero: true`. A marked
account with no balance or postings contributes no `accounts`
row — the marked-account inventory itself is
`GET /client-money/accounts` above. It is a pure read that
never marks or unmarks an account.

### Journal rules (`PUT /rules/{id}` / `DELETE /rules/{id}` / `GET /rules`)

Opt-in automatic journaling: rules that match raw journal postings on
debit account, credit account, currency, and amount range, and auto-append
derived journal legs — the classic payment-fintech automations (tax
withholding on a revenue posting, a platform service fee on a merchant
payout). Rules are off by default; each rule must be explicitly enabled.

A rule fires only after the principal entry clears the full `Post` check
order (validation → idempotency replay → frozen → overdraft → daily-limit
→ period). Each derived leg is a full journal entry — its own audit-chain
link, deterministic ID `<entry ID>/rule/<rule ID>/<leg index>`, memo
`rule:<rule ID>:<label>` — and re-runs the risk gates in the same order,
with overdraft and daily-limit evaluated on the aggregate outflow per
credit account (principal + derived legs, like a transfer's fee leg). A
leg that fails any gate rejects the whole `Post`; the commit is atomic
across principal and derived legs, and idempotent replays never re-fire
rules. Derived legs never re-trigger rules, so rule sets cannot cascade.
Illegal rules (empty ID, no legs, ambiguous or non-positive amounts, a
rate above 100% of the principal, impossible match bounds) are rejected
at construction with `400` and stored nothing.

Rule changes are structural config: they don't bump the journal version,
they're recorded in the structured audit log's hash chain (`rule_set` /
`rule_delete` events), and they round-trip through disaster-recovery
snapshots together with the rule-set mutation counter.

```bash
curl -s -X PUT localhost:8080/rules/tax-withholding \
  -d '{"enabled":true,"match_credit_account":"revenue","match_currency":"USD",
       "legs":[{"debit_account":"revenue","credit_account":"tax-payable",
                "rate_bps":800,"label":"withholding"}]}'
# {"rule":{...},"rule_version":1}
curl -s -X POST localhost:8080/entries \
  -d '{"debit_account":"cash","credit_account":"revenue","amount_cents":10000,"currency":"USD"}'
# 201 — books the principal plus an 800-cent withholding leg to tax-payable
curl -s localhost:8080/rules
# {"rules":[{...}],"rule_version":1}
curl -s 'localhost:8080/rules?enabled=true'
# only the rules currently in effect; ?enabled=false lists the disabled
# ones, any other value is 400, and rule_version stays the full-set counter
curl -s -X DELETE localhost:8080/rules/tax-withholding
# {"deleted":true,"rule_version":2}
```

`GET /metrics` exposes `ledger_journal_rule_sets_total`,
`ledger_journal_rule_deletes_total`, and `ledger_journal_rule_legs_total`
(derived legs committed by the engine).

### Daily outflow limits

Per-account, per-currency cap on how much money may leave an account in
one UTC calendar day (fintech risk control — velocity limits on customer
cash-outs). Configure with the `LEDGER_DAILY_OUTFLOW_LIMITS` environment
variable or the `ledger.WithDailyLimit` / `SetDailyLimit` API. A
`POST /entries` whose credit (payer) leg would take the account's
cumulative outflow for the UTC day above the limit is rejected with
`422`; a `POST /transfers` counts the payer's total outflow (amount +
fee leg) against the same budget.

Outflow accumulates per UTC calendar day of each entry's own timestamp,
so the window rolls at UTC midnight and backdated entries count toward
their own day. Limits are opt-in per (account, currency); the check runs
last among the risk controls (after frozen and overdraft), idempotent
replays consume no budget, and a rejected posting books nothing. Setting
or clearing a limit is structural — no version bump — and visible to
audit tooling: each trial balance carries a `daily_limit_cents` field
(default currency) and the reconcile report lists every configured limit
(`daily_limits`). Rejections are counted in
`ledger_daily_limit_rejections_total`.

```bash
LEDGER_DAILY_OUTFLOW_LIMITS="cust-123:USD:100000" ./ledger-api-go
curl -s -X POST localhost:8080/entries \
  -d '{"debit_account":"cash","credit_account":"cust-123","amount_cents":100000}'
# 201 on the first $1000.00 of the UTC day, then:
# 422 {"error":"ledger: posting would exceed the account's daily outflow limit"}
```

**Subtree limits (hierarchy × daily limits).** A parent's limit constrains
its whole subtree's cumulative outflow for the UTC day — every descendant's
outflow counts against the parent's budget, and the parent's own postings
do too. Limits compose: a child's own limit and each ancestor's limit are
checked independently, the tighter one wins per posting, per currency.
`SetParent` and `SetDailyLimit` validate against today's already-booked
subtree outflow: linking a subtree under a parent whose limit it would
breach, or lowering a limit below the subtree's current usage, is rejected
with `422` (the rejected link is rolled back atomically). The reconcile
report's `subtree_limit_utilization` section lists every configured limit
with its subtree's booked outflow, utilization fraction, and account
count for the report day, so risk tooling can watch velocity-limit
pressure per hierarchy.

### Rolling velocity limits

Per-account, per-currency cap on money movement inside a sliding window
(fintech/AML risk control — burst detection on customer cash-outs). Where
the daily outflow limit above uses UTC-calendar-day buckets, velocity
limits watch a rolling window (e.g. `10m`, `24h`): within any window
ending at the posting's timestamp, the account's inflow and outflow are
each bounded by a posting count and a moved-amount cap. Either dimension
rejects with `422` (`ErrVelocityLimitExceeded`) before anything is booked.

Configure with the `LEDGER_VELOCITY_LIMITS` environment variable
(`"<account>:<currency>:<window>:<maxCount>:<maxAmountCents>[,...]"`,
e.g. `"cust-123:USD:10m:50:100000"`), the `ledger.WithVelocityLimit` /
`SetVelocityLimit` API, or `PUT /velocity-limits`. A non-positive
`max_count` / `max_amount_cents` disables that dimension; at least one
must be positive. Windows are capped at 30 days.

The check runs after the monthly spend budget and before the period gate
— the last of the account risk controls — on `POST /entries` (debit leg
counts toward inflow, credit leg toward outflow), `POST /transfers`
(payer's total outflow incl. fee, payee's inflow), and reversals. Every
committed journal row feeds the windows (batch, sweep, hold capture, FX
legs, and system postings included); idempotent replays consume no
budget. The three controls are orthogonal and compose: a posting must
clear the daily limit (UTC-day outflow), the velocity limit (sliding
window, count + amount, both directions), and the API-key rate limiter
(request rates).

Windows start when the limit is configured — history before that is not
backfilled, and only accounts with a configured limit accumulate events,
so memory stays bounded by the configured windows. The configuration
(not the windows) round-trips through disaster-recovery snapshots;
`GET /velocity-limits` lists limits (optional `?account=` / `?currency=`
filters, exact and case-sensitive with no currency normalization,
composing as an intersection; unknown values return an empty list),
`GET /velocity-limits/usage`
reports the current window usage, and the reconcile report lists every
configured limit (`velocity_limits`). Breaches land in the structured
audit log as `velocity_limit_breach` and are counted in
`ledger_velocity_limit_rejections_total`.

```bash
LEDGER_VELOCITY_LIMITS="cust-123:USD:10m:50:100000" ./ledger-api-go
curl -s -X PUT localhost:8080/velocity-limits \
  -d '{"account":"cust-123","currency":"USD","window":"10m","max_count":50,"max_amount_cents":100000}'
# 200 {"account":"cust-123","currency":"USD","window":"10m0s","max_count":50,"max_amount_cents":100000}
curl -s localhost:8080/velocity-limits/usage?account=cust-123\&direction=outflow
# {"account":"cust-123","currency":"USD","direction":"outflow","window":"10m0s",...,"count":0,"amount_cents":0}
```

### Monthly spend budgets

Per-account, per-currency cap on how much money an account may spend in
one UTC calendar month (fintech risk control — accounting-period spend
control, the counterpart to the daily velocity limit above). Configure
with the `LEDGER_MONTHLY_SPEND_BUDGETS` environment variable or the
`ledger.WithAccountBudget` / `SetAccountBudget` API. A `POST /entries`
whose credit (payer) leg would take the account's cumulative spend for
the UTC month above the budget is rejected with `422`; `POST /transfers`
counts the payer's total outflow (amount + fee leg, source currency for
FX transfers), `POST /entries/batch` every entry's credit leg,
`POST /sweeps` every source leg, and `POST /holds/{id}/capture` the hold
account's settlement leg.

Spend accumulates per UTC calendar month of each entry's own timestamp,
so the window rolls at the UTC month boundary and backdated entries
count toward their own month. Budgets are opt-in per (account,
currency); the check runs after the daily outflow limit among the risk
controls, idempotent replays consume no budget, and a rejected posting
books nothing. The daily limit and the monthly budget are orthogonal —
a rolling outflow window and an accounting-period control — and a posting
must clear both. Spend reserved by pending dual-control reviews counts
in the month's used figure from review creation (the freeze is atomic,
covering funds, daily limit, and budget together); approval settles
against the already-reserved budget. Setting or clearing a budget is
structural — no version bump — and visible to audit tooling: the change
lands in the structured audit log (`budget_set` / `budget_cleared`),
each trial balance carries a `budget_cents` field (default currency),
and the reconcile report's `budget_utilization` section lists every
configured budget with its limit, booked spend, and utilization fraction
for the report month. Rejections are counted in
`ledger_budget_rejections_total`. `POST /entries/dry-run`,
`/transfers/dry-run`, and `/sweeps/dry-run` preview the budget impact:
the response's `budget_impact` rows show each affected budget's used
spend before and after the simulated posting.

Budget pace prediction (`ledger.BudgetPace`) linearly extrapolates each
budget's booked month-to-date spend over the elapsed share of the UTC
month and reports the projected month-end spend with a pace-alert flag.
The alert is advisory — it never blocks a posting — and fires once per
(account, currency, month) as a `budget_pace_alert` audit event, counted
in `ledger_budget_pace_alerts_total`; the alert ratio is configurable via
`SetBudgetPaceAlertRatio` (default 1.0, i.e. alert when the trajectory
would spend the full budget). The reconcile report's `budget_pace`
section discloses every budget's pace without firing alerts (Reconcile is
read-only; the explicit `BudgetPace` call is the alert entry point).

`GET /accounts/{id}/budget` reads one account's budget usage back:
`?currency=` defaults to the ledger default currency (case-insensitive,
malformed code `400`) and `?month=YYYY-MM` to the current UTC month
(malformed month `400`); an account with no budget in that currency is
`404`. The response `{account, currency, month, budget_cents,
spent_cents, remaining_cents}` counts spend reserved by pending
dual-control reviews in `spent_cents`, and `remaining_cents` is
unclamped (negative when a historical month's spend exceeds a
since-lowered budget). The read is pure — it sets/clears nothing and
fires no pace alert.

```bash
LEDGER_MONTHLY_SPEND_BUDGETS="cust-123:USD:500000" ./ledger-api-go
curl -s -X POST localhost:8080/entries \
  -d '{"debit_account":"cash","credit_account":"cust-123","amount_cents":500000}'
# 201 on the first $5000.00 of the UTC month, then:
# 422 {"error":"ledger: posting would exceed the account's monthly spend budget"}
```

### Cost allocation rules (`GET /allocation-rules`; Go API: `SetAllocationRule` / `AllocateCost`)

Month-end cost allocation for payment fintech: a shared expense (a
platform fee, a processing bill) booked against one expense account is
split across cost centers in fixed proportions. Register a rule with
`SetAllocationRule` — a source account plus targets with basis-point
weights summing to exactly 10000 — then `AllocateCost(ruleID, amount,
currency)` posts one double-entry leg per target (debit cost center,
credit source) in a single atomic commit for the current UTC calendar
month.

Shares are `floor(amount * bps / 10000)` computed overflow-safe, and the
dust remainder lands on the first target so the legs always sum to the
full amount. An amount so small that a target's share computes to zero
cents rejects the whole allocation (`ErrAllocationDustLeg`) — unlike
journal-rule dust legs, an allocation must cover the whole amount, so a
dropped leg would break the books.

The legs walk the full `Post` gate order — validation, denylist,
chart direction, closed/frozen, overdraft, daily-limit, monthly-budget,
period gate — with intra-allocation aggregate simulation, and commit
atomically: one failing leg rejects the whole allocation and records
nothing. Two things deliberately do not happen: journal rules never
fire on allocation legs (system postings must not cascade through
operator-configured rules, like accruals), and dual-control review never
engages (review is a `PostTransfer` gate; allocations settle
immediately).

Idempotency is deterministic: one allocation per rule per UTC month,
keyed `alloc/<ruleID>/<YYYY-MM>`. A replay returns the original receipt
with `duplicate: true` and books nothing new; the receipt registry is
its own idempotency namespace expiring with the TTL, and the rules plus
the registry round-trip through disaster-recovery snapshots. Leg IDs
are deterministic (`alloc/<ruleID>/<YYYY-MM>/leg/<i>`) and carry a
memo of `alloc:<ruleID>`, so allocations are discoverable through
`GET /entries?memo=alloc:<ruleID>`.

```go
l.SetAllocationRule(ledger.AllocationRule{
    ID:     "platform-fee",
    Source: "fee-clearing",
    Targets: []ledger.AllocationTarget{
        {Account: "merchant-a", PctBps: 5000},
        {Account: "merchant-b", PctBps: 3000},
        {Account: "merchant-c", PctBps: 2000},
    },
})
receipt, dup, err := l.AllocateCost("platform-fee", 10000, "USD")
// 3 legs: merchant-a 5000 / merchant-b 3000 / merchant-c 2000,
// fee-clearing credited 10000 — atomic, or nothing.
```

Operators can inventory the registered rules over HTTP with
`GET /allocation-rules`: the envelope is
`{"allocation_rules": [...], "version": n}` — every rule sorted by
ID with its full targets, plus the rule-set mutation counter — and
an empty book is `[]`, never null. `?source=<account>` narrows to
rules whose source account matches exactly (an unknown source
returns an empty list, not a 404). The read is pure: it never
triggers `AllocateCost`, writes no audit event, and bumps no
version; rule registration and allocation themselves stay on the
Go API above. A single rule can be read back by ID with
`GET /allocation-rules/{id}`: the envelope is
`{"allocation_rule": {...}}` with the rule's source, description,
and full targets; the ID matches exactly after trimming
surrounding whitespace, a blank ID is a `400`, and an unknown ID
is a `404`. That read is pure too — no allocation, audit event, or
version bump.

### Sanctions/denylist screening (`POST /denylist`)

Opt-in sanctions/denylist: exact account IDs and prefix patterns whose
accounts may not move money (fintech compliance — sanctions screening on
every money movement). Manage with `POST /denylist` (`{"account": "<id>"}`
or `{"prefix": "<prefix>"}`), `GET /denylist` (optional
`?prefix=true|false` narrows the list to prefix patterns or exact
account IDs for kind-specific audit; any other value is `400`),
`DELETE /denylist/{value}`
(`?prefix=true` for patterns), and `POST /denylist/import` for loading a
sanctions feed in one atomic batch (already-listed rows are skipped, a
malformed row aborts the whole import). The operator identity comes from
the `x-ledger-actor` header and is recorded on the audit event and the
entry itself, like freeze/approve/close.

`POST /entries`, `POST /entries/batch`, `POST /transfers`, and
`POST /holds/{id}/capture` screen every leg against the list. A hit is
rejected with `422 {"error":"ledger: account is on the sanctions/denylist:
..."}`. Screening runs before the idempotency replay check — a sanctions
hit rejects even a replay, and the denied request leaves no idempotency
trace — and every rejection is recorded as a `denylist_rejected` audit
event, because the compliance trail must show the attempt, not just the
absence of a posting. Reads (balance, snapshot, trial balance, reconcile)
are unaffected, so compliance tooling can keep watching a denied account.
List changes are structural (no version bump) and round-trip through
disaster-recovery snapshots — a restore never silently lifts screening.
Rejections are counted in `ledger_denylist_rejections_total`.

```bash
curl -s -X POST localhost:8080/denylist \
  -H 'x-ledger-actor: ops-chen' -d '{"prefix":"ofac-sdn-"}'
curl -s -X POST localhost:8080/entries \
  -d '{"debit_account":"ofac-sdn-123","credit_account":"equity","amount_cents":100}'
# 422 {"error":"ledger: account is on the sanctions/denylist: account \"ofac-sdn-123\" matched denylist entry \"ofac-sdn-*\""}
```

### Transfer beneficiary allowlists (`PUT /accounts/{id}/allowlist`)

Opt-in per-payer gate on the beneficiary of a transfer: while a payer has
a list installed, `POST /transfers` only books transfers whose payee is on
the payer's list. The payment-domain shape is merchant payout control — a
marketplace's settlement account pays out only to its registered
sub-merchants, so a compromised payout service cannot exfiltrate funds to
an attacker's account. Orthogonal to the denylist above: the denylist
screens accounts money may never move through in either direction
(compliance), the allowlist limits who one payer may pay (risk control).

Manage with `PUT /accounts/{id}/allowlist`
(`{"beneficiaries": ["sub-merchant-a", "sub-merchant-b"]}`) and
`GET /accounts/{id}/allowlist`. An empty set disables the gate — a payer
with no list installed may pay anyone, exactly as before allowlists
existed. The gate runs between the frozen and overdraft checks of the
transfer check order (field validation → idempotency replay → ID conflict
→ frozen → allowlist → overdraft → commit), so an idempotent replay still
returns the original receipt and the frozen gate always runs first. Only
the principal leg's payee is screened — the fee leg's recipient is the
operator's own revenue account, not a business beneficiary, and is exempt.

A transfer to an unlisted payee is rejected with
`403 {"error":"ledger: transfer beneficiary is not on the payer's transfer
allowlist: payer \"...\" is not allowlisted to pay \"...\""}` and records
nothing: no journal rows, no chain links, no version bump. List changes are
structural (no version bump) and round-trip through disaster-recovery
snapshots — a restore never silently re-enables payouts to unlisted
beneficiaries. Rejections are counted in
`ledger_allowlist_rejections_total`.

```bash
curl -s -X PUT localhost:8080/accounts/settle-corp/allowlist \
  -H 'x-ledger-actor: ops-chen' -d '{"beneficiaries":["sub-merchant-a","sub-merchant-b"]}'
curl -s localhost:8080/accounts/settle-corp/allowlist
# 200 {"account":"settle-corp","allowlist_enabled":true,"beneficiaries":["sub-merchant-a","sub-merchant-b"]}
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"payout-1","from_account":"settle-corp","to_account":"attacker","amount_cents":100}'
# 403 {"error":"ledger: transfer beneficiary is not on the payer's transfer allowlist: ..."}
```

### Maker rebate tiers (Go API: `SetRebateTiers` / `RecordMakerTrade` / `SettleMakerRebates`)

A venue pays its liquidity providers (makers) back a slice of their
monthly maker volume: `SetRebateTiers` installs a rate ladder (first band
at zero, strictly ascending minima, rates 0–10000 bps — a 0 bps bottom
band is the normal shape, small makers earn nothing until they clear the
first threshold), the matching engine reports maker-side fills with
`RecordMakerTrade(maker, counterparty, amountCents, at)`, and
`SettleMakerRebates("YYYY-MM")` closes the month and returns the accrual
schedule (one quote per account with any recorded activity, sorted by
account). A month's rebate is `floor(volume * rateBps / 10000)` cents at
the single band the month's total volume lands in — a rate on the month's
volume, not band-by-band interest. Wash trades are excluded, not
rejected: a fill whose maker and counterparty are the same account never
adds to volume (an account cannot manufacture a higher tier by trading
with itself), and the quote discloses the excluded volume and trade
count. Settling is idempotent (a second call returns the stored schedule)
and closes the month to further fills (`ErrRebateMonthSettled`). This is
orthogonal to fee splits, which distribute a fee already charged; a
rebate returns money at cycle end, and the operator books the settled
payout through the ordinary transfer path (ledger transfers carry no
maker/taker side, so fills are reported, not hooked into `PostTransfer`).
Table changes and settlements are audited (`maker_rebate_tiers_set` /
`maker_rebate_settled`); the table and volumes are process-local
structural state, like the payee-verification policy, and do not bump
the journal version or round-trip through snapshots.

### Confirmation of payee (`expected_payee_name`)

Opt-in per-transfer payee-name check (UK-style confirmation of payee):
when `POST /transfers` carries `expected_payee_name`, the ledger compares
it against the payee account's registered holder name (set with
`SetAccountHolderName`, see the PII section) after the idempotency replay
check and VAN attribution, and audits the match tier — `exact`
(case-insensitive), `close` (within the configured fuzzy threshold,
default 0.8 normalized similarity — typos and transliteration wobble),
`no_match`, or `unverifiable` (no holder name registered). The tier is
disclosed on the receipt as `payee_match`. A `no_match` is rejected with
`422 {"error":"ledger: payee name does not match the expected name"}`
and records nothing — unless the requester sets `payee_name_confirmed`
(the out-of-band secondary confirmation: "I checked and this is the right
payee"), which books the transfer and audits the override. The policy is
tunable via `SetPayeeVerificationPolicy`: `OnNoMatch` `reject` (default)
or `audit` (book it, audit the mismatch), `OnUnverifiable` `audit`
(default) or `reject`, and the close-match threshold in (0, 1]. The gate
runs between the allowlist and overdraft checks (field validation →
idempotency replay → ID conflict → frozen → allowlist →
payee-verification → overdraft → commit), on the same-currency and
cross-currency paths; the split-transfer path skips it like it skips the
allowlist gate. Names never enter the audit trail or error strings — the
audit carries the accounts and the tier only. Rejections are counted in
`ledger_payee_mismatch_rejections_total`. `VerifyPayeeName` offers the
same check read-only (e.g. a payer UI pre-screen), and
`POST /transfers/dry-run` runs the full gate.

```bash
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"payout-1","from_account":"acme","to_account":"supplier","amount_cents":5000,"expected_payee_name":"Acme Supplies Ltd"}'
# 201 {"payee_match":"exact", ...}
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"payout-2","from_account":"acme","to_account":"supplier","amount_cents":5000,"expected_payee_name":"Evil Corp"}'
# 422 {"error":"ledger: payee name does not match the expected name: payee \"supplier\""}
```

### FATF travel rule (Go API: `Transfer.CrossBorder`, LG-196)

Opt-in per-transfer travel-rule check (FATF Recommendation 16) for
cross-border payments: when `Transfer.CrossBorder` is true,
`PostTransfer` verifies the originator/beneficiary information set
before booking — originator name + account + address or identifying
document (either one satisfies the third leg, supplied as
`TravelRuleOriginatorID`), beneficiary name + account. Originator and
beneficiary names are the payer/payee accounts' registered holder
names; an unregistered holder name counts as a missing field. The
completeness requirement is enforced fail-closed only strictly above
the configured threshold (`SetTravelRulePolicy`, default 100000 minor
units — USD 1000 for USD transfers; operators serving non-USD corridors
set the local equivalent): an above-threshold transfer with an
incomplete set is rejected with `ErrTravelRuleIncomplete` and books
nothing, while an at-or-below-threshold transfer books regardless and
the information already present travels with it. The outcome is
disclosed on the receipt as `travel_rule` (`complete`,
`above_threshold`). The gate runs between the confirmation-of-payee
and overdraft checks on both the same-currency and cross-currency
paths, and `POST /transfers/dry-run` runs it too. Audit events
(`travel_rule_checked`, `travel_rule_rejected`) and error strings
carry field names and the completeness/threshold conclusions only —
never a name, address, or identifier value. `CheckTravelRule` offers
the same assessment read-only (e.g. a payer UI pre-screen), and
`AssessTravelRule` is the pure function underneath. The check is
orthogonal to KYC (whether the holder's identity was verified) and to
the payment purpose code (what the payment is for).

### Positive pay check fraud prevention (Go API: `RegisterIssuedCheck`, LG-197)

Paper-check channel fraud control: the operator registers every check
it issues (`RegisterIssuedCheck`: account, check number, amount,
currency, payee, issue date — a duplicate account + number is refused
fail-closed), and each check presented for payment
(`PresentCheck`) is compared against its registered entry. A full
match (amount, currency, and payee after case/whitespace
normalization — exact, not fuzzy) clears for posting and marks the
entry cleared, so a re-presentment is idempotently cleared. An amount,
payee, or currency mismatch — or a check with no registered entry —
enters the exception queue as pending and must not be posted until a
human adjudicates it (`DecidePositivePayException`: `pay` approves it
for posting, so a later present returns cleared; `return` bounces it,
so a later present returns returned). Deciding a missing or
already-decided exception, or an unknown decision, is an error.
A stop-payment order (`StopIssuedCheck`, for a lost or stolen check)
marks a registered, uncleared check stopped: its presentment then enters
the exception queue with reason `stopped` instead of clearing — even on
a full field match — for the same human adjudication; stopping an
unregistered or already-cleared check is refused, and a duplicate stop
is a no-op. `ReleaseStopIssuedCheck` lifts the order and restores
ordinary comparison, but never silently clears an exception the stop
already produced.
Every step is audited (`positive_pay_issued`, `positive_pay_cleared`,
`positive_pay_exception`, `positive_pay_decision`, `positive_pay_stop`,
`positive_pay_stop_released`) with check number,
reason, and decision only — never the payee name. `GetPositivePayException`
and `ListPositivePayExceptions` (sorted by account, then number) read
the queue. The queue is also readable over HTTP:
`GET /positive-pay/exceptions` returns `{"exceptions": [...]}` sorted
by account, then number (empty is `[]`), each row carrying the full
presented check; `?status=pending|paid|returned` (anything else is
400) and `?account=` filter and intersect.
`GET /positive-pay/exceptions/{account}/{number}` reads back one
exception by its composite key (check numbers are only unique
within an account; both segments match exactly, leading zeros
included) as `{"exception": {...}}`, so a pair from an alert or
audit event can be confirmed directly — terminal `paid`/`returned`
exceptions stay readable, while an unknown pair is 404, including
a check that cleared normally and has no exception record (no
exception is not a resolved exception). The read is pure — no
adjudication, no audit event — and needs the default `read:ledger`
scope like the other operator GETs. This module books no journal entries itself: the caller
posts only cleared checks through the normal posting path. It is
orthogonal to mandate pre-authorization (an electronic-mandate hold,
not a paper-check presentment), and the register is process-local
operational state — the check-issuance system of record remains
authoritative and re-registers issued checks at startup.

### Payment-versus-payment bilateral settlement (Go API: `NewPvPSettlement`, LG-200)

Two-counterparty FX settlement without Herstatt risk: a PvP pair
swaps value in two different currencies, and neither leg may settle
without the other. `NewPvPSettlement` validates the pair up front
(two distinct leg IDs, two distinct payer accounts, two distinct
currencies, positive amounts — a same-currency pair is a plain
transfer, not PvP), then the settlement moves `created → held →
committed` or `→ rolled_back`. `Hold` freezes both legs before
either is posted; `Commit` takes one journal entry ID per leg and is
all-or-nothing — a missing, empty, or duplicated entry ID rejects
the whole commit and leaves the settlement held, so a partial commit
is never reported. `FailAndRollback` (or plain `Rollback`) releases
both holds together when either leg fails, and a terminal settlement
can never commit or roll back again. A committed settlement yields
one audit link per leg, each naming the other leg's journal entry,
so the pair of links is bidirectional and an auditor can walk from
either entry to its PvP counterpart. Audit links carry settlement,
leg, and entry IDs plus currency and amount only — never account
holder names or account IDs. This module books no journal entries
itself: the caller posts both legs through the normal posting path
after `Hold` and hands the resulting entry IDs to `Commit`, the
same boundary the positive-pay module keeps. It is orthogonal to
netting (a minimal transfer set for many obligations, not a
two-currency pair) and to the merchant end-of-day settlement view
(a report after the fact, not settlement execution).

### Large-transfer auto-split (Go API: `PostTransferSplit`)

When a transfer exceeds a per-transfer cap — a downstream rail's
single-transaction limit, for example — `PostTransferSplit` splits it
into multiple chunk postings that commit atomically (fintech
payout batching). The chunk size is the tighter of the opt-in cap
(`ledger.WithMaxTransferChunkCents`, or the `LEDGER_MAX_TRANSFER_CHUNK`
environment variable in cents) and the payer's daily outflow limit in
the transfer's currency: a transfer of $2,500 with a $1,000 cap books
three chunks of $1,000 / $1,000 / $500 as `<id>/chunk-0..2`. Any leg
failure — validation, ID conflict, frozen/closed account, overdraft,
daily-limit, closed period — rolls the whole split back with zero
records; readers never observe a half-posted split.

Each chunk is checked against the day's cumulative outflow budget in
commit order, so the daily limit stays a hard cap that chunking can
never circumvent. The payer's overdraft check runs against the total
outflow (amount + fee), since the split settles at once. Fees follow
the transfer-fee convention by default — computed once on the whole
amount, one `<id>/fee` leg — or per chunk with
`ledger.WithSplitFeePerChunk` (`<id>/chunk-<i>/fee` legs; an explicit
`FeeCents` is always charged once). Chunk entries carry idempotency
keys derived per (transfer, chunk) (`<key>/chunk-<i>`), and replaying
the transfer's key returns the whole receipt (`Duplicate: true`).
Splitting never bypasses dual-control review: a transfer meeting the
payer's review threshold is rejected with
`ErrSplitTransferNeedsReview` and belongs in `PostTransfer`'s review
flow. Cross-currency splits convert each chunk at the transfer's one
rate (floored per chunk; the receipt discloses the summed conversion)
with every leg keeping its single currency. The chunking config
round-trips through disaster-recovery snapshots.

The cap itself can be revised at runtime without rebuilding the
ledger: `ledger.SetMaxTransferChunkCents` (or the `Ctx` twin, which
attributes the audit event to the operator via `ContextWithActor`)
installs a new cap in place, and only transfers posted after the call
are chunked under it — splits already committed keep their journaled
chunks, and a replayed idempotency key returns the original receipt.
A negative cap is rejected with `ErrInvalidMaxTransferChunkCents`
and the previous cap is left untouched (a runtime revision never
silently normalizes, unlike the construction option, which panics);
zero disables chunking, and amending to the current cap is a silent
no-op. The revision is structural — no version bump, no journal
entries, no outbox event — but it lands one
`max_transfer_chunk_cents_amended` audit event carrying
`previous_chunk_cents` and `chunk_cents`, and the amended cap rides
the `max_transfer_chunk_cents` snapshot line like a construction-time
cap. There is no HTTP endpoint for the revision. The per-chunk fee
mode revises the same way: `ledger.SetSplitFeePerChunk` (or the `Ctx`
twin, which attributes the audit event to the operator via
`ContextWithActor`) switches per-chunk fee resolution on or off in
place, and only transfers posted after the call are fee'd under the
new mode — splits already committed keep their journaled fee legs,
and an explicit `FeeCents` is always charged once per transfer
whatever the mode. Amending to the current mode is a silent no-op.
The revision is structural — no version bump, no journal entries,
no outbox event — but it lands one `split_fee_per_chunk_amended`
audit event carrying `previous_enabled` and `enabled`, and the
amended mode rides the `split_fee_per_chunk` snapshot line like a
construction-time mode. There is no HTTP endpoint for the revision.

```go
l := ledger.New(ledger.WithMaxTransferChunkCents(100000)) // $1,000 cap
receipt, err := l.PostTransferSplit(ledger.Transfer{
    ID: "pay-2026-001", From: "ops", To: "vendor", AmountCents: 250000,
    IdempotencyKey: "pay-2026-001",
})
// receipt.Chunks: [{chunk_index:0, chunk_count:3, amount_cents:100000, …}, …]
```

### Balance threshold watches

Per-account, per-currency opt-in alert band for fintech operations (low
funding-source balances, merchant float monitoring, treasury overflow
detection): a low level, a high level, or both. Configure with the
`LEDGER_BALANCE_WATCHES` environment variable
(`"<account>:<currency>:<lowCents>:<highCents>,..."`, either level may be
empty), the legacy `LEDGER_LOW_BALANCE_THRESHOLDS` (low side only), or
the `ledger.WithBalanceWatch` / `SetBalanceWatch` API. When a committed
posting takes an account's balance below the low level (or above the
high level), the ledger records one structured audit event
(`balance_threshold_breached`, carrying `account`, `currency`,
`direction` (`"low"`/`"high"`), `threshold_cents`, `balance_cents`,
`version`) and bumps `ledger_balance_watch_breaches_total`.

The alert is advisory, never a risk-control rejection: postings are never
blocked for crossing a level. Evaluation runs strictly after the atomic
commit zone and reads balances through the read-only balance path, so it
can neither fail nor alter a posting. Edge-triggered, one event per
breach: further postings while the balance stays outside the band are
silent, and recovering inside the band re-arms the alert. Replays and
rejected postings (frozen, overdraft, validation, ...) never fire —
rejections book nothing, so they never evaluate. Setting or clearing a
watch is structural — no version bump, and a config change never
backfills stale alerts — it survives disaster-recovery snapshots (the
breach state is re-derived from the restored balances, and pre-LG-61
`low_balance_thresholds` snapshot entries import as low-only watches),
each trial balance carries `low_balance_threshold_cents` /
`high_balance_threshold_cents` (default currency), the reconcile report
lists every watch (`balance_watches`), and watch CRUD itself is audited
(`balance_watch_set` / `balance_watch_cleared`).

Every breach is also emitted to the domain-event outbox as
`balance_threshold_breached` (same facts as the audit event, plus the
breach's `trace_id` and `actor`), so registered webhook endpoints whose
event filter includes `balance_threshold_breached` receive an
HMAC-SHA256-signed notification through the outbound webhook dispatcher
(see the webhooks section) — the audit log stays the compliance record,
the webhook is the live channel. Without `LEDGER_OUTBOX_DIR` the event
is simply not emitted; filtering is a webhook concern, so a filtered-out
endpoint misses the push but the event remains in the outbox stream for
`GET /events` consumers.

```bash
LEDGER_BALANCE_WATCHES="cust-123:USD:50000:,treasury:USD::10000000" ./ledger-api-go
# post cust-123's USD balance below $500.00, then:
curl -s localhost:8080/metrics | grep balance_watch
# ledger_balance_watch_breaches_total 1
```

`GET /balance-watches` lists every configured watch in
(account, currency) order as `{"watches": [...]}` (empty is `[]`,
never `null`; an unset side is absent), so operators can audit which
alert bands are actually configured without reading the deployment's
environment. `?account=` and `?currency=` narrow the list (exact,
case-sensitive, whitespace-trimmed; an unknown value is an empty
list, never 404) and compose as an intersection. It is a pure config
inventory — no current balances, no breach state — and read-only: no
audit event, no metrics. `GET /balance-watches/{account}/{currency}`
reads back one watch as `{"watch": {...}}` in the same row shape
(account exact, currency upper-cased and validated as a three-letter
code); an unknown pair is a 404 (`ledger: balance watch not found`),
unlike the list's unknown filters, which return an empty list.

```bash
curl -s localhost:8080/balance-watches
curl -s 'localhost:8080/balance-watches?account=cust-123&currency=USD'
curl -s localhost:8080/balance-watches/cust-123/USD
```

### Intraday liquidity positions (`GET /liquidity/intraday`)

Per-(account, currency) read-only forecast of one UTC day's net cash
position, for treasury / liquidity operations: the day's journaled
inflows and outflows (debit/credit legs), the outflow reserved by
authorization holds still outstanding at the end of the day, the nominal
transfer-schedule runs firing that day (an overdue schedule contributes
its one catch-up run, never a backfill of the missed gap), and the
principal plus accrued interest of term deposits maturing that day. The
report is strictly read-only — no journal rows, no version bump, no
balance changes. Query with `?date=YYYY-MM-DD` (defaults to today); the
`POST /reconcile` report carries the same table as `intraday_liquidity`
for the report's day.

A per-(account, currency) low-liquidity floor is configured with the
`ledger.SetLiquidityAlertThreshold` / `ClearLiquidityAlertThreshold` Go
API (structural config, like balance watches: no version bump, snapshot
round-tripped, CRUD audited). `ledger.EvaluateLiquidityAlerts` compares
each configured floor against the day's net position and emits one
structured `low_liquidity_alert` audit event per breach through the same
alert channel as the balance watches — advisory, never a rejection,
edge-triggered with silent re-arm on recovery — and bumps
`ledger_low_liquidity_alerts_total`.

```bash
curl -s "localhost:8080/liquidity/intraday?date=2026-10-15" | head -c 400
# {"date":"2026-10-15","generated_at":"...","positions":[{"account":"cust", ...
```

### Balance-change notification hooks

Opt-in per-account balance-change callbacks for downstream fintech
plumbing — payment notifications, settlement webhooks, cache
invalidation. Register with `ledger.WithBalanceChangeHook` /
`SetBalanceChangeHook` (Go API). Every committed `Post`, `Transfer`,
`Capture`, `Sweep`, and `Merge` dispatches one `BalanceChange` event per
touched (account, currency): `account`, `currency`, `old_balance_cents`,
`new_balance_cents`, `delta_cents` (negative on the paying side),
`version` (the ledger version after the commit), and `trace`
(the entry / transfer / sweep / merge ID, or the hold ID for captures).
The payer's delta nets the full outflow (amount + fee).

Events are fully materialized after the atomic commit zone and
dispatched asynchronously — one goroutine per event — so a slow hook
can never block the commit path. Hook failures are isolated: a
panicking callback is recovered, and a callback that overruns its
per-call timeout (default 5s, configurable via
`WithBalanceChangeHookTimeout` / `SetBalanceChangeHookTimeout`) is
abandoned. Neither can alter or roll back the committed entries.
Idempotent replays and rejected operations fire nothing. With no hook
registered (the default), the commit path allocates nothing and behaves
exactly as before.

```go
l := ledger.New(ledger.WithBalanceChangeHook(func(ev ledger.BalanceChange) {
    // fan out to the payments notification service / webhook queue
    notify(ev.Account, ev.Currency, ev.DeltaCents, ev.Trace)
}))
```

### Authorization holds (auth/capture)

Fintech pre-authorization flow: `POST /holds` reserves funds on an
account until a time-bound expiry *without* moving any money through the
journal — the card-network auth/capture pattern. While a hold is active,
the account's **available** balance is reduced by the held amount
(`available = balance − held`); the net balance, debit/credit totals,
and the audit chain are untouched. `POST /holds/{id}/capture` then
settles up to the held amount as an ordinary double-entry posting from
the held account to a payee (in the hold's currency — captures never
cross currencies), consuming the hold; the un-captured remainder is
released back to available automatically. `POST /holds/{id}/release`
drops a hold without settling. `POST /holds/expire` is the
operator-facing sweep that marks lapsed holds expired — expiry itself is
lazy (an expired hold already counts as inactive for available-balance
purposes before the sweep). A background worker can run the same sweep on
a timer — see `LEDGER_HOLD_SWEEP_INTERVAL` under [Environment](#running) —
so operators don't need to poll the endpoint; every worker tick is counted
by the same `ledger_hold_sweeps_total` counter. The sweeper interval only
sets the scan cadence — how often the hold table is checked — while each
hold's own `ExpiresAt` sets when that hold lapses (bounded at creation by
`MaxHoldDuration`); the two are independent, and revising one never moves
the other. An operator can retune the live sweeper interval in place via
`HoldSweeper.SetInterval` (no restart): a sweep already in progress runs
to completion and the new interval governs from the next tick, a
non-positive interval is rejected with the live value untouched (a runtime
revision never silently disables the worker), a same-value revision is a
no-op, and every real revision lands one `hold_sweep_interval_retuned`
audit event (`previous`/`current` sweep interval in milliseconds; the
`Ctx` variant attributes the operator). A sweeper that was never started
(env unset or invalid) has no handle to revise, and a revision does not
survive a restart — the env value governs the next start. Expiry itself
stays lazy by predicate: the sweep only decides when the `hold_expire`
audit event and the `hold_expired` outbox event become visible.
`GET /holds` lists every hold in ID order as `{"holds": [...]}`
(empty is `[]`, never null); `?status=active|captured|released|expired`
and `?account=` each narrow the list and compose as an intersection —
an unknown status is `400` naming the enum, an unknown account is an
empty list, and the read never sweeps, so an active hold past its
`expires_at` reads `expired` — expiry is lazy — while the stored
record stays active until the expire sweep marks it.
`GET /holds/{id}` reads one hold back by ID with the same effective
status (a lapsed active hold reads `expired`, stored record
untouched); an unknown ID — including another tenant's — is `404`.

Holds are off-journal by design: they create no journal rows, no
audit-chain links, and no ledger-version bumps (only the capture, which
journals a real posting, bumps the version). A hold is rejected with
`422` when the account's available funds cannot cover it — for
overdraft-protected accounts this check is also the overdraft guard,
since their balance floor is zero. Frozen accounts cannot place holds
or be capture legs (`403`); release still works on a frozen account
because it frees funds rather than moving them. Captures run the same
frozen/overdraft checks as ordinary postings: the reservation is
advisory, not an escrow, so a capture that would overdraw a protected
account whose balance moved after the hold is rejected with `422`.

Lifecycle: `active → captured | released | expired`. Captures are
single-shot (one capture consumes the hold); release is idempotent. Hold
and capture idempotency keys live in their own per-operation namespaces,
independent of `POST /entries` and `POST /transfers` keys, and honor the
same `LEDGER_IDEMPOTENCY_TTL`. A capture may carry `external_ref`
(optional, ≤ 64 UTF-8 characters), which is stamped on the settlement
journal entry; a reference already journaled on another entry rejects
the capture with `400`.

```bash
curl -s -X POST localhost:8080/holds \
  -d '{"account":"card-42","amount_cents":5000,"expires_at":"2026-10-08T12:00:00Z"}'
# 201 {"id":"...","account":"card-42","amount_cents":5000,"currency":"USD",
#      "expires_at":"...","status":"active",...}
curl -s localhost:8080/accounts/card-42/balance
# {"account":"card-42","balance_cents":10000,"available_cents":5000,"frozen":false}
curl -s -X POST localhost:8080/holds/<id>/capture \
  -d '{"to_account":"merchant-7","amount_cents":3200}'
# 201 {"capture_id":"...","hold_id":"...","captured_cents":3200,"released_cents":1800,...}
curl -s -X POST localhost:8080/holds/<id>/release
# 200 {"id":"...","status":"released",...}
curl -s -X POST localhost:8080/holds/expire
# 200 {"expired":3}
```

Status codes: `201` first booking / `200` idempotent replay or release;
`400` malformed request; `403` frozen account; `404` unknown hold;
`422` insufficient available funds, hold expiry past the live maximum
hold duration (LG-312), capture exceeding the hold, or capture on a
non-active/expired hold.

#### Partial captures

E-commerce and hotel pre-authorizations settle in pieces — a $500 hold
settles as a $320 room charge on day 3 and a $95 minibar charge on day
5. `POST /holds/{id}/capture/partial` is that flow: it settles
`amount_cents` (bounded by the hold's *remaining* cents) as an ordinary
double-entry posting from the held account to the payee, and the hold
stays active with its remainder still reserving available funds until
the cumulative captures reach the original hold amount.

```bash
curl -s -X POST localhost:8080/holds/<id>/capture/partial \
  -d '{"capture_seq":1,"to_account":"hotel","amount_cents":32000}'
# 201 {"capture_id":"<id>/capture/1","hold_id":"<id>","capture_seq":1,
#      "captured_cents":32000,"total_captured_cents":32000,
#      "remaining_cents":18000,...}
curl -s -X POST localhost:8080/holds/<id>/capture/partial \
  -d '{"capture_seq":2,"to_account":"hotel","amount_cents":9500}'
# 201 {"remaining_cents":8500,...}  # hold still active
```

The `(holdID, captureSeq)` pair is the operation's identity:
`capture_seq` is caller-allocated (1-based, need not be consecutive),
the journal entry is booked under the deterministic
`<holdID>/capture/<seq>` ID, and replaying the same pair returns the
original receipt with `duplicate: true` — the same logical partial
capture can never double-book. Each partial capture runs the same risk
checks as a full capture (denylist, frozen, overdraft, budget, period)
and bumps the version with one audit-chain link; the hold's
`CapturedCents` accumulates on the hold row, `Available` counts only
the un-settled remainder, and `Reconcile` reports per-hold
`partial_captures` (held / captured / remaining cents, capture count,
status). Every `POST /holds/{id}/capture/partial` is counted by
`ledger_partial_captures_total`.

#### Extending a hold's expiry

A pre-authorization that needs more time should not have to expire
and be re-placed — re-placement is a new reservation with a gap in
which the funds sit unreserved. `ExtendHoldExpiry` moves an active
hold's deadline in place: the new expiry must be strictly later than
the current one (extensions only lengthen, never shorten — an equal,
earlier, or past expiry is rejected and the original deadline is
untouched), and, when the live maximum-hold-duration cap is set, no
later than now + the cap — a new expiry strictly after now + the cap
is rejected with `ErrHoldExceedsMaxDuration` (LG-359), so the cap
cannot be bypassed by creating short and extending long; dispute
freeze holds are exempt from the cap. Captured, released, or expired
holds are refused (the sweep state and the lazy-expiry reading agree:
a lapsed hold is never resurrected by an extension). Amount, currency, and the
partial-capture position are untouched — a partially captured hold
stays active with its remainder still reserving funds — and the move
lands one `hold_expiry_extended` audit event with the old and new
expiry. Like the hold itself, an extension is off-journal and bumps
neither the version nor the audit chain; the extended hold simply
survives `ExpireHolds` sweeps up to its new expiry.

`AmendHoldExpiry` sets an active hold's deadline to an exact instant
instead of only lengthening it: shortening is the point — a hold that
must lapse sooner, or one whose deadline was simply entered wrong,
is revised in place rather than released and re-placed. The new
expiry must be in the future and within the live maximum-hold-duration
cap (the same cap creation applies, so an amendment can never install
a deadline the hold could not have been created with); a past instant
or one beyond the cap is rejected and the original deadline is
untouched. Captured, released, or expired holds are refused, and the
move lands one `hold_expiry_amended` audit event with the old and new
expiry. The sweep reads the live deadline, so a shortened hold expires
sooner and a lengthened one survives past its old deadline.

#### Amending a hold's amount

A pre-authorization whose amount turns out wrong should not have to
be released and re-placed — re-placement is a new reservation with a
gap in which the funds sit unreserved. `AmendHoldAmount` resizes an
active, unexpired hold's amount in place: the new amount must be
positive and at least the hold's already-captured cents (settled
cents are immutable), an increase must fit the account's available
funds with the hold's current reservation replaced rather than added
(so the increase is never double-counted against itself), and a
decrease is always safe. Only the amount moves — account, currency,
expiry, idempotency key, and captured position are untouched — and
`CapturePartial` afterwards settles against the new remainder
automatically. The move lands one `hold_amount_amended` audit event
with the old and new amounts; like the hold itself, an amendment is
off-journal and bumps neither the version nor the audit chain, and
the amended amount rides the hold record through snapshots.

#### Amending a hold's currency

A hold whose currency turns out wrong should not have to be released
and re-placed either. `AmendHoldCurrency` moves an active, unexpired
hold's currency in place: the new currency must be a three-letter
uppercase ISO 4217 code (an empty code is rejected rather than
defaulted), the un-settled remainder must fit the new currency's
available funds — balance in the new currency minus that currency's
other reservations, the hold's own reservation sitting in the old
currency and therefore never double-counted — and amending to the
current currency is a no-op. Only the currency moves — account,
amount, expiry, idempotency key, and the already-captured cents are
untouched (settled cents stay in the old currency) — and `Capture`
and `CapturePartial` afterwards settle the remainder in the new
currency automatically. The move lands one
`hold_currency_amended` audit event with the old and new currencies,
the amount, and the captured position; like the hold itself, the
amendment is off-journal, and the amended currency rides the hold
record through snapshots.

#### Maximum hold duration

A hold's expiry is time-bound, but nothing used to bound *how far
out* it could be — one authorization could lock an account's
available funds for years. `SetMaxHoldDuration(d)` /
`SetMaxHoldDurationCtx(ctx, d)` caps the horizon in place (LG-312):
a hold created afterwards is rejected with `ErrHoldExceedsMaxDuration`
(`422`, counted by the existing `ledger_hold_rejections_total`) when
its `expires_at` lies strictly after now + d; an expiry exactly at
now + d is admitted, and an already-past expiry is still accepted
but born expired. The cap also bounds extensions (LG-359):
`ExtendHoldExpiry` rejects a new expiry strictly after now + the
live cap with the same error, so the cap cannot be bypassed by
creating short and extending long; the boundary stays inclusive.
Zero disables the cap (unlimited, the default);
a negative duration is rejected with `ErrInvalidMaxHoldDuration`
and the live value is untouched; revising to the current cap is a
no-op with no audit event. The cap is future-only: already-placed
holds keep their own expiry — tightening never expires a live hold
early and loosening never extends one — and an idempotent replay of
a pre-cap hold is unaffected by a cap that landed afterwards.
`MaxHoldDuration()` reads the live value. The revision lands one
`hold_max_duration_amended` audit event (`previous_max_hold_duration`
/ `max_hold_duration`, duration strings, Ctx variant records the
operator); it bumps neither the version nor the audit chain, and
there is no environment variable or HTTP endpoint. The dispute
freeze hold is exempt — its fixed 120-day TTL is a risk-control
action, and capping it would block dispute raising outright — and
the exemption extends to extensions: a dispute freeze hold may be
extended past the cap, while multisig fund-freeze holds stay capped
(their expiry is operator-chosen). Snapshots carry no hold cap: a
disaster-recovery restore returns the default (unlimited) and the
cap must be re-applied.

### Payment repair queue (支付修复队列，预发出修复)

与争议（dispute.go，LG-129）正交：争议是事后——钱已经动了，payer
发起扣回；而修复队列是预发出——payout 指令 STP（直通处理）校验失败
（字段缺失/格式非法/路由未知）时，指令被停放在修复队列而不是直接拒绝，
operator 补全字段后可重新走完整的 `CreatePayout` 门控重新提交。
修复队列里不流转资金——记录是运营状态（与 payout 指令本身同类），不进
灾难恢复快照，enqueue/resubmit 不 bump journal version，只追加审计链。

语义：
- `RepairRecord`：指令快照（enqueue 时的防御性拷贝——`PayoutInstruction`
  全值字段，struct copy 即深拷贝）、失败原因码（闭集：`missing_field` /
  `invalid_format` / `unknown_route`，闭集外 enqueue 直接拒绝）、修复次数
  （每次 `RepairAndResubmit` 调用都计数）、状态机 `open` →
  `resubmitted`（成功，指向创建出的 payout）或 `open` → `expired`（TTL
  7 天无操作，终态只读），记录 ID `repair-<seq>`。
- `RepairAndResubmit` 把 operator 的补全应用到快照的工作拷贝上，再调用
  真正的 `CreatePayout`（复用 STP 门控，绝不复制校验逻辑）。成功则原指令
  的幂等键沿用（幂等重提）；仍失败则保留补全、修复次数 +1、原因码按新
  拒绝重新推导、记录保持 open。字段名闭集（`payee_account` /
  `amount_cents` / `currency` / `destination` / `idempotency_key` /
  `maker`）——不存在的字段名 fail-closed。
- 队列有界（1000）：满时 `EnqueueRepair` 报 `ErrRepairQueueFull`，
  fail-closed，永不静默淘汰最旧记录。容量可运行时修订（LG-310）：
  `SetRepairQueueCap(n)` / `SetRepairQueueCapCtx(ctx, n)` 就地改 cap
  （扩容立即生效；缩容不逐出任何已 park 记录，缩到 open 数以下期间
  新入队一律 `ErrRepairQueueFull`；终态记录仍占位——过期本身不释放
  入队名额，恢复靠重新扩容；非正值报 `ErrInvalidRepairQueueCap` 且
  原值不动；同值 no-op 不审计），`RepairQueueCap()` 读 live 值；审计
  `repair_queue_cap_amended`（`previous_cap` / `cap`，Ctx 变体记操作
  员）；不 bump 版本、不记账、不发 outbox；无环境变量与 HTTP 端点；
  快照不带修复队列，灾备恢复后回默认值 1000，须重设。
- 存活期（TTL）可运行时修订（LG-311）：`SetRepairTTL(ttl)` /
  `SetRepairTTLCtx(ctx, ttl)` 就地改每记录 TTL（缺省 7 天；只影响
  此后入队记录——已 open 记录保留入队时盖戳的 TTL，缩短不提前过
  期已 park 记录、加长不复活已过期记录，过期为终态；非正值报
  `ErrInvalidRepairTTL` 且原值不动；同值 no-op 不审计），
  `RepairTTL()` 读 live 值；审计 `repair_ttl_amended`
  （`previous_ttl` / `ttl`，duration 字符串，Ctx 变体记操作员）；
  不 bump 版本、不记账、不发 outbox；无环境变量与 HTTP 端点；
  快照不带修复队列，灾备恢复后回默认值 7 天，须重设。
- 审计链：`repair_enqueued`（before 快照）、`repair_resubmitted`
  （before + after，含 `success` 标志）、TTL 路径 `repair_expired`。
- HTTP：`GET /repairs/{id}`（LG-602）读回一条修复记录，信封
  `{"repair": {...}}`，含 `reason_code` / `status` / `repair_count` /
  TTL 与完整 instruction 快照（与 `GET /payouts/{id}` 同暴露等级）；
  未知记录 `404`，终态（resubmitted/expired）记录仍可读核对
  `payout_id`；纯只读、不触发 sweep、不做 lazy expiry——过 TTL 未
  sweep 的记录仍显示 `open`，直到 `SweepExpiredRepairs` 运行。
  `POST /repairs/{id}/fix`（body `{"fixed_fields": {...}}`，
  operator 身份走 `x-ledger-actor` 头）。错误映射：未知记录 `404`、终态
  记录 `409`、未知字段名/非法金额 `400`、重提仍过不了 STP 门控 `422`
  （记录保持 open 可再修——这是队列的正常工作状态，不是 500）。

```bash
curl -s localhost:8080/repairs/repair-3
# 200 {"repair":{"id":"repair-3","reason_code":"missing_field","status":"open",...}}
curl -s -X POST -H 'x-ledger-actor: ops' localhost:8080/repairs/repair-3/fix \
  -d '{"fixed_fields":{"destination":"FPS:6222000012345678"}}'
# 200 {"payout":{"id":"po-2026-1043",...}}  —— payout 按原指令幂等键创建
```

Go: `ledger.EnqueueRepair(instruction, ledger.RepairReasonMissingField, actor)` /
`ledger.RepairAndResubmit(id, fixedFields, actor)` / `ledger.GetRepair(id)` /
`ledger.SweepExpiredRepairs(now)` / `ledger.SetRepairQueueCap(n)` /
`ledger.SetRepairQueueCapCtx(ctx, n)` / `ledger.RepairQueueCap()` /
`ledger.SetRepairTTL(ttl)` / `ledger.SetRepairTTLCtx(ctx, ttl)` /
`ledger.RepairTTL()`。

### Transfer disputes (chargeback-style, 转账争议)

Payer-initiated chargeback-style claims against a posted same-currency
transfer. Raising a dispute freezes the disputed amount on the **payee's**
available balance through an authorization hold — no journal entry is
booked, so a dispute can never double-charge. Resolving a dispute is
terminal and one-way: `open` → `resolved`, never back.

```
┌──────┐  POST /disputes                ┌──────┐
│ open ├───────────────────────────────►│resolved│
└──┬───┘  (hold "dispute/<id>" freezes   └──┬───┘
   │     the disputed amount on payee)      │
   │                                        │
   │          POST /disputes/{id}/resolve   │
   │          {"uphold": true} → refund the payer via a partial
   │          reversal of the transfer's principal entry, then
   │          release the hold
   │          {"uphold": false} → release the hold only;
   │          the payee keeps the funds
   ▼
  disputed amount reserved from payee's available balance
  while open ("争议期间资金不可动") — plain hold semantics,
  no extra gating: new holds on the payee fail with
  insufficient available funds while the freeze is active
```

Endpoints:

- `POST /disputes` — raise. Body: `dispute_id`, `transfer_id`,
  `reason_code` (`unauthorized` / `not_received` / `duplicate` /
  `fraud`), `amount_cents` (positive, at most the transfer's amount —
  partial disputes are allowed), optional `currency` (defaults to the
  transfer's currency and must match it when given), optional
  `idempotency_key`. The disputed transfer must be a posted
  same-currency transfer principal; cross-currency transfers cannot be
  disputed and land on 404 like unknown IDs. Returns `201` with the
  dispute, `200` with the original on idempotent replay (repeated
  dispute ID or idempotency key).
- `POST /disputes/{id}/resolve` — resolve. Body: `{"uphold": bool}`.
  Returns `200` with the resolved dispute; `404` on an unknown ID;
  `409` when the dispute is already resolved (resolution is terminal).
- `GET /disputes/{id}` — read the dispute with its current status.
- `GET /disputes` — list every dispute oldest-first
  (`(created_at, id)` order) in a `{"disputes": [...]}` envelope
  (empty is `[]`, never null). `?status=open|resolved` narrows the
  list to the open chargeback queue or the resolved history; any
  other status value is `400`.

Error mapping follows the ledger's conventions: `400` for malformed
requests (empty IDs, non-positive amount, unknown reason code, amount
above the transfer's, currency mismatch), `404` for unknown dispute or
transfer, `409` for terminal-state conflicts (double resolution, a
transfer pending dual-control review), `403` when the payee's account is
frozen/closed/suspended, `422` when the payee's available funds cannot
cover the freeze.

```bash
# Raise: freeze 6000 of the payee's available balance on transfer t1.
curl -s -X POST localhost:8080/disputes \
  -d '{"dispute_id":"d1","transfer_id":"t1","reason_code":"unauthorized","amount_cents":6000}'
# 201 {"id":"d1","transfer_id":"t1","status":"open","hold_id":"dispute/d1",...}
# GET /accounts/payee/balance now reports balance_cents 10000,
# available_cents 4000 — the 6000 is frozen, not moved.

# The payer wins: refund the 6000 via a partial reversal of t1's
# principal entry (t1/reversal/1), then release the hold.
curl -s -X POST localhost:8080/disputes/d1/resolve -d '{"uphold":true}'
# 200 {"id":"d1","status":"resolved","upheld":true,...}

# The claim is rejected: release the hold only, the payee keeps the funds.
curl -s -X POST localhost:8080/disputes/d2/resolve -d '{"uphold":false}'
```

Disputes are distinct from dunning: dunning is *merchant-initiated*
collections escalation on overdue receivables and never moves money;
disputes are *payer-initiated* claims that freeze the payee's funds and
can force a refund.

Observability: every raise emits a `dispute_raised` audit event and a
`dispute_raised` outbox event; every resolution emits
`dispute_resolved` (carrying the uphold decision and the reason) plus
the outbox twin. `GET /metrics` exposes
`ledger_disputes_raised_total` and `ledger_disputes_resolved_total`.

The freeze horizon itself is revisable at runtime via
`Ledger.SetDisputeHoldTTL` (LG-358, default 120 days; a non-positive
TTL is rejected, a same-value revision is a no-op) — each real
revision is audited as `dispute_hold_ttl_retuned` with the previous
and current TTL, already-raised holds keep their original expiry, and
a restart restores the default 120 days. The LG-312 cap exemption is
unchanged: a cap shorter than the TTL never blocks a raise.

#### Dispute representment (争议举证， payee's second-phase defense)

A filed claim opens a **7-day evidence window** (configurable via
`Ledger.SetRepresentmentWindow`). Inside the window the payee may submit
one evidence package — document hashes (a receipt scan, a delivery
confirmation, a signed contract; the hashes prove the documents existed,
the documents stay off-ledger) plus a free-form defense statement —
and an operator or arbiter adjudicates it:

- `POST /disputes/{id}/representment` — submit. Body:
  `document_hashes` (at most the configured limit — default 32,
  revisable at runtime via `Ledger.SetRepresentmentMaxDocuments`,
  LG-357 — each at most 128 chars) and/or
  `statement` (at most 4000 chars); at least one of the two is
  required. Returns `201` with the representment, `200` on idempotent
  replay of the same evidence; `404` on an unknown dispute; `409` when
  the dispute is resolved, a different package was already submitted,
  or the window has closed (late evidence is rejected fail-closed).
- `POST /disputes/{id}/adjudicate` — adjudicate. Body:
  `{"decision": "uphold"|"reverse", "adjudicator": "..."}`.
  `uphold` keeps the claim standing (the payer is refunded — the
  dispute resolves upheld); `reverse` reverses it (the payee keeps the
  funds). Returns `200` with the resolved dispute; `404` on an unknown
  ID; `409` when no evidence was submitted, the representment was
  already adjudicated, or the dispute is already resolved; `400` on an
  unknown decision or an empty adjudicator.
- `GET /disputes/{id}/representment` — read back the submitted evidence
  package (LG-609) in a `{"representment": {...}}` envelope:
  `document_hashes` (`[]`, never null, for a statement-only package),
  `statement`, `submitted_at`, `window_expires_at`, and after
  adjudication the `decision` / `adjudicator` / `adjudicated_at`.
  `404` on an unknown dispute and on a known dispute with no evidence
  submitted (distinct messages). Read-only: no lazy window-expiry
  judgement — a package past its window that has not been swept still
  reads back as stored.

The window is fail-closed: a dispute with no representment when the
window expires is **auto-upheld** by `Ledger.SweepExpiredRepresentments`
(a cron entry point, like the hold expiry sweep) — the original claim
stands and the payer is refunded. A submitted representment stops the
auto-uphold; the dispute then waits for the operator's decision (the
window gates the submission, not the adjudication). Audit events:
`representment_submitted`, `representment_adjudicated`, and
`representment_auto_upheld` (the marker on the sweep's upholds), plus
`representment_submitted` / `representment_adjudicated` outbox events.
The package cap itself is revisable at runtime via
`Ledger.SetRepresentmentMaxDocuments` (LG-357, no restart; a cap below
1 is rejected, a same-value revision is a no-op) — each real revision
is audited as `representment_max_documents_retuned` with previous /
current cap, already-submitted packages are unaffected, and a restart
restores the default 32.
`GET /metrics` exposes `ledger_representments_submitted_total` and
`ledger_representments_adjudicated_total`.

```bash
# The payee defends within the window.
curl -s -X POST localhost:8080/disputes/d1/representment \
  -d '{"document_hashes":["sha256:receipt-001"],"statement":"authorized in writing"}'
# 201 {"dispute_id":"d1","document_hashes":[...],"adjudicated":false,...}

# The arbiter upholds the claim: refund the payer, release the hold.
curl -s -X POST localhost:8080/disputes/d1/adjudicate \
  -d '{"decision":"uphold","adjudicator":"arbiter-7"}'
# 200 {"id":"d1","status":"resolved","upheld":true,...}
```

### Term deposits (定存)

A bank-style time deposit: `POST /term-deposits` locks a principal for a
fixed term at an agreed rate. Like holds, the principal locks
**available** funds off-journal (`available = balance − active holds −
active term deposits`) without moving money through the journal — the
interest accruals are the only journal rows, booked one per day per
deposit via `POST /term-deposits/{id}/accrue` (optional `?asof=`,
defaults to now). Interest for a day is
`⌊principal × rate_bps / 10000 / 365⌋`, journaled debit the depositor /
credit the interest-expense account, with a deterministic entry ID
`term-interest/<deposit-id>/<YYYY-MM-DD>` so same-day replays return
`200` without double-booking. Sub-dust accruals (a day's interest of 0)
are rejected with `400` instead of booking a zero row.

Lifecycle: `active → matured | withdrawn_early`. `POST
/term-deposits/{id}/mature` unlocks the principal once `now ≥ matures_at`
(`422` otherwise, surfacing `ErrTermNotMatured`); `POST
/term-deposits/sweep` runs the batch job over every deposit: accrue the
day, then mature anything due. `POST /term-deposits/{id}/withdraw`
closes a deposit early with an optional `penalty_bps` (0–10000, default
0); the penalty posts debit the fee-revenue account / credit the
depositor and the principal unlocks — previously accrued interest rows
are kept, never clawed back. `GET /term-deposits` lists every deposit
in ID order as `{"term_deposits": [...]}` (empty is `[]`, never null);
`?status=active|matured|withdrawn_early` and `?account=` each narrow
the list and compose as an intersection — an unknown status is `400`
naming the enum, an unknown account is an empty list, and the read
never sweeps or matures anything. `GET
/term-deposits/{id}/interest-accrued` reads back one deposit's
cumulative booked interest as `{"id", "currency",
"interest_accrued_cents"}` — the journal-derived sum of its
`term-interest/<id>/` rows (already-booked interest only, never a
forecast), `0` before any accrual, `404` for an unknown deposit, and
still readable after maturity or early withdrawal; the read itself
books nothing. A rollover child ID contains `/`, so it cannot be
addressed as a plain `{id}` path segment — the same limitation as
`GET /term-deposits/{id}`.

Two fail-closed rules: accruals require the interest-expense account
(`LEDGER_TD_INTEREST_EXPENSE`, `500` on a misconfigured server), and a
positive early-withdrawal penalty requires the fee-revenue account
(`LEDGER_TRANSFER_FEE`) or the withdrawal is rejected. Frozen accounts
cannot open deposits (`403`); the frozen gate runs after the idempotency
replay check, so replays of keys booked before the freeze still succeed.
IDs must be slash-free (deterministic accrual IDs contain slashes) and
unique — a second open under a claimed ID returns `409` — while
idempotency keys live in their own namespace per LG convention and honor
`LEDGER_IDEMPOTENCY_TTL`. Deposits are off-journal and never bump the
ledger version; both the reconcile report and full snapshots disclose
them (`term_deposits` section, `snapshotNS term_deposit`), and the
dry-run twin copies deposit state so what-if postings respect the locks.

**Rollover (automatic renewal):** pass `"rollover":{"mode":"principal"|"principal_plus_interest","term_days":30,"max_rollovers":3}`
on `POST /term-deposits` to renew automatically. When the maturity sweep
matures the deposit it opens the next term immediately — same account and
rate, fresh tenor from the policy — under the deterministic ID
`<deposit-id>/roll/<n>` (`n` 1-based; chained renewals nest:
`td-1/roll/1/roll/2`). `principal` re-locks the original principal;
`principal_plus_interest` compounds by adding the interest the journal
booked for the maturing deposit. The renewal runs the full open commit
path (closed/frozen/suspended gates + available-funds check), so it can
fail while the original still matures — maturing is never held hostage
by the renewal; successes audit as `term_deposit_rolled_over`, failures
as `term_deposit_rollover_skipped` with the reason. Only the sweep rolls
(`POST /term-deposits/sweep`); maturing one deposit by hand stays a plain
release. Rollover IDs contain slashes (system-generated; operator IDs
stay slash-free) — URL-encode them as `%2F` in HTTP paths — and interest
rows attribute by exact deposit-ID segment, so a child's accruals never
leak into the parent's totals.

**Tiered rates (LG-145):** pass `"rate_tiers":[{"min_cents":0,"rate_bps":500},{"min_cents":1000000,"rate_bps":300}]`
instead of `rate_bps` (the two are mutually exclusive — a deposit with
`rate_tiers` leaves `rate_bps` at 0). Each principal band
`[min_cents, next_min_cents)` earns its own annual rate: one day's
interest is the sum over bands of `⌊band × rate_bps / 10000 / 365⌋`
(per-band floor, overflow-safe), so a ¥15,000 deposit on the ladder
above books `⌊1000000×500/10000/365⌋ + ⌊500000×300/10000/365⌋ = 136 + 41 = 177`
cents/day. The ladder reuses the `InterestTier` shape from the tiered
accrual engine (LG-114): first band must start at 0, minima strictly
ascending, rates 1–10000 bps, validated at open. Rollover keeps the
ladder — a tiered deposit renews as a tiered deposit, never silently
flattening. The reconcile report (`term_deposits` section) and the open
audit event disclose the ladder; the deterministic interest entry IDs
(`term-interest/<id>/<date>`) are unchanged.

**Rate amendment (LG-247):** `AmendTermDepositRate` reprices an active
flat-rate deposit in place (1–10000 bps, the same gate as opening;
matured or early-withdrawn deposits fail closed) without touching the
principal, currency, tenor, maturity date, or rollover policy. Interest
already journaled stays journaled, and the next accrual prices the
principal at the new rate, because accrual reads the live deposit row —
re-running an old day replays the original row at the old rate. Tiered
deposits fail closed (`ErrTermDepositRateTiersConflict`): repricing a
ladder is not a flat-rate amendment, and an amendment never flattens a
ladder or installs one. Amending to the current rate is a no-op that
emits no audit event; a real revision is audited as
`term_deposit_rate_amended` and rides the deposit row through
snapshots. Rollover inheritance is generation-time: a child row
generated before an amendment keeps the rate it was born with, while a
child generated after inherits the amended rate.

**Tiered-ladder amendment (LG-249):** `AmendTermDepositTiers`
replaces an active tiered deposit's whole rate ladder in place — never
a per-band patch, since bands carry positional semantics — validated by
the shared tier validator (first band at 0, minima strictly ascending,
rates 1–10000 bps; an empty ladder is rejected, there is no
clear-ladder path for a live deposit). Flat deposits fail closed
(`ErrTermDepositRateTiersConflict`), the mirror image of LG-247: no
amendment ever switches a deposit between flat and tiered pricing.
Only the ladder changes; the next accrual prices the principal at the
new ladder, booked days are never repriced, and a child row generated
before the amendment keeps the ladder it was born with while a child
generated after inherits the amended one. Amending to the current
ladder is a no-op that emits no audit event; a real revision is
audited as `term_deposit_tiers_amended` (previous and new ladders,
principal, currency) and rides the deposit row through snapshots.

**Rollover-policy amendment (LG-250):** `AmendTermDepositRollover`
replaces an active deposit's whole renewal policy in place (mode,
term, cap as one contract — never a per-field patch). Only deposits
that already carry a policy may be amended: a deposit without one
fails closed (`ErrTermDepositRolloverNotConfigured`), since a policy
cannot be installed after opening, and the new policy must itself be
a real policy — nil or mode `none` is rejected, as there is no
clear-policy path (closing rollover means letting the term mature
and opening a new one without it). The new cap must not fall below
the rolls already used, or the original policy stands. Only the
policy changes; the sweep reads the live policy at maturity, so the
new term, mode, or cap governs the very next renewal, while a child
row generated before the amendment keeps its own policy snapshot.
Amending to the current policy is a no-op that emits no audit event;
a real revision is audited as `term_deposit_rollover_amended` and
rides the deposit row through snapshots.

**Business-day-maturity amendment (LG-251):**
`AmendTermDepositBusinessDayMaturity` toggles an active deposit's
business-day settlement flag in place, recomputing `MaturesAt`
exactly as at opening: `OpenedAt + TermDays` days, moved to the next
business day when the flag is on and the raw date is not a business
day, restored to the raw date when the flag is off. Only the flag and
the maturity date change; the principal, currency, rate, tier ladder,
term, and rollover policy are untouched, and booked daily rows are
never repriced — re-running an old day replays the original row,
while future accruals stop at the amended maturity. A recomputed
maturity already in the past books no payout at amendment time; the
deposit simply becomes maturable at the next sweep. Amending to the
current flag is a no-op that emits no audit event, but a flag change
whose recomputed date happens to equal the stored date is still a
real amendment — the flag itself is contractual state, since a later
term amendment applies the stored flag when it recomputes the
maturity — and is audited as
`term_deposit_business_day_maturity_amended` (previous and new flags,
previous and new maturity dates, term, principal, currency), riding
the deposit row through snapshots.

**Term-days amendment (LG-252):** `AmendTermDepositTermDays`
revises an active deposit's tenor in place (1–36500 days, the same
gate as opening; matured or early-withdrawn deposits fail closed).
`MaturesAt` is recomputed exactly as at opening — `OpenedAt +`
new term days, moved to the next business day when the stored
business-day flag is on — reusing the LG-251 helper, so a later
flag amendment and a term amendment compose rather than drift.
Only the term and the maturity date change; the principal,
currency, rate, tier ladder, flag, rollover policy, and rolls used
are untouched, booked daily rows are never repriced, and future
accruals stop at the amended maturity. A recomputed maturity
already in the past books no payout at amendment time; the deposit
simply becomes maturable at the next sweep. Amending to the current
term is a no-op that emits no audit event; a real revision is
audited as `term_deposit_term_days_amended` (previous and new
terms, previous and new maturity dates, stored flag, principal,
currency) and rides the deposit row through snapshots. Rollover
children keep their own term snapshots — amending a child's term
never rewrites its parent's row.

**Principal amendment (LG-371):** `AmendTermDepositAmount`
revises an active deposit's principal in place — a top-up that
appends funds without opening a new term, or a draw-down that
releases part of the liquidity without the early-withdrawal penalty
or closure. The new principal must be positive; a top-up must fit
the funds available excluding this deposit's own lock (balance
minus holds, review reservations, other active term locks, and
partial freezes), while a draw-down carries no funds gate. Only
the principal changes — the currency, rate, tier ladder, tenor,
maturity date, and rollover policy are untouched, booked daily
rows are never repriced, and future accruals price the new
principal from the next day. Amending to the current principal is
a no-op that emits no audit event; a real revision is audited as
`term_deposit_amount_amended` (previous and new principals,
currency) and rides the deposit row through snapshots. A rollover
child generated after the amendment inherits the amended
principal.

**Currency amendment (LG-372):** `AmendTermDepositCurrency`
revises an active deposit's currency in place — a correction for
a mistyped opening currency or a retired currency, without the
early-withdrawal penalty or closure of withdrawing and re-opening.
The new currency must be a three-letter uppercase ISO 4217 code
(the same gate as opening; an empty code is rejected rather than
defaulting), and the full principal must fit the new currency's
available funds (balance minus holds, review reservations, other
active term locks, and partial freezes in that currency) — the
deposit's own lock sits in the old currency, so it is never
double-counted. Only the currency changes — the principal, rate,
tier ladder, tenor, maturity date, and rollover policy are
untouched, booked daily rows keep their old currency, and future
accruals book in the new currency from the next day. Amending to
the current currency is a no-op that emits no audit event; a real
revision is audited as `term_deposit_currency_amended` (previous
and new currencies, principal) and rides the deposit row through
snapshots. A rollover child generated after the amendment inherits
the amended currency. No FX conversion is involved: no rate is
applied and no amount is recomputed.

```bash
curl -s -X POST localhost:8080/term-deposits \
  -d '{"id":"td-1","account":"saver","amount_cents":400000,"term_days":30,"rate_bps":500,"idempotency_key":"k1"}'
# 201 {"id":"td-1","status":"active","matures_at":"...","principal_cents":400000,...}
curl -s localhost:8080/accounts/saver/balance
# {"account":"saver","balance_cents":1000000,"available_cents":600000,"frozen":false}
curl -s -X POST localhost:8080/term-deposits/td-1/accrue?asof=2026-03-10T12:00:00Z
# 201 {"id":"term-interest/td-1/2026-03-10",...,"amount_cents":54}
curl -s -X POST localhost:8080/term-deposits/td-1/withdraw -d '{"penalty_bps":100}'
# 201 {"deposit":{"status":"withdrawn_early",...},"penalty_cents":4000}
```

Status codes: `201` first booking / `200` idempotent replay or
re-withdraw; `400` malformed request, bad currency/rate/penalty, or
dust accrual; `403` frozen account; `404` unknown deposit; `409` ID
conflict or duplicate open; `422` insufficient available funds,
maturing before `matures_at`, withdrawing a matured deposit, or
accruing after maturity; `500` interest-expense/penalty account not
configured.

### Payout instructions (出款)

The operator lifecycle of money leaving the ledger to an external
destination: `draft → approved → submitted → settled | failed`, with
`cancelled` reachable from draft/approved. Drafting (`POST /payouts`)
is off-journal — it locks nothing; the instruction carries the payee
account, amount, currency, an external destination reference
(LG-122 style, e.g. `"FPS:6222000012345678"`), the maker, and an
optional idempotency key (own namespace, honors
`LEDGER_IDEMPOTENCY_TTL`).

`GET /payouts` lists every instruction sorted by ID in a
`{"payouts": [...]}` envelope (empty is `[]`, never null);
`?status=draft|approved|submitted|settled|failed|cancelled|expired|returned|reversed`
narrows it to one lifecycle state — the maker-checker queues
(`draft` awaiting a checker, `approved` awaiting submit) are one
query away — and any other status value is `400`, never an empty
list. The list is read-only and never triggers lazy expiry: a
lapsed approval still reads `approved` until swept.

Approval (`POST /payouts/{id}/approve`) runs maker-checker against the
LG-42 dual-control review threshold: at or above the payee's threshold
the approver must differ from the maker (`403` otherwise); below it any
approver may sign, and the approver is always recorded.

Submit (`POST /payouts/{id}/submit`) earmarks the funds by posting
**debit payout-clearing / credit payee** through the full Post gate
order — denylist, replay, VAN, chart direction, closed, dormant,
frozen, suspended, overdraft, daily-limit, period — so the instruction
cannot route around the ledger's risk controls. The legs mirror a
transfer `payee → clearing` under the ledger's transfer convention
(debit = balance up): the payee's balance drops, the clearing account
holds the earmark. The clearing account is fail-closed
(`LEDGER_PAYOUT_CLEARING_ACCOUNT`, `500` when unconfigured). The entry
ID is the deterministic `payout/<id>/clearing`.

Settle (`POST /payouts/{id}/settle`) requires bank-statement evidence:
the supplied statement line must be an outflow that matches the
clearing entry through the statement-matching machinery (LG-107) —
exactly one candidate, and it must be the clearing row itself, else
`422`. On settle the suspense reverses — debit payee / credit clearing
("冲待清算", `payout/<id>/settle`) — so the clearing account nets to
zero; the economic outflow is evidenced by the matched statement line,
not by a second journal leg. `POST /payouts/{id}/fail` does the same
reversal for a bank rejection (`payout/<id>/fail`) but keeps the failed
status with the reason, so the books never show money as left when it
did not. Every transition audits (`payout_open/approved/submitted/
settled/failed/cancelled`), emits an outbox event, and is idempotent;
the reconcile report discloses every instruction (`payouts` section).

### Payout instruction expiry (LG-213)

An approved payout may carry an opt-in `expires_at` (`POST /payouts`
accepts it; zero means never expires, the pre-LG-213 behavior): the
last instant the instruction may still be submitted. `POST
/payouts/expire` sweeps every approved instruction past its expiry
into the `expired` terminal status and reports how many were marked;
submitting an already-expired instruction lazily expires it instead
and fails (`409`), so a submit racing ahead of the sweep can never
move money on a lapsed approval. Expiry is distinct from a human
cancellation (`cancelled`): it says the approval lapsed, not that
anyone chose to stop it. Drafts are not swept, and submitted
instructions are in flight — once the clearing leg is journaled, the
instruction's fate is settle or fail, never a silent expiry. Expiry
books no journal row, bumps no version, and moves no money; each
expired instruction audits as `payout_expired` and emits a
`payout_expired` outbox event. This is orthogonal to the settlement
cutoff (LG-101, which defers a booked transfer's settlement window)
and to the payout idempotency TTL (which governs replayed opens,
not the instruction's submittable lifetime).

Extending an expiry (LG-267): an approved instruction that already
carries an `expires_at` may have its deadline lengthened in place
(`ExtendPayoutExpiry`) — the new deadline must be strictly later
than the current one and in the future, or the call fails and the
original deadline is untouched. Only approved instructions qualify:
draft, submitted, settled, failed, cancelled, returned, and expired
instructions are rejected, and a never-expires instruction (zero
`expires_at`) cannot gain a deadline by extension. An approved
instruction past its deadline but not yet swept (or lazily expired
by a submit attempt) is still extendable — the extension lengthens
a live instruction, it does not resurrect a departed one. The
extension changes only `expires_at`: amount, currency, payee,
destination, maker, approver, status, and journaled rows are
untouched, the version is not bumped, and no outbox event fires;
it audits as `payout_expiry_extended` with the previous and new
deadlines. This is orthogonal to the expiry mechanism itself
(LG-213) and to the FX limit-order expiry extension (LG-234).

Amending a draft (LG-273/LG-274/LG-277/LG-278/LG-279/LG-280/LG-281): before any approval has been
given and before any money has moved, a draft instruction's amount
(`AmendPayoutAmount`, `POST /payouts/{id}/amount`), destination
(`AmendPayoutDestination`, `POST /payouts/{id}/destination`),
currency (`AmendPayoutCurrency`, `POST /payouts/{id}/currency`),
settlement rail (`AmendPayoutRail`, `POST /payouts/{id}/rail`),
payee account (`AmendPayoutPayeeAccount`, `POST /payouts/{id}/payee`),
purpose code (`AmendPayoutPurposeCode`, `POST /payouts/{id}/purpose`), or
expiry (`AmendPayoutExpiresAt`, `POST /payouts/{id}/expires-at`) may be
corrected in place — a mistyped amount, a transposed digit in the
external account, a draft denominated in the wrong currency, a
draft routed down the wrong rail, a draft drawn on the wrong
account, a draft filed under the wrong purpose, or a draft carrying the wrong deadline no longer forces a cancel-and-redraft, which would mint a new ID and
UETR and leave a cancelled draft on the books.
Only drafts qualify: any approved, submitted, settled, failed,
cancelled, returned, or expired instruction is rejected (`422`),
so an approved amount, destination, currency, rail, payee, purpose, or expiry — the terms the
checker signed off on — can never change behind the approval. The new amount must
be positive; the new destination reuses the creation gate (empty, or
mismatching a registered LG-122 external mapping, is rejected); the
new currency must be three ASCII uppercase letters (ISO 4217, `400`
otherwise — an empty currency does not fall back to the default here,
an amendment names it explicitly); the new rail must be in the SLA
vocabulary (fednow, rtp, sepa, swift, gpi, ach; `422` otherwise —
an empty rail clears it back to unspecified, and the next submit
defaults to gpi); the new payee must be non-empty, and the live
destination is re-validated against the new payee's registered
external mapping (`422` when the destination names an account the
new payee never registered); the new purpose code must be in the
admitted ISO 20022 subset (`422` otherwise — an empty code clears
it back to "no purpose stated"). The new expiry must be in the
future (`422` otherwise — a zero expiry clears it back to "never
expires"; unlike creation, which does not check futureness, a past
deadline is refused here, because a draft revised onto a lapsed
deadline would expire the moment it is approved). The amount in cents is untouched
by a currency amendment (no FX re-pricing, the payment converts, not
the instruction).
Amending to the current value is a silent no-op. Only the one field
moves; the version is not bumped and no outbox event fires; each
amendment audits as `payout_amount_amended` /
`payout_destination_amended` / `payout_currency_amended` /
`payout_rail_amended` / `payout_payee_account_amended` /
`payout_purpose_code_amended` / `payout_expires_at_amended` with the
previous and new values (a zero expiry is recorded as null). The
four-eyes threshold reads the live amount at approval time, so a
revised amount re-enters the maker-checker decision from the very
next approval — and the approver still reviews the final destination
at approval time. The threshold likewise reads the live payee's
threshold, so a revised payee re-enters the maker-checker decision
too. `SubmitPayout` reads the live currency when it
journals the clearing leg, so a revised currency governs the next
submit with no submit-path change; it likewise reads the live rail
when it opens the settlement-SLA watch, so a revised rail governs
the next submit's watch (an empty rail still defaults to gpi), and
it journals the clearing leg against the live payee, so a revised
payee governs the next submit's earmark; the pacs.008 export reads
the live purpose code, so a revised purpose governs the next export
(the clearing leg itself carries no purpose code); and the expiry
sweep and the lazy submit expiry read the live expiry, so a revised
deadline governs the next approval (drafts are never swept).
Instructions are in-memory only (like clearing batches) — the journaled
legs survive snapshots, and the fail-closed clearing account
round-trips.

```bash
curl -s -X POST localhost:8080/payouts \
  -d '{"id":"po-1","payee_account":"saver","amount_cents":250000,"destination":"FPS:6222000012345678","maker":"alice"}'
# 201 {"id":"po-1","status":"draft",...}
curl -s -X POST localhost:8080/payouts/po-1/approve -d '{"approver":"bob"}'
curl -s -X POST localhost:8080/payouts/po-1/submit
# 200 {"status":"submitted","clearing_entry_id":"payout/po-1/clearing",...}
curl -s -X POST localhost:8080/payouts/po-1/settle \
  -d '{"statement":{"id":"stmt-1","account":"saver","currency":"USD","direction":"out","amount_cents":250000,"posted_at":"2026-10-19T12:00:00Z"}}'
# 200 {"status":"settled","statement_line_id":"stmt-1",...}
```

Status codes: `201` first draft / `200` replay or idempotent
transition; `400` validation errors; `403` maker-checker violation or
frozen/closed/suspended on the submit/settle legs; `404` unknown
payout; `409` ID conflict or invalid state transition; `422`
statement mismatch or overdraft/daily-limit/period rejection;
`500` payout clearing account not configured.

### Loyalty points liability (Go API: `RegisterLoyaltyProgram` / `IssuePoints` / `RedeemPoints` / `ExpirePoints`, LG-215)

Points are a liability of the program, not of any cash account, so
they live in their own sub-ledger, strictly apart from cash balances:
issuing, redeeming, or expiring points moves no cash and books no
journal row, and `VerifyAccountingEquation` is unaffected. A program
fixes the cash value of a point (`CentsPerPoint`), the inactivity
window after which unused points expire (`InactivityDays`), and the
accounts credited on redemption (revenue/discount) and on expiry
(breakage). Every movement records both legs atomically — the
points-liability debit and the cash-value credit — and flows into
the audit log (`loyalty_points_issued` / `loyalty_points_redeemed` /
`loyalty_points_expired`); the movement log is queryable per
(account, program) via `LoyaltyMovements`.

```go
l.RegisterLoyaltyProgram(ledger.LoyaltyProgram{
    Name: "gold", CentsPerPoint: 10, InactivityDays: 30,
    RevenueAccount: "revenue-loyalty", BreakageAccount: "breakage-loyalty",
})
l.IssuePoints("acct-1", 250, "gold")   // balance: 250 points
m, _ := l.RedeemPoints("acct-1", 100, "gold")
// m.CashCents == 1000, credited (by valuation) to revenue-loyalty
l.PointsBalance("acct-1", "gold")      // 150
```

Rate changes never rewrite issued value: each issue mints a lot at
the program's then-current rate, and redemptions consume lots
oldest-first, valuing each lot at its own issue-time rate — so
re-registering a program at a new rate reprices future issues only.
Expiry is inactivity-based: `ExpirePoints(now)` writes off the whole
unused balance of an (account, program) pair whose last points
activity is strictly older than the program's window, valuing the
write-off at the lots' issue-time rates as breakage revenue. This is
orthogonal to dividend and rebate tiers (cash distributions, not
points) and to escheatment (LG-109, which remits dormant cash to the
state — points expiry writes off a merchant liability to the
merchant, never to the escheat path). Points state is in-memory only,
like payout instructions: programs, lots, and movements do not
round-trip through snapshots.

### Gift card float (Go API: `RegisterGiftCardConfig` / `IssueGiftCard` / `RedeemGiftCard` / `BreakageGiftCards`, LG-216)

A sold gift card is cash in and a promise out: the float is a
liability of the merchant, not revenue, so it lives in its own
sub-ledger, strictly apart from cash balances — issuing, redeeming,
or sweeping a card moves no cash and books no journal row, and
`VerifyAccountingEquation` is unaffected. A card records its face
value separately from its remaining balance, so the original value
stays queryable after partial redemptions; card numbers are unique,
and a redemption that empties a card exhausts it. Every movement
flows into the audit log (`gift_card_issued` / `gift_card_redeemed` /
`gift_card_breakage`); the movement log is queryable per card via
`GiftCardMovements`.

```go
l.RegisterGiftCardConfig(ledger.GiftCardConfig{
    DormancyDays: 365, BreakageBps: 5000,
    BreakageAccount: "breakage-giftcard", LiabilityAccount: "liability-giftcard",
})
l.IssueGiftCard("GC-1", 10000, "USD") // face 10000, balance 10000
l.RedeemGiftCard("GC-1", 4000)         // balance 6000, still active
l.GiftCardBalance("GC-1")              // 6000
```

Breakage is proportional, not all-or-nothing: `BreakageGiftCards(now)`
sweeps active cards whose last activity is strictly older than the
dormancy window and confirms `BreakageBps` of each card's remaining
balance as breakage revenue (floor division — 10001 cents at 5000 bps
confirms 5000, leaving 5001). A swept card is closed to further
redemption: swept to zero it is exhausted, otherwise it is expired
with the residual staying on the card as a liability — never remitted
to the escheat path (LG-109 remits dormant cash to the state;
breakage keeps the residual as the merchant's own liability). A card
is swept at most once, and a sweep with no config registered is an
empty report. This is orthogonal to loyalty points (LG-215, a points
liability) and to escheatment (LG-109, a cash remittance): gift
cards are a prepaid-cash liability. Card state is in-memory only,
like loyalty programs: cards, the config, and movements do not
round-trip through snapshots.

### Employee expense reimbursement (Go API: `SubmitExpense` / `ApproveExpense` / `RejectExpense` / `ReimburseExpense`, LG-217)

An employee expense claim moves through `pending -> approved ->
closed` (or `pending -> rejected`): submitting records the claim
and moves no money; deciding it requires an approver who differs
from the employee — an employee cannot approve or reject their own
claim — and a decided claim can never be re-decided; reimbursing
books one atomic journal entry, debit the configured expense
account and credit the configured employee-payable account, and
closes the claim, so the same expense can never be paid twice.
Claim numbers are unique, and the reimbursement entry ID is
`expense/<number>`.

```go
l.SetExpenseConfig(ledger.ExpenseConfig{
    ExpenseAccount: "travel-expense", EmployeePayableAccount: "payable-employees",
})
l.SubmitExpense("EXP-001", "alice", 42000, "USD", "travel") // pending
l.ApproveExpense("EXP-001", "bob")                          // approved (bob != alice)
l.ReimburseExpense("EXP-001") // journal: debit travel-expense / credit payable-employees, closed
```

Reimbursement is fail-closed without configured accounts, and
posts through the system path, so a frozen expense or payable
account refuses the payment and leaves the claim approved — payable
after the freeze lifts — instead of paying into a frozen account.
Every movement flows into the audit log (`expense_submitted` /
`expense_approved` / `expense_rejected` / `expense_reimbursed`);
the movement log is queryable per claim via `ExpenseMovements`,
and an employee's claims via `ExpensesByEmployee`. This is
orthogonal to the generic journal review (dual control over
journal entries themselves) and to scheduled transfers (a repeating
plan, not a single claim): this is the expense business flow.
Claim state is in-memory only, like gift cards: claims, the config,
and movements do not round-trip through snapshots, while the
journaled reimbursement rows do.

### Deferred revenue recognition (Go API: `ReceiveDeferredRevenue` / `RecognizeRevenue` / `TerminateDeferredRevenue`, LG-218)

A customer who pays upfront for a service delivered over time does
not create income on receipt: receipt books one atomic journal
entry, debit the configured cash account and credit the configured
deferred-revenue liability account, and opens a contract spanning a
caller-chosen number of periods. Revenue is recognized one period at
a time — each `RecognizeRevenue` call books debit liability / credit
revenue for exactly one period's share — so the caller drives timing
(one call per delivered period or completed milestone) and the ledger
never invents a calendar: `asOf` stamps the entry, it never decides
how many periods to recognize. Each non-final period recognizes
floor(total / periods); the final period true-ups to the remaining
balance, so the recognized total over the contract's life is exactly
the contract amount. Early termination settles the remainder by the
caller's explicit choice: refund (debit liability / credit cash, the
default) or recognize at once (debit liability / credit revenue).

```go
l.SetDeferredRevenueConfig(ledger.DeferredRevenueConfig{
    CashAccount: "cash-operating", LiabilityAccount: "deferred-revenue",
    RevenueAccount: "revenue-subscriptions",
})
c, _ := l.ReceiveDeferredRevenue("acme", 10001, "USD", 3) // active, recognized 0
l.RecognizeRevenue(c.ID, time.Now()) // 3333 (floor), then 3333, then 3335 true-up -> completed
l.TerminateDeferredRevenue(c.ID, "") // "" defaults to refund of the remainder
```

Booking is fail-closed without configured, distinct accounts, and
posts through the system path, so a frozen account refuses the
booking and leaves the contract untouched for retry. Every movement
flows into the audit log (`deferred_revenue_received` /
`deferred_revenue_recognized` / `deferred_revenue_terminated_*`);
the movement log is queryable per contract via
`DeferredRevenueMovements`, and a customer's contracts via
`DeferredRevenuesByCustomer`. This is orthogonal to the settlement
cutoff (a transfer's settlement timing, not income timing), to
scheduled transfers (a repeating plan, not one receipt's income),
and to accruals (income before cash, the opposite direction):
receipt here is cash before income. Contract state is in-memory
only, like expense claims: contracts, the config, and movements do
not round-trip through snapshots, while the journaled receipt,
recognition, and termination rows do.

`GET /deferred-revenues` (LG-579) lists every deferred revenue
contract sorted by contract ID (customer, total, currency, period
progress, recognized/remaining amounts, and lifecycle status) in a
`{"deferred_revenues": [...]}` envelope, with `?customer=`,
`?status=` (`active`, `completed`, `refunded`, or `recognized`; any
other value is 400), and `?currency=` filters that intersect; it is
a pure read that never recognizes a period or terminates a contract
— `RecognizeRevenue` and `TerminateDeferredRevenue` stay on the Go
API, and the per-contract movement log is not returned.
`GET /deferred-revenues/{id}` (LG-630) reads back one contract
(period progress, `remaining_cents`, lifecycle status) in a
`{"deferred_revenue": {...}}` envelope for finance or servicing
holding a contract ID, without exposing every other customer's
contracts in the full inventory; unknown IDs are 404, and the read
is pure — it never recognizes a period or terminates the contract,
so `periods_recognized` and `remaining_cents` are exactly as the
last Go API movement left them.

### ACH returns (dishonored entries / 退票拒付)

The other side of an ACH origination: the bank answers the NACHA
file with a return file when a receiver's bank dishonors an entry
(`R01` insufficient funds, `R02` account closed, … `R85`). The
return file is the same 94-character NACHA layout, with each
dishonored Entry Detail (6) followed by an Addenda Type 98 record
carrying the return reason code, the original entry's trace number,
and the original receiving DFI.

`POST /ach/returns` books a bank return file (JSON body
`{"file": "<94-char records joined by \n>"}`). The file parses with
`ledger.ParseNACHAReturn` — a malformed line or a reason code
outside `R01`–`R85` refuses the whole file with `400` (fail-loud: a
return that goes unbooked would leave the books claiming money that
never moved). Entries with no 98 addenda are not returns and are
skipped. Each return is then matched to its payout by the entry's
individual ID (stamped by `ledger.PayoutToNACHAEntry`) and applied
through `ledger.ProcessACHReturns`:

- the payout must be submitted (its clearing entry journaled), else
  a per-item rejection;
- the return amount must equal the clearing entry's amount (a
  mismatch is a per-item rejection — the return is evidence about a
  different entry);
- the clearing entry is reversed through `ReverseEntry` with the
  deterministic idempotency key
  `ach-return/<trace>/<reason>/<payout>` — replays return
  `duplicate: true` and book nothing new;
- a **return of a return** (二次退回) is explicitly rejected per
  item: the clearing entry is already a reversal, or already
  carries one — NACHA forbids returning a returned entry, and the
  ledger cannot correct twice.

Processing is per-item: one bad return is recorded in its item's
`error`, the others still book. Every first-time return emits an
`ach_return` audit event (reason code, trace, payout ID, reversal
ID — the original clearing row, the reversal row, and the
`reversal_of` entry link all stay in the journal, so the dishonored
payout leaves a fully reconcilable trail) and bumps
`ledger_ach_returns_total{reason_code}` on `GET /metrics`. Go ledger
API plus this operator endpoint (the `x-ledger-actor` header lands
in the hash-chained audit events).

```bash
curl -s -X POST localhost:8080/ach/returns \
  -H 'x-ledger-actor: ops' \
  -d '{"file": "<the bank return file>"}'
# 200 {"results":[{"payout_id":"po-1","reason_code":"R01",
#      "trace_number":"121042880000001",
#      "reversal_id":"payout/po-1/clearing/reversal",
#      "amount_cents":250000,"duplicate":false}]}
```

Status codes: `200` with the per-item results (a rejected return
carries its error in the item, not in the status); `400` malformed
return file, invalid reason code, or a file with no returns.

### FedNow inbound instant-payment receipts (pacs.008 / 入账通知)

The other side of an instant payment: FedNow settles in seconds and
the receiving bank learns about it from a `pacs.008.001.08`
(`FIToFICstmrCdtTrf`) message — one `CdtTrfTxInf` per credit
transfer, carrying the `EndToEndId`, the settlement amount, and the
debtor/creditor accounts.

`POST /fednow/pacs008` books a pacs.008 notification (JSON body
`{"pacs008": "<the XML document>"}`). The document parses with
`ledger.ParsePacs008` — namespace-tolerant across
`pacs.008.001.xx` revisions, one item per `CdtTrfTxInf`; a malformed
document refuses the whole request with `400` (fail-loud: an
unbooked receipt would leave the books understating what the bank
received). Each item is then applied with
`ledger.ProcessPacs008`:

- the item's `EndToEndId` is associated with the originating
  transfer/payout via its idempotency key (payout by ID, then payout
  by idempotency key, then transfer by idempotency key, then transfer
  by ID — the same convention the pain.001 export uses for
  `EndToEndId`);
- when an original is found, the notification amount/currency must
  equal the original's and the payee must be one of the original's
  accounts, else an explicit per-item rejection;
- without an association, the payee must already be a known ledger
  account (an inbound payment cannot create a ledger identity out
  of thin air);
- the receipt books a payee-inflow entry
  (`fednow-pacs008/<endtoendid>`, idempotent across replays)
  against the configured FedNow settlement account
  (`ledger.SetFedNowSettlementAccount` — unset is fail-closed,
  like the ECL and webhook booking accounts);
- the entry goes through the full `Post` gate (balance rules,
  velocity checks, posting rules), and the operator identity from
  `x-ledger-actor` lands in the hash-chained
  `fednow_pacs008_posted` / `fednow_pacs008_rejected` audit events.

Processing is per-item: one bad notification is recorded in its
item's error, the others still book. Receipts bump
`ledger_fednow_postings_total`; rejections bump
`ledger_fednow_rejections_total{reason}` on `GET /metrics`. Go ledger
API plus this operator endpoint.

```bash
curl -s -X POST localhost:8080/fednow/pacs008 \
  -H 'x-ledger-actor: ops' \
  -d '{"pacs008": "<the pacs.008 document>"}'
# 200 {"results":[{"end_to_end_id":"E2E-1","entry_id":
#      "fednow-pacs008/E2E-1","amount_cents":25000,
#      "currency":"USD","payee_account":"acct-payee",
#      "duplicate":false}]}
```

Status codes: `200` with the per-item results (a rejected item
carries its error in the item, not in the status); `400` malformed
document or empty document.

### Installment plans (分期)

A BNPL-style scheduled receivable: `OpenInstallmentPlan` splits a
principal into `NumPeriods` equal collections from a payer to a payee on
a `monthly` / `weekly` / `daily` billing rule anchored at `FirstDueAt`.
Each period collects `⌊principal/periods⌋`, the final period absorbing
the division remainder so the periods sum to exactly the principal — no
dust created or lost. `InstallmentsDue(now)` is the sweeper: it books
every period whose due date has arrived through the existing atomic
`Post` path, one journal row per period as of its due date (a late
sweep backdates honestly — the obligation existed at the due date).
Collections follow the transfer convention (payee debited, payer
credited).

Lifecycle: `active → overdue → active → completed`, plus
`active|overdue → settled_early` via `SettleInstallmentEarly`, which
closes the plan in one row for the remaining principal, and
`active|overdue → cancelled` via `CancelInstallmentPlan` (LG-361),
which ends the plan without settling the remainder: posted periods
stay booked, future periods and late fees stop. A rejected
period posting (frozen account, overdraft, …) moves the plan to
`overdue` and stops that plan's sweep — later periods wait rather than
skipping the queue; a later sweep that posts every outstanding period
recovers it to `active`. Every transition emits an audit event
(`installment_overdue`, `installment_recovered`, `installment_completed`,
`installment_settled_early`, `installment_plan_cancelled`,
`installment_plan_open`). Re-cancelling a terminal plan (completed,
settled early, or already cancelled) returns it unchanged.

Idempotency: period rows carry the deterministic entry ID and
idempotency key `installment/<plan-id>/<seq>` (early-settle:
`installment/<plan-id>/early-settle`), so a blind scheduled sweeper
replays original rows instead of double-booking; plan opens carry their
own key namespace honoring `LEDGER_IDEMPOTENCY_TTL`. Plans are
in-memory only and do not round-trip through disaster-recovery
snapshots — the journaled period rows do, so the money is safe.

`GET /installment-plans` (LG-572) lists every plan sorted by ID
(status, rule, currency, and `posted_periods` progress included)
in an `{"installment_plans": [...]}` envelope, with `?status=`
(`active`/`overdue`/`settled_early`/`completed`/`cancelled`),
`?rule=` (`monthly`/`weekly`/`daily`), and `?currency=` filters
intersecting; it is a pure read that never sweeps due periods —
opening, sweeping, early settlement, and cancellation stay on the
Go API.
`GET /installment-plans/{id}` (LG-629) reads back one plan
(terms, status, `posted_periods`) in an
`{"installment_plan": {...}}` envelope for servicing or
collections holding a plan ID, without exposing every other
customer's payer/payee in the full inventory; unknown IDs are
404, and the read is pure — it never sweeps due periods, so a
due-but-unswept plan still reads `active` until
`InstallmentsDue` runs on the Go API.

**Rule amendment (LG-264):** `AmendInstallmentPlanRule` revises a
live plan's billing rule in place — the first installment-plan
revision, following the transfer-schedule amendments (LG-253–LG-263):
only active or overdue plans may be amended (completed or
settled_early plans fail closed with `ErrInstallmentBadTransition`);
the new rule reuses the creation gate, so anything other than
`monthly` / `weekly` / `daily` fails with `ErrInvalidInstallmentRule`.
Only Rule changes — principal, period count, first due date,
currency, legs, status, and posted periods are untouched, and period
amounts never move (they depend only on principal and period count:
floor division with the final period absorbing the remainder). The
sweeper reads the live rule at sweep time, so the new rule governs
unposted periods from the next sweep — an unposted period already due
under the new rule books normally — while already-posted periods are
journaled rows that are never rewritten. Amending to the current rule
is a no-op that emits no audit event; a real revision is audited as
`installment_rule_amended` (previous and new rules, posted-period
count). (Payments fintech: installment governance.)

**First-due-date amendment (LG-265):** `AmendInstallmentPlanFirstDueAt`
revises a live plan's first due date in place, alongside the rule
amendment (LG-264): only active or overdue plans may be amended
(completed or settled_early plans fail closed with
`ErrInstallmentBadTransition`); the new date reuses the creation
gate, so a zero time fails with `ErrInvalidInstallmentFirstDueAt`.
Only FirstDueAt changes — principal, period count, rule, currency,
legs, status, and posted periods are untouched, and period amounts
never move (they depend only on principal and period count). The
sweeper reads the live first due date at sweep time, so the new date
governs unposted periods from the next sweep — an unposted period
already due under the new date books normally — while already-posted
periods are journaled rows that are never rewritten. Moving the
anchor later can leave an unposted period's due date earlier than an
already-posted one; the due date only decides sweep release order and
never reorders posted history. Amending to the current first due date
is a no-op that emits no audit event; a real revision is audited as
`installment_first_due_at_amended` (previous and new first due dates,
posted-period count). (Payments fintech: installment governance.)

**Currency amendment (LG-266):** `AmendInstallmentPlanCurrency`
revises a live plan's settlement currency in place, alongside the rule
(LG-264) and first-due-date (LG-265) amendments: only active or
overdue plans may be amended (completed or settled_early plans fail
closed with `ErrInstallmentBadTransition`); the new currency reuses
the creation gate, so an empty code normalizes to the default currency
(USD) and anything that is not a three-letter uppercase ISO 4217 code
fails with `ErrInvalidCurrency`. Only Currency changes — payer, payee,
principal, period count, rule, first due date, legs, status, and
posted periods are untouched, and period amounts never move (they
depend only on principal and period count). The sweeper reads the live
currency at sweep time, so the new currency governs unposted periods
from the next sweep — an unposted period already due under the new
currency books normally — while already-posted periods are journaled
rows whose currency and amounts are never rewritten. The ledger books
per (account, currency), so a plan that changes currency mid-flight
simply accrues its remaining periods in the new currency; the old
currency's posted rows stay exactly where they were. Amending to the
current currency (after normalization) is a no-op that emits no audit
event; a real revision is audited as `installment_currency_amended`
(previous and new currencies, posted-period count). (Payments fintech:
installment governance.)

**Principal amendment (LG-284):** `AmendInstallmentPlanPrincipal`
revises a live plan's principal in place, alongside the rule (LG-264),
first-due-date (LG-265), and currency (LG-266) amendments: only
active or overdue plans with zero posted periods may be amended
(completed or settled_early plans fail closed with
`ErrInstallmentBadTransition`, and so do plans that have already
posted a period — moving the principal then would restate journaled
history, which is out of scope); the new principal reuses the
creation gate, so a non-positive principal fails with
`ErrInvalidInstallmentAmount`. Only PrincipalCents changes — payer,
payee, period count, rule, first due date, currency, legs, status,
and posted periods are untouched. Period amounts are derived live
from principal and period count (floor division, final period absorbs
the remainder), so the new principal governs every period from the
next sweep and the periods still sum to exactly the new principal;
with zero posted periods there is no posted history to reconcile.
Amending to the current principal is a no-op that emits no audit
event; a real revision is audited as
`installment_principal_amended` (previous and new principals,
posted-period count, always zero). (Payments fintech: installment
governance.)

**Period-count amendment (LG-285):** `AmendInstallmentPlanNumPeriods`
revises a live plan's period count in place, alongside the rule (LG-264),
first-due-date (LG-265), currency (LG-266), and principal (LG-284)
amendments: only active or overdue plans with zero posted periods may be
amended (completed or settled_early plans fail closed with
`ErrInstallmentBadTransition`, and so do plans that have already posted
a period — moving the period count then would restate journaled
history, which is out of scope); the new count reuses the creation
gate, so a count below 1 fails with `ErrInvalidInstallmentPeriods`.
Only NumPeriods changes — payer, payee, principal, rule, first due
date, currency, legs, status, and posted periods are untouched. Period
amounts are derived live from principal and period count (floor
division, final period absorbs the remainder) and due dates from the
live first due date and rule, so the new count governs every period
from the next sweep and the periods still sum to exactly the principal
over exactly the new number of periods; with zero posted periods there
is no posted history to reconcile. Amending to the current period
count is a no-op that emits no audit event; a real revision is audited
as `installment_num_periods_amended` (previous and new period counts,
posted-period count, always zero). (Payments fintech: installment
governance.)

**Payer/payee amendment (LG-286):** `AmendInstallmentPlanPayer` and
`AmendInstallmentPlanPayee` revise a live plan's payer or payee in
place, alongside the rule (LG-264), first-due-date (LG-265), currency
(LG-266), principal (LG-284), and period-count (LG-285) amendments:
only active or overdue plans with zero posted periods may be amended
(completed or settled_early plans fail closed with
`ErrInstallmentBadTransition`, and so do plans that have already
posted a period — moving the parties then would restate journaled
history, which is out of scope); each new party reuses the creation
gate, so an empty payer fails with `ErrEmptyInstallmentPayer`, an
empty payee with `ErrEmptyInstallmentPayee`, and a payer equal to the
live payee (or a payee equal to the live payer) with
`ErrInstallmentSameAccount`. Each method moves exactly one party —
payer or payee — and leaves the other alone; principal, period count,
rule, first due date, currency, legs, status, and posted periods are
untouched. The sweep reads the live parties at post time (debit the
payee, credit the payer), so the new parties govern every period from
the next sweep and the periods still sum to exactly the principal,
just against the new accounts; with zero posted periods there is no
posted history to reconcile. Amending to the current party is a no-op
that emits no audit event; a real revision is audited as
`installment_payer_amended` or `installment_payee_amended`
(previous and new party, posted-period count, always zero).
(Payments fintech: installment governance.)

### Installment late fees (LG-150)

Overdue money is free money for the payer — unless the plan opts in:
`SetInstallmentLateFee(planID, InstallmentLateFeeRule)` arms one plan
with a late-fee rule (`{fee_account, daily_rate_bps, fixed_cents_per_day,
max_total_cents}`), and `AccrueInstallmentLateFees(asof)` books one
day's fee per overdue-but-unposted period on every sweep:

```go
l.SetInstallmentLateFee("ip-2026-001", ledger.InstallmentLateFeeRule{
    FeeAccount:       "fee-income",
    DailyRateBps:     2400,  // 24% annual, pro-rata per 365-day year
    FixedCentsPerDay: 50,    // flat penalty on top, plan currency cents
    MaxTotalCents:    5000,  // per-period cap, net of reversals; 0 = uncapped
})
```

Each fee is an ordinary journal row — debit `fee_account`, credit the
plan's payer (the fee-leg direction used everywhere) — with the
deterministic ID `installment-latefee/<plan-id>/<seq>/<YYYY-MM-DD>`
(UTC), so a day's sweep is idempotent: replays return the same rows
with `duplicate: true`. Fees post through the full Post gate order
(field validation, idempotency replay, chart direction, frozen,
overdraft, daily-limit, period) via `postSystemLocked`, never through
posting rules or dual-control review — a frozen payer, overdraft, or
closed period blocks the fee like any other booking, and a failed fee
is reported on the result while the sweep continues with the next
period. The rule is validated at set time (plain account name, rate in
`[0,10000]` bps, non-negative fixed/cap, and it must actually charge
something); `ClearInstallmentLateFee` removes it (already-booked rows
are real history and stay), and `InstallmentLateFee` reads it back.
Set/clear emit `installment_late_fee_set` /
`installment_late_fee_cleared` audit events; the rule is structural
configuration, like the other operator knobs — no version bump, no
snapshot round-trip.

Late fees are bookkeeping, not collections: the LG-118 dunning
escalations (reminders, suspension threats, legal holds) are the
operational counterpart and stay untouched.

### Credit lines (授信)

`POST /credit-lines` grants a per-account, per-currency credit line
(`limit_cents`, `rate_bps`) — the overdraft-floor counterpart to term
deposits. For an overdraft-protected account the balance floor drops
from `0` to `−limit` in the line's currency: postings are rejected only
when `balance < amount + floor`, i.e. the balance may rest exactly at
`−limit` but never below. Breaching the floor returns the dedicated
`ErrCreditLimitExceeded` (`422`) rather than the plain
`ErrAccountOverdraft`, so clients can distinguish "overdrawn" from
"past the credit line"; accounts without a line keep the zero floor
unchanged. The floor is strictly per-currency (a USD line does not cover
EUR postings), unprotected accounts ignore the line for posting but still
track utilization, and a frozen account stays fully blocked — the line
never un-freezes anything.

Grants are create-only: a second grant for the same account+currency
returns `409` (`ErrCreditLineExists`); adjust with `POST
/credit-lines/reduce`, which lowers the limit (rejecting any limit below
current utilization with `422`, `ErrCreditLineBelowUtilization`) and
revokes the line entirely at `0` (`GET` then returns `404`).
`AmendCreditLineRate` reprices a granted line's annual rate in place
(1–10000 bps, the same gate as granting; unknown lines fail closed)
without touching the limit, the utilization, or `GrantedAt`: interest
already journaled stays journaled, and the next `accrue-interest` call
prices the current utilization at the new rate, because accrual reads
the live rate — re-running an old day replays the original row at the
old rate. The revision is audited as `credit_line_rate_amended` and
rides the line record through snapshots.
`AmendCreditLineLimit` revises a granted line's limit in place, in
either direction — the raise no earlier path offered, since granting
is create-only and reducing only lowers (to revocation at zero).
The new limit must be positive (zero still means revoke via reduce)
and must not sit below the current utilization, with the original
limit untouched on any refusal; only the limit changes, never the
rate or `GrantedAt`. The overdraft floor reads the live line, so the
new limit gates the very next posting — a raise immediately widens
the floor, a lowering immediately tightens it — while postings
already journaled stay put. The revision is audited as
`credit_line_limit_amended` and rides the line record through
snapshots. `GET
/credit-lines?account=&currency=` reports `limit_cents`, `used_cents`
(the negative-balance portion in that currency), and
`available_cents`. `GET /credit-lines/list` inventories the whole
book in one read — `{"credit_lines": [...]}` sorted by
(account, currency), each row carrying the single-line read's fields
(`account`, `currency`, `limit_cents`, `used_cents`,
`available_cents`, `rate_bps`, `granted_at`), empty book as `[]` —
so credit operations can inventory every granted line without
guessing account names. `POST /credit-lines/accrue-interest` books one day
of interest on the utilization —
`⌊used × rate_bps / 10000 / 365⌋`, debit the interest-income account /
credit the borrower, deterministic ID
`credit-interest/<account>/<currency>/<YYYY-MM-DD>` — and is
fail-closed: it requires the income account
(`LEDGER_CREDIT_INTEREST_INCOME`, `500` unconfigured) and rejects an
interest charge that would itself breach the floor with
`ErrCreditLimitExceeded` instead of posting it. Lines and the income
account round-trip through snapshots and are disclosed in the reconcile
report's `credit_lines` section.

```bash
curl -s -X POST localhost:8080/credit-lines \
  -d '{"account":"trader","limit_cents":50000,"currency":"USD","rate_bps":800}'
# 201 {"account":"trader","currency":"USD","limit_cents":50000,"rate_bps":800,...}
curl -s "localhost:8080/credit-lines?account=trader&currency=USD"
# {"account":"trader","limit_cents":50000,"used_cents":40000,"available_cents":10000}
curl -s localhost:8080/credit-lines/list
# {"credit_lines":[{"account":"trader","currency":"USD","limit_cents":50000,"used_cents":40000,"available_cents":10000,"rate_bps":800,...}]}
curl -s -X POST localhost:8080/credit-lines/reduce \
  -d '{"account":"trader","currency":"USD","limit_cents":0}'   # revoke
# 200 {"revoked":true,...}
```

Status codes: `201` first grant / `200` reduce; `400` malformed request
or bad account/currency/rate; `404` unknown line; `409` duplicate grant;
`422` reducing below utilization, interest breaching the floor, or
posting past the credit limit.


### Collateral (抵押品)

账户可以质押表外资产（ledger 不记账的证券、存货、应收账款等）来覆盖
其透支提用。与授信（credit line）正交：授信决定余额**最低能到多负**
（提用上限），抵押品决定透支部分**必须有多少价值覆盖**（覆盖率下限）。
账户可以只配其一、两者都配、或都不配。

Go: `ledger.PledgeCollateral(account, assetID, quantity,
unitValueCents, haircutBps)` 质押（同 `(account, asset)` 累积，追加时按
新单价/折扣率 mark-to-market，保留原 `PledgedAt`）；
`ledger.ReleaseCollateral` 部分/全部释放（超额释放 fail-closed）；
`ledger.RevalueCollateral` 市值重估；
`ledger.AmendCollateralHaircut(account, assetID, newHaircutBps)` 原位修订
折扣率（只改 `HaircutBps`，数量/单价/`PledgedAt` 不动；与当前值相同为
no-op，不写审计；上调折扣可能立即触发 margin call，返回调用方）；
`ledger.SetCollateralRequirement(account, currency, minCoverageBps)`
设置最低覆盖率（basis points，`12500` = 125%；`0` 清除）。

每笔质押资产的有效价值 = `⌊quantity × unitValueCents × (10000 −
haircutBps) / 10000⌋`（溢出安全，饱和不回绕），`haircut` 为该资产的
风险折扣（波动大的资产折扣高）。覆盖率按 `(account, currency)` 计算：
`drawn` = 该币种余额的负数部分（与授信共用 utilization 定义），
`coverage = effective × 10000 / drawn`。**新增提用**（Post / PostTransfer /
batch / review 结算的 payer 流出）使预计 `drawn × minCoverageBps /
10000` 超过有效抵押时，以 `ErrInsufficientCollateral` 拒绝（`422`，
计数器 `ledger_collateral_rejections_total`），不记账、不 bump version。
batch 按顺序模拟（防拆单绕过），review 结算按当前状态重检，dry-run
走同一 gate。

市值重估/释放/上调覆盖率导致覆盖率跌破要求时触发 **margin call**：
调用返回 `MarginCall{account, currency, effective, drawn, coverageBps,
requiredBps}`（告警惯例：返回结构体，不另设通道），同时记
`collateral_margin_call` 审计事件。`ledger.CheckMarginCall` 随时查询
当前是否触发。抵押物单价以被评估的 requirement 币种计价（多币种账户
逐币种重估；模块**不**做静默 FX 折算）。质押与覆盖率要求随灾难恢复
快照往返（config 行），不进对账报告。HTTP：`GET /collateral/{account}`
列出该账户全部质押头寸（按 asset ID 排序，信封
`{"account": ..., "positions": [...]}`；无头寸含未知账户返空表不
`404`，纯只读不算覆盖率汇总）；`GET /collateral/{account}/coverage`
回读覆盖率（`?currency=` 可选，空为默认币种 USD 并回显解析后币种；
信封 `{"account", "currency", "effective_cents", "drawn_cents",
"coverage_bps", "min_coverage_bps", "margin_call"}`，无提用时
`coverage_bps` 为 `-1`；`margin_call` 由读值纯算，不调会落
`collateral_margin_call` 审计的 `CheckMarginCall`，纯只读不触发
不记录 margin call；该币种无覆盖率要求含未知账户返 `404`）；`GET
/collateral/{account}/{asset}` 单条回读一个质押头寸（信封
`{"collateral": {...}}`，含 quantity、unit_value_cents 与当前
haircut_bps；两段 TrimSpace 后任一为空返 `400`，未质押返 `404`；
字面段 `coverage` 仍归上面的覆盖率路由，名为 `coverage` 的资产
不经此读；纯只读不落审计、不 bump version）；`POST
/collateral/{account}/{asset}/haircut` 修订折扣率（body
`{"haircut_bps": N}`；未知质押 `404`，折扣越界 `422`；返回修订后质押
与触发的 margin call）。

```go
l.PledgeCollateral("trader", "bond-2028", 10, 10000, 2500) // 有效 75000c
l.SetCollateralRequirement("trader", "USD", 12500)          // 125%
// 提用 50000 -> drawn 50000，需 62500 <= 75000：通过
// 提用 100000 -> drawn 100000，需 125000 > 75000：422
```

### ECL provisions (预期信用损失)
`POST /ecl/exposures` registers a manual credit exposure for an obligor
without a credit line (`exposure_cents`, `days_past_due`) — the
standalone source. Where a credit line exists, its drawn utilization is
the exposure instead (no registration needed); a manual exposure on the
same obligor takes precedence. `POST /ecl/exposures/dpd` updates the
days-past-due tracking on either source.

`POST /ecl/provisions` books one day's IFRS 9 expected credit loss:
the exposure is staged 1/2/3 by days past due under the configurable
`ECLStageConfig` (default 30/90-day buckets, 1%/10%/50% provision
rates; `POST /ecl/config` replaces it after validation), and the
provision is `⌊exposure × stage_rate_bps / 10000⌋`, debit the
credit-loss expense account / credit the loss-allowance account, under
the deterministic ID `ecl/<account>/<currency>/<YYYY-MM-DD>` — a day's
run is idempotent, replays return the original row with `200`. Both
booking accounts are fail-closed (`LEDGER_ECL_EXPENSE`,
`LEDGER_ECL_ALLOWANCE`; `500` unconfigured), dust provisions book
nothing (`400`), and stage changes emit `ecl_stage_migration` audit
events. `GET /ecl/exposures` lists the tracked exposures as a bare
array; `?stage=1|2|3` narrows it to one IFRS 9 stage for provisioning
review (missing/empty lists everything, any other value is `400`
invalid stage, no match is `[]`), and `?account=` narrows it to one
obligor across every currency (exact, case-sensitive, trimmed;
missing/empty/whitespace-only lists everything, an unknown account
is `[]`), and `?currency=` narrows it to one currency across every
obligor (exact, case-sensitive, no normalization, trimmed;
missing/empty/whitespace-only lists everything, an unknown or
lowercase currency is `[]`); present filters compose as an
intersection, still a bare array with no total); the
reconcile report discloses every exposure's stage/exposure/provisioned
figures plus the per-currency provision-coverage ratio
(`provisioned/exposure`).

```bash
curl -s -X POST localhost:8080/ecl/exposures \
  -d '{"account":"borrower","currency":"USD","exposure_cents":100000,"days_past_due":45}'
# 201 {"account":"borrower","stage":2,...}
curl -s -X POST "localhost:8080/ecl/provisions?asof=2026-04-02T09:00:00Z" \
  -d '{"account":"borrower","currency":"USD"}'
# 201 {"id":"ecl/borrower/USD/2026-04-02","amount_cents":10000,...}
```

Status codes: `201` first provision / `200` replay; `400` malformed
request, invalid stage config, or dust provision; `404` no tracked
exposure; `500` unconfigured expense/allowance account.

### Multi-currency

Every entry carries a `currency`: a three-letter uppercase ISO 4217 code
(`USD`, `EUR`, `CNY`, …). The field is optional on input — omitting it
books the entry in the default currency, `USD` — and anything else must
be exactly three ASCII uppercase letters, otherwise the post is rejected
with `400`. The ledger normalizes the code before committing, so the
journal, the idempotency index, and the tamper-evident audit-chain hash
all store the canonical code.

```bash
curl -s -X POST localhost:8080/entries \
  -d '{"debit_account":"cash","credit_account":"equity","amount_cents":2000,"currency":"EUR"}'
# 201 {"id":"...","debit_account":"cash","credit_account":"equity","amount_cents":2000,"currency":"EUR",...}
```

Balances, debit totals, and credit totals are tracked per **(account,
currency)** pair, so one account can hold USD, EUR, and CNY side by side
without the currencies ever mixing. The accounting equation is verified
**per currency, never across them** — adding USD cents to EUR cents would
be meaningless, so each currency's books must balance on their own.
`GET /accounts/{id}/trial-balance` reports the default-currency view on
top and a `by_currency` breakdown of every currency the account holds;
`POST /reconcile` adds a `currency_totals` rollup with per-currency
debit/credit sums.

`POST /transfers` accepts the same `currency` field and books **every
leg — principal and fee — in that one currency**, unless `to_currency`
names a different settlement currency: a **cross-currency transfer**
converts at the configured rate for the `(currency, to_currency)` pair
(see below). Malformed codes are rejected with `400`; both are counted in
`ledger_currency_rejections_total`.

#### FX transfers

Set `to_currency` (different from `currency`) and the ledger converts:
the payee is debited the converted amount in the target currency while
the payer is credited the original amount in the source currency, with
the FX clearing account as the counterparty of both legs. The conversion
is `floor(amount * rateNum / rateDen)` in exact 128-bit integer
arithmetic — no float64 ever touches money, and an overflowing conversion
is rejected before booking. The receipt discloses the conversion in its
`fx` field (currencies, rate, converted amount, and the ledger version at
which the rate took effect).

```bash
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"fx-001","from_account":"alice","to_account":"erin","amount_cents":10000,"currency":"USD","to_currency":"EUR"}'
# 201 {...,"fx":{"from_currency":"USD","to_currency":"EUR","rate_num":108,"rate_den":100,"converted_cents":10800,...}}
```

Each currency's books stay balanced independently: the two journal
entries (`<transfer_id>` in the target currency, `<transfer_id>/fx` in
the source currency) each debit and credit within one currency, so
`VerifyAccountingEquation` and the audit chain cover FX transfers with no
special cases. The fee leg, when present, is charged in the **source**
currency on top of the amount; overdraft and daily-limit checks guard the
payer's source-currency total outflow (amount + fee) — a EUR balance can
never cover a USD outflow. A pair with no configured rate is rejected
with `422`; a transfer with no FX account (neither `fx_account` on the
request nor `LEDGER_FX_ACCOUNT` configured) is rejected with `400`.

Rates are opt-in structural config, directional (`USD→EUR` and `EUR→USD`
are independent), and settable at runtime via `SetFXRate` (Go API) or
`LEDGER_FX_RATES` at startup:

```bash
LEDGER_FX_ACCOUNT="fx-pnl" \
LEDGER_FX_RATES="USD:EUR=108/100,USD:CNY=720/100" ./ledger-api-go
#   1 USD = 1.08 EUR, 1 USD = 7.20 CNY
```

A malformed rate table fails the startup fast. Rates survive
disaster-recovery snapshots (with their effective versions) and are
listed in the `POST /reconcile` report's `fx_rates` section. Cross-currency
attempts are counted in `ledger_fx_transfers_total`.

The conversion price is **locked at request admission**: `POST /transfers`
snapshots the effective rate before taking the write lock, and the
transfer settles at that admitted price even if the rate table moves
before commit (a `SetFXRate` between admission and commit is a real
window — both mutate under the same lock). The drift between the live
rate and the admitted quote is measured in basis points (exact `big.Rat`
math): the receipt discloses `fx.slippage_bps` plus the admitted quote
(`fx.admitted_rate_num/den`, `fx.admitted_effective_version`,
`fx.admitted_at`), and the `transfer` audit event seals the full detail
(`admitted_rate`, `committed_rate`, `slippage_bps`, and the caller's
`max_slippage_bps` when set). The opt-in `max_slippage_bps` request field caps the
drift: a transfer whose live rate moved past the cap is rejected with
`422` and records nothing. A negative cap is rejected with `400`. A
conversion that settled at an approved manual rate override keeps the
override's full provenance (`proposed_by`, `approved_by`, `reason`) in
the `fx_rate_overridden` audit event.

#### Two-sided dealing prices and spread P&L

A rate can carry two-sided dealing prices on top of the reference mid:
`SetFXBidAskRate(from, to, bidNum, bidDen, askNum, askDen)` installs a
bid and an ask with `0 < bid ≤ mid ≤ ask` (exact rational checks — a
spread that doesn't bracket the mid is rejected), or
`TwoSidedFromMidSpread(midNum, midDen, spreadBps)` derives an exact
symmetric quote from a mid plus a spread width in basis points. A rate
without bid/ask is mid-only and behaves exactly as before.

A cross-currency transfer names its dealing side with `fx_side`:
`"sell"` (the default) converts at the **bid**, `"buy"` at the
**ask**. Anything else is a `400`. The spread — `floor(amount·mid) −
floor(amount·bid)` on a sell, `floor(amount·ask) − floor(amount·mid)`
on a buy — books as its own double-entry leg `<transfer_id>/spread`:
debit the FX account, credit the FX spread-income account (the
transfer's `fx_income_account`, or the ledger-wide account), in the
target currency. Each currency's books stay balanced independently, and
the dealer's revenue lands in a real income account instead of hiding
in the clearing account. A positive spread with no usable income
account is rejected with `400` before anything is recorded
(fail-closed); a zero spread (mid-only rate, active override, or dust)
books no leg.

The ledger-wide income account is revisable at runtime:
`SetFXIncomeAccount(a)` (and `SetFXIncomeAccountCtx` with per-call
operator attribution) swaps it in place — an empty account clears it,
an account equal to the FX clearing account is rejected, and revising
to the current value is a no-op. The next cross-currency transfer
credits its spread leg to the new account (a transfer's own
`fx_income_account` still wins); already-journaled legs are untouched,
and the change is audited as `fx_income_account_amended`. The amended
value rides snapshots like the original.

The ledger-wide clearing account is likewise revisable at runtime:
`SetFXAccount(a)` (and `SetFXAccountCtx` with per-call operator
attribution) swaps it in place — an empty account clears it, an
account equal to the FX spread-income account is rejected, and
revising to the current value is a no-op. The next cross-currency
transfer settles its clearing legs through the new account (a
transfer's own `fx_account` still wins); already-journaled legs are
untouched, and the change is audited as `fx_account_amended`. The
amended value rides snapshots like the original.

The receipt's `fx` field discloses `direction`, the mid, the full
two-sided quote, `spread_bps` (exact `big.Rat`), `spread_cents`, and
`fx_income_account`; the `transfer` audit event seals the same detail.
`POST /reconcile` reports the realized per-currency spread P&L in
`fx_spread_pnl` (settled legs, net of direct reversals), and
`ledger_fx_spread_bookings_total` / `ledger_fx_spread_cents_total`
count the bookings. The admission quote is side-correct (the slippage
gate measures drift on the dealing price), provider feed quotes stay
mid-only, and the triangular-consistency scan keeps checking the mids —
a mid-consistent table can't offer the customer a triangular arbitrage.

```bash
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"fx-002","from_account":"alice","to_account":"erin","amount_cents":10000,"currency":"USD","to_currency":"EUR","fx_side":"sell"}'
# 201 {...,"fx":{"direction":"sell","bid_num":108,"bid_den":100,"ask_num":112,"ask_den":100,"spread_bps":363,"spread_cents":200,...}}
```

#### FX limit orders (Go API: `PlaceLimitOrder`)

A market order converts at the live rate; a **limit order** parks a
price instruction in the ledger and waits: convert `amount_cents` of
`from_currency` into `to_currency` for `from_account` →
`to_account`, but only when the market reaches the caller's limit. The
order book is swept explicitly with `MatchLimitOrders(now)` — no
background goroutines — and a triggered fill settles through the same
FX transfer path as a market order (same legs, same fee/overdraft/
daily-limit gates, same audit chain), so the two are orthogonal by
construction: limit orders add *timing*, not a second settlement
engine.

Side semantics follow the dealing convention: a **sell** order (the
customer sells the source currency) triggers when the market **bid**
reaches the limit price and settles at the bid; a **buy** order (the
customer buys the target currency) triggers when the market **ask**
falls to the limit and settles at the ask. The limit is an integer
ratio in target-per-source currency (the rate-table convention) and
every comparison is exact rational math — no float64 touches the
price, and the touch test uses the side's dealing price, never the
mid.

Fills may be partial: a fill is bounded by the payer's available
source-currency balance, so one order can accumulate several fills
across sweeps while the remainder keeps resting ("fund and fill"); the
order leaves the book as `filled` only when the full amount is
converted. An order with `expiry` set is auto-cancelled by the sweep
once the deadline passes (checked before the touch, so an expired
order never fills); manual `CancelLimitOrder` succeeds only from the
`pending` state. A pending order that already carries an expiry can
have that deadline lengthened in place with `ExtendLimitOrderExpiry`
(the new deadline must be strictly later than the current one and in
the future; no-expiry, filled, cancelled, and expired orders are
rejected; the limit price, amount, fills, and state are untouched;
audited as `fx_limit_order_expiry_extended`); the sweep reads the live
deadline, so an extended order survives sweeps up to its new deadline.
A pending order's trigger price can be revised in place with
`AmendLimitOrderPrice` (the new limit must be a positive ratio;
filled, cancelled, and expired orders are rejected; the currency
pair, side, amount, fills, state, and expiry are untouched; audited
as `fx_limit_order_price_amended`); the sweep reads the live limit,
so an amended order triggers at its new price on the next sweep.
A pending order's total size can be revised in place with
`AmendLimitOrderAmount` (the new amount must be positive and at
least the amount already filled; filled, cancelled, and expired
orders are rejected; the currency pair, side, limit price, fills,
state, and expiry are untouched; audited as
`fx_limit_order_amount_amended`); the sweep reads the live
remainder, so an amended order fills up to its new size on the
next sweep. A pending order's deadline can be set to an absolute
instant with `AmendLimitOrderExpiry` (the new expiry must be in the
future, or zero to clear it so the order never expires — unlike
`ExtendLimitOrderExpiry` it may also shorten the deadline or set one
on a no-expiry order; filled, cancelled, and expired orders are
rejected; the currency pair, side, limit price, amount, fills, and
state are untouched; audited as `fx_limit_order_expiry_amended`);
the sweep reads the live deadline, so an amended order expires at
its new deadline on the next sweep. A pending order's settlement
legs can be revised in place with `AmendLimitOrderParties` (both
new accounts must be non-empty and different; filled, cancelled,
and expired orders are rejected; the currency pair, side, limit
price, amount, fills, state, and expiry are untouched; audited as
`fx_limit_order_parties_amended`); the sweep reads the live legs,
so the next fill debits the new payer and credits the new payee,
while fills already posted keep their original legs.
A fill that would route into dual-control review is
skipped for that sweep instead of freezing funds — the order stays
pending for the operator. The book survives disaster-recovery
snapshots, and `ledger_fx_limit_order_fills_total` /
`ledger_fx_limit_order_cancels_total` count fills and non-fill
departures on `/metrics`. This is the payments-fintech leg of FX:
corporate treasury desks park target-rate conversions (payroll,
supplier settlement) and the ledger executes them when the market
arrives.

`GET /fx-limit-orders` (LG-574) lists the whole book in
placement order (pair, side, limit price, and fill progress
included) in a `{"limit_orders": [...]}` envelope, with
`?state=` (`pending`/`filled`/`cancelled`/`expired`) and
`?from_currency=` filters intersecting; it is a pure read that
never runs the `MatchLimitOrders` sweep — placement,
cancellation, and matching stay on the Go API.
`GET /fx-limit-orders/{id}` (LG-632) reads back one order
in a `{"limit_order": {...}}` envelope (blank id 400,
unknown id 404); it is likewise a pure read that never
matches or expires the order — a pending order past its
expiry still reads `pending` until a sweep retires it.

```go
l.PlaceLimitOrder(ledger.LimitOrder{
    ID: "lo-payroll-eur", FromAccount: "treasury", ToAccount: "payroll-eur",
    FromCurrency: "USD", ToCurrency: "EUR",
    Side: ledger.LimitOrderSell, LimitNum: 110, LimitDen: 100, // sell USD when bid >= 1.10 EUR
    AmountCents: 5000000, Expiry: time.Now().Add(30 * 24 * time.Hour),
})
res := l.MatchLimitOrders(time.Now()) // res.Fills, res.Expires
```

#### FX forwards (Go API: `BookForward`)

`GET /fx-forwards` (LG-575) lists the whole book sorted by
contract ID (pair, locked rate, notional, value date, and
roll lineage included) in a `{"forwards": [...]}` envelope,
with `?status=` (`booked`/`settled`/`cancelled`) and
`?from_currency=` filters intersecting; it is a pure read
that never runs the `ExpireForwards` sweep or the
single-contract lazy expiry — booking, settlement,
cancellation, and rollover stay on the Go API.
`GET /fx-forwards/{id}` (LG-627) reads back one contract
in a `{"fx_forward": {...}}` envelope (blank id 400,
unknown id 404). Unlike the list, this read is not pure:
it runs the single-contract lazy expiry, so a booked
contract past its settlement grace period reads as
`cancelled` (reason `"expired"`) and that lapse is
persisted, exactly as a sweep would persist it — it is
the only HTTP path that shows a contract's true current
state.

A **forward** books a bilateral rate agreement: convert
`notional_cents` of `from_currency` into `to_currency` for
`from_account` → `to_account` at a locked rate on a value date
(`SettleAt`), instead of at whatever the market does that day.
Booking pins the rate and the market-table version (the receipt
names the locked price while `RateSnapshotVersion` names the
market table at booking); settlement posts a normal FX transfer
at the locked rate through the same legs, fee, overdraft, and
review gates as a market transfer, so forwards add *timing*,
not a second settlement engine. Lifecycle is `booked` →
`settled` | `cancelled`: a contract may still settle for 24h
past its value date (the settlement grace period — the value
date is the agreement, and the grace covers operational delay:
a settlement that misses the value date by minutes is still
the same economic event, one that misses it by a day is stale);
past the grace it lapses to `cancelled` (reason `"expired"`),
`SettleForward` reports `ErrForwardExpired`, and the lapse is
idempotent and records no journal entries (the money never
moved). The grace is a live value: `SetForwardSettlementGracePeriod`
revises it in place (non-positive rejected with
`ErrInvalidForwardSettlementGracePeriod`; same-value a no-op;
audited as `fx_forward_grace_period_retuned` with
`previous_grace_period` / `current_grace_period` as duration
strings; the `Ctx` variant attributes the operator, defaulting
to `"system"`). Widening re-admits booked contracts no sweep,
settle, or read has yet lapsed — lazy expiry recomputes on
every call — while a contract already persisted as
cancelled/expired is terminal and is never revived; tightening
lapses contracts sooner on the next decision that touches them.
The grace also anchors the auto-rollover window
(`lastSettleable = SettleAt + grace`): revising it moves the
window, but `RollWindow` and `MaxRolls` are untouched. A restart
(or a snapshot restore) restores the 24h default. No
environment variable and no HTTP endpoint: forward tuning is
in-process structural config. The value date itself is also
revisable in place: `AmendForwardSettleAt` moves a booked
contract's `SettleAt` to a new future instant — shortening it
(the contract settles sooner and lapses sooner) or lengthening
it (it survives past its old value date) — without re-pricing:
the locked rate, counterparties, currency pair, notional and
cap, FX side, and booking provenance are untouched, because a
value-date revision is a reschedule, not a new agreement. An
unknown id reports `ErrForwardNotFound`; a settled or cancelled
contract reports `ErrForwardNotBooked`; a lapsed contract
reports `ErrForwardExpired` (the lazy-expiry check runs first,
so a lapsed contract is never revived by moving its value
date); a zero, past, or current instant reports
`ErrForwardSettleAtAmendInvalid` and leaves the live value date
untouched; amending to the current value date is a no-op. The
revision is off-journal (no version bump, no outbox event) but
audited as `fx_forward_settle_at_amended` with
`previous_settle_at` / `settle_at` (RFC3339 UTC); the `Ctx`
variant attributes the operator, defaulting to `"system"`. The
rollover window anchors on the live value date
(`lastSettleable = SettleAt + grace`), so a revision moves the
window with it, and the snapshot round trip carries the amended
instant verbatim. The notional is revisable the same way:
`AmendForwardNotional` moves a booked contract's `NotionalCents`
to a new positive size — resizing how much converts, never the
agreed price: the locked rate, value date, counterparties,
currency pair, cap, FX side, and booking provenance are
untouched. A non-positive size reports
`ErrForwardNotionalAmendInvalid`; a size over the opt-in cap
reports `ErrForwardCapExceeded`; unknown/settled/cancelled/lapsed
ids report the same errors as the value-date revision, and
amending to the current notional is a no-op. The revision is
off-journal but audited as `fx_forward_notional_amended` with
`previous_notional_cents` / `notional_cents`; the `Ctx` variant
attributes the operator, defaulting to `"system"`. Settlement
converts the live notional at the locked rate, so the next sweep
settles the new size. The cap itself is revisable the same way:
`AmendForwardNotionalCap` moves a booked contract's
`NotionalCapCents` to a new bound — widening it so a bigger
notional amendment fits, tightening it to a lower hard bound, or
removing it with zero (0 = no cap) — without re-pricing: the
locked rate, value date, counterparties, currency pair, notional,
FX side, and booking provenance are untouched. A negative cap
reports `ErrForwardNotionalCapAmendInvalid`; a positive cap below
the live notional reports `ErrForwardCapExceeded` and leaves the
live cap untouched (tightening to exactly the notional passes);
unknown/settled/cancelled/lapsed ids report the same errors as
the value-date revision, and amending to the current cap is a
no-op. The revision is off-journal but audited as
`fx_forward_notional_cap_amended` with `previous_cap_cents` /
`notional_cap_cents`; the `Ctx` variant attributes the operator,
defaulting to `\"system\"`. The notional revision and settlement
both check against the live cap, so widening it immediately
admits a bigger notional and the next sweep settles against the
new bound. This is the payments-fintech leg
of FX: corporate treasury desks lock a conversion rate for a
known future payment and the ledger settles it at the agreed
price when the value date arrives.

```go
l.SetForwardSettlementGracePeriod(48 * time.Hour) // widen the window during a settlement-system fault
l.AmendForwardSettleAt("fwd-1", time.Now().Add(72*time.Hour)) // move the value date, keep the locked rate
l.AmendForwardNotional("fwd-1", 20000) // resize the conversion, keep the locked rate and value date
l.AmendForwardNotionalCap("fwd-1", 30000) // widen the cap, keep the locked rate and notional
```

A booked or settled forward can be confirmed as a SWIFT FIN MT300
message: `GET /exports/mt300?forward_id=<id>` renders the contract
(see `ledger.ExportMT300`). Sequence A identifies the trade
(`:15A:` `:20:` = the forward ID, `:22A:` always `NEWT`,
`:22C:` = first 4 of the From identifier + first 2 of the To
identifier + the last 4 digits of the forward ID, `:82A:`/`:87A:`
the parties' registered BICs, falling back to `:82D:`/`:87D:`
with the internal account ID when no BIC is registered); sequence
B states the economics (`:15B:` `:30T:` = the booking date,
`:30V:` = the value date, `:36:` = the locked rate as a decimal
with a comma separator, half-up rounded at the 12th decimal,
`:32B:` = the bought amount at that rate,
`floor(NotionalCents*RateNum/RateDen)`, `:33B:` = the sold
notional, `:57A:`/`:57D:` = the To account, where the bought
currency lands). There is no `:21:` — there is no prior
confirmation to reference. The confirmation is read-only: it
bumps no version, books nothing, and appends no audit event, and
repeat exports are byte-identical. A booked contract past its
settlement grace period lapses first and reports expired; a
manually cancelled contract reports not-booked (both 422), an
unknown ID 404, and a contract that cannot be rendered as a valid
MT300 (a `:20:` outside 16x, a `:22C:` component that does not
fit, or a party identifier that is not a valid LT form — an
account without a registered BIC needs an LT-form account ID)
400. Only `NEWT` confirmations are issued: revisions and
cancellations of a confirmation are a later round.

The reverse direction — a counterparty's MT300 confirming the
same trade back — is `POST /exports/mt300/apply` with the raw FIN
text as the body (see `ledger.ParseMT300` / `ledger.ApplyMT300`).
The `:22C:` common reference resolves the booked forward, and
every economic term is checked exactly against it: the `:36:`
rate against the locked rate (half-up rounded to 12 decimals),
`:32B:` against `floor(NotionalCents*RateNum/RateDen)`, `:33B:`
against the notional, and `:30V:` against the forward's value
date. A match records the confirmation (`mt300_confirmation_matched`,
details `msg_id` / `common_ref` / `forward_id`) and nothing else:
it settles nothing, books no forward, and moves no lifecycle
state. An unknown forward is a 422 — a confirmation never books
a forward — and any terms mismatch refuses the whole confirmation
(422, no partial confirmation). Only `NEWT` is accepted. A re-sent
`:20:` with the same terms is an idempotent no-op; a `:20:` reused
for different terms is a 422 conflict.

The same contract can be instructed to a custodian as a SWIFT FIN
MT304 third-party FX deal instruction: `GET
/exports/mt304?forward_id=<id>&custodian_bic=<bic>&scope=ADVI|INST`
renders the contract (see `ledger.ExportMT304`). Where MT300 is
the bilateral confirmation between the trade's two parties, MT304
is what a fund manager sends the custodian bank so the custodian
settles the deal on the fund's behalf — the same trade, the
instruction face. Sequence A identifies the instruction (`:15A:`
`:20:` = the forward ID, `:22A:` always `NEWT`, `:94A:` = the
scope, `ADVI` by default or `INST`, `:83a:` the fund and `:82a:`
the fund manager — both the From account, since the ledger holds
no separate fund/manager identity and invents no manager BIC —
`:87a:` the executing broker, the To account); sequence B states
the economics (`:15B:` `:30T:` = the booking date, `:30V:` = the
value date, `:36:` = the locked rate, `:32B:` = the bought amount
at that rate, `:53a:` the delivery bank, `:33B:` = the sold
notional, `:57a:` the receiving bank — both banks the To account).
There is no `:22C:` (the current MT304 table carries no such
field), no `:21:`, and no sequence C/D/E (no UTI, execution-venue,
or accounting data). The custodian BIC is caller-given on every
export — the ledger holds no custodian registry — and lands in
block 2 (`{2:I304<custodianLT>U3003}`) as well as in the
instruction's routing. Like MT300, the export is read-only and
repeat exports are byte-identical; a lapsed contract reports
expired and a cancelled one not-booked (both 422), an unknown ID
404, and an illegal scope, an invalid custodian BIC, or a contract
that cannot be rendered as a valid MT304 400.

MT304 also arrives inbound: `POST /exports/mt304/apply` consumes
a fund manager's FIN MT304 text (see `ledger.ApplyMT304`). The
`:94A:` scope splits the handling: `ADVI` only records the advice
— the registry entry plus one `mt304_advice_recorded` event — and
books nothing, while `INST` books the instructed deal as a forward
contract through `BookForward` (the `:20:` is the forward ID and
the idempotency key) and emits `mt304_deal_booked`. Either way the
fund (`:83a:`) and the manager (`:82a:`) must name the same From
account, the broker (`:87a:`) a known To account, and the delivery
(`:53a:`) and receiving (`:57a:`) banks that same To account; an
unknown party fails closed (422), the `:32B:` bought amount must
equal `floor(:33B: * :36:)` at the `:36:` rate, a `:20:` reused for
different terms is refused, and a replay with the same terms
returns the original contract with `duplicate` set and no second
audit event. A past `:30V:` refuses `INST` (a forward settles in
the future) while `ADVI` is still recorded, and settlement still
runs only through `SettleForward`. Where MT300 is the bilateral
confirmation — the trade's two parties confirming their own deal,
matched and never booked — MT304 is the third-party instruction:
the fund manager telling the custodian what deal to settle for the
fund, so `INST` books and `ADVI` advises.

A term deposit can be confirmed as a SWIFT FIN MT320 fixed
loan/deposit confirmation: `GET
/exports/mt320?deposit_id=<id>&counterparty_bic=<bic>` renders the
deposit (see `ledger.ExportMT320`). Where MT300 confirms an FX
forward and MT304 instructs a custodian to settle one, MT320
confirms the ledger's other standing contract — a term deposit is
a bilateral loan in substance, the depositor lending principal to
the receiving institution at a fixed rate for a fixed tenor.
Sequence A identifies the contract (`:15A:` `:20:` = the deposit
ID, `:22A:` always `NEWT`, `:22B:` always `CONF`, `:22C:` = the
16-character common reference — first 4 of the depositor
identifier + first 2 of the counterparty BIC + the last 4 digits
of the deposit ID + first 4 of the counterparty BIC + first 2 of
the depositor identifier, `:82a:` the depositor, `:87a:` the
counterparty, always `:87A:`); sequence B states the economics
(`:15B:` `:17R:` always `L` — the depositor is the lender — `:30T:`
= the opening date, `:30V:` = the opening date, a deposit starts
earning on the day it opens, `:30P:` = the maturity date, all
three 8-digit `YYYYMMDD`, `:32B:` = the principal, `:34E:` = the
total contracted interest, `TermDays` x one day's interest on an
ACT/365 basis, `:37G:` = the flat rate, `:14D:` always `ACT/365`);
sequence C names the bank receiving the principal from Party A
(`:15C:` `:57A:` = the counterparty BIC) and sequence D the bank
receiving principal-plus-interest from Party B (`:15D:` `:57A:` /
`:57D:` = the depositor). There is no `:21:`, no `:94A:` /
`:21N:` / `:83a:` / `:77D:` / `:32H:` / `:30X:` / `:30F:` /
`:38J:`, and no sequence F/G/H/I. The counterparty BIC is
caller-given on every export — the ledger holds no bank-identity
registry — and lands in block 2
(`{2:I320<counterpartyLT>U3003}`) as well as in the routing. The
business-day-only accrual gate changes only the day-by-day booking
rhythm, never the contracted `:34E:` total. A tiered-rate deposit
has no single `:37G:` to state and is refused (400); an
early-withdrawn deposit is 422, an unknown ID 404, and a missing
`deposit_id` / `counterparty_bic`, an invalid counterparty BIC, or
a deposit that cannot be rendered as a valid MT320 400. Like
MT300, the export is read-only and repeat exports are
byte-identical; active and matured deposits both confirm. `GET
/metrics` counts exports as `ledger_mt320_exports_total`.

The counterparty's MT320 comes back through `POST
/exports/mt320/apply`, whose body is the raw MT320 FIN text (see
`ledger.ParseMT320` / `ledger.ApplyMT320`): the `:20:` reference
is the deposit ID and addresses the deposit directly, and every
economic term is verified exactly against the booked contract —
`:22C:` re-derived from the stored depositor identifier, the
message's `:87A:` counterparty BIC, and the `:20:` deposit ID;
`:30T:` / `:30V:` against the opening day and `:30P:` against the
maturity day; `:32B:` against the principal; `:34E:` against
`TermDays` x one day's interest; `:37G:` against the flat rate,
half-up rounded to 12 decimal places. The `:82a:` depositor must
name the stored depositor in the same form, the `:87a:`
counterparty must be a BIC, and the `:57a:` settlement legs must
name the same banks as the parties. A match records the
confirmation only — the `mt320Applied` `:20:` registry and the
`mt320Confirmed` deposit marker plus one
`mt320_confirmation_matched` audit event — and settles nothing,
opens no deposit, and moves no lifecycle state: active and
matured deposits both confirm, and `MatureTermDeposit` remains
the only settlement entry. A re-sent `:20:` with the same terms
is an idempotent no-op; a `:20:` reused for different terms is a
conflict. Error mapping: a malformed FIN document is a 400; an
unknown deposit, a terms mismatch, an early-withdrawn deposit,
or a `:20:` reused for different terms is a 422 (an unknown
deposit is 422 here, not the export's 404 — a confirmation never
opens a deposit); a tiered-rate deposit is a 400. `GET /metrics`
counts applies as `ledger_mt320_applies_total`.

Where MT320 confirms a term deposit, MT321 instructs the fund's
custodian to settle one: `GET
/exports/mt321?deposit_id=<id>&custodian_bic=<bic>&counterparty_bic=<bic>`
renders the deposit as a SWIFT FIN / ISO 15022 MT321 third-party
loan/deposit settlement instruction (see `ledger.ExportMT321`).
It is the deposit-side counterpart of MT304 — the same "fund
manager → custodian" direction, a fixed term loan/deposit instead
of an FX deal — and the repo's first ISO 15022 syntax export: the
message is built from `16R` blocks and qualified generic fields
(`:4!c//…`), not the FIN `:15A:` sequence structure. Sequence
GENL identifies the instruction (`:20C::SEME//` = the deposit ID,
`:20C::LDCR//` = the MT320 `:22C:` common reference re-derived
from the same deposit and counterparty, so the custodian can match
this instruction against the MT320 confirmation, `:23G:` always
`NEWM`, `:22H::TLDE//` always `CONF` — an instruction to settle a
first confirmation); sequence TRADDET states the economics
(`:20C::CONU//` = the deposit ID, the contract number — the ledger
holds no separate message or contract number, so SEME and CONU
take the same value with different meanings, `:22H::DPLO//`
always `LEND` — the depositor is the lender — `:22H::MICO//`
always `A009`, Actual/365 (fixed), the same day-count as MT320's
`:14D:ACT/365`, `:98A::TRAD//` = `:98A::VALU//` = the opening
date, `:98A::MATU//` = the maturity date, all three 8-digit
`YYYYMMDD`, `:19A::PRIN//` = the principal, `:19A::SETT//` = the
amount to settle now — the principal alone, interest settles
separately at maturity — `:92A::INTR//` = the flat rate,
`:95a::LDCO//` = the counterparty BIC, always the P option,
`:95a::INVE//` = the investor, i.e. the fund, i.e. the depositor
(P option with a registered BIC, else the Q option name-and-address
line with the account ID), `:97A::SAFE//` = the safekeeping
account — the registered IBAN when one exists, else the account
ID); sequence SETT states how the principal moves
(`:22H::PRIT//` always `APFM` — settlement instructions for
amounts payable by the investor, the fund pays the principal to
the counterparty — `:95a::ACCW//` = the counterparty BIC, always
the P option, the payee bank, `:95a::CDEA//` = the cash delivery
agent, the depositor side, P option with a registered BIC else Q).
There is no `:99B:` / `:13a:` / `:20C::POOL/PREV/RELA` /
`:19A::CINT:/NINT:/RODI:` / `:99B::DAAC:` / `:95a::EXBO:` /
`:97A::CASH:` / `:70C:`. The custodian and counterparty BICs are
caller-given on every export — the ledger holds no bank-identity
registry — the custodian landing in block 2
(`{2:I321<custodianLT>U3003}`). A tiered-rate deposit has no
single `:92A::INTR:` to state and is refused (400); an
early-withdrawn deposit is 422, an unknown ID 404, and a missing
`deposit_id` / `custodian_bic` / `counterparty_bic`, an invalid
custodian or counterparty BIC, or a deposit that cannot be
rendered as a valid MT321 400. Like MT320, the export is
read-only and repeat exports are byte-identical; active and
matured deposits both instruct. `GET /metrics` counts exports as
`ledger_mt321_exports_total`.

The fund manager's MT321 comes back through `POST
/exports/mt321/apply`, whose body is the raw MT321 FIN text (see
`ledger.ParseMT321` / `ledger.ApplyMT321`): the `:20C::SEME//`
reference is the deposit ID and addresses the deposit directly,
and every economic term is verified exactly against the booked
contract — `:20C::LDCR//` re-derived from the stored depositor
identifier, the message's `:95P::LDCO//` counterparty BIC, and
the `:20C::SEME//` deposit ID; `:98A::TRAD//` / `:98A::VALU//`
against the opening day and `:98A::MATU//` against the maturity
day; `:19A::PRIN//` against the principal; `:19A::SETT//`
against the principal (interest settles separately at maturity);
`:92A::INTR//` against the flat rate, half-up rounded to 12
decimal places. Only `:23G:` `NEWM` and `:22H::TLDE//` `CONF`
are accepted — an instruction to settle a first confirmation.
The `:95a::INVE//` investor and `:95a::CDEA//` cash delivery
agent must name the stored depositor in the same form, the
`:95a::LDCO//` counterparty must be a BIC, the `:95a::ACCW//`
account-with institution must name that same counterparty BIC,
and the `:97A::SAFE//` safekeeping account must name the
deposit's safekeeping account. A match registers the instruction
only — the `mt321Applied` SEME registry plus one
`mt321_settlement_instruction_registered` audit event — and moves
no cash, opens no deposit, and moves no lifecycle state: active
and matured deposits both instruct, and execution still arrives
separately through the existing settlement path. A re-sent SEME
with the same terms is an idempotent no-op; a SEME reused for
different terms is a conflict. Error mapping: a malformed FIN
document is a 400; an unknown deposit is a 404 (this endpoint
names the deposit directly in its reference, unlike the MT320
apply endpoint, which maps an unknown deposit to 422); a terms
mismatch, an early-withdrawn deposit, or a SEME reused for
different terms is a 422; a tiered-rate deposit is a 400. `GET
/metrics` counts applies as `ledger_mt321_applies_total`.

#### Rate-table snapshot versioning

Every mutation of the rate table (`SetFXRate`, `SetFXRateRat`,
`RemoveFXRate`, and rates installed at construction) bumps a snapshot
version and persists a **full copy of the table** at the new version
(`ledger.FXRateTableSnapshot(version)`). Each FX receipt pins the
snapshot version in effect when it posted
(`fx.rate_snapshot_version`), so a historical audit reproduces exactly
the table that converted any transfer — even after the rate was replaced
or removed. Every mutation also emits an `fx_rate_change` audit event
(flat version bracket, like `freeze`). `POST /reconcile` reports the
history in `fx_rate_versions` (`current_version`, `total_snapshots`,
`continuity_ok`): a gap in versions 1..current means snapshot history was
lost and historical reproduction for the missing versions is gone. The
version counter and snapshots survive disaster-recovery snapshots;
imports of pre-versioning snapshots rebuild version 1 from the table.

#### Exact decimal rates and rate expiry (`SetFXRateRat`)

`SetFXRate(num, den)` takes an integer ratio; `SetFXRateRat(from, to,
rate *big.Rat, ttl)` takes an **exact rational** plus an optional
lifetime. Decimal rates are exact here — a rate parsed from `"1.10"` is
exactly `11/10`, while the same rate rounded through `float64` would be
`1.1000000000000000888`, a ratio no integer pair represents. Use
`ParseFXRateDecimal` to turn operator-supplied decimal strings into the
`*big.Rat` it takes; a ratio that does not fit `int64` is rejected rather
than silently truncated.

A positive `ttl` gives the rate an expiry (`ExpiresAt`): a cross-currency
transfer posted at or after the expiry is rejected with `422`
`{"error":"ledger: FX rate for currency pair has expired"}` — a stale
rate is never applied silently. Installing a fresh rate unblocks the pair;
`RemoveFXRate` works as before. The idempotency replay check runs before
the rate lookup, so replaying a key posted while the rate was live still
returns the original receipt after expiry. Expiry survives snapshots, is
visible via `FXRate()`, and expired-rate rejections are counted in
`ledger_currency_rejections_total`.

**FX rate expiry watch.** The transfer gate rejects expired rates, but
nothing told the operator a rate was *about* to expire — the first signal
was a rejected transfer. The background watch (`LEDGER_FX_RATE_WATCH_INTERVAL`,
e.g. `5m`; see [Environment](#running)) scans the rate table on a ticker,
read-only, and edge-triggers two audit events: `fx_rate_stale` when a
rate enters the opt-in warning window (`LEDGER_FX_RATE_WARNING_THRESHOLD`,
e.g. `72h`), and `fx_rate_expired` once it crosses expiry — each counted
in `ledger_fx_rate_stale_total` / `ledger_fx_rate_expired_total`. A rate
that stays stale across ticks is reported once on entering the window
and once more on crossing expiry (dedup identity: expiry + effective
version, so renewing a rate re-arms both warnings); removing a pair
drops its mark. Unset or invalid interval disables the watcher; unset
or invalid threshold disables stale warnings only — expiry alerts stay
active. The warning window itself can be revised at runtime, in place,
without restarting the server: `FXRateWatch.SetWarningThreshold(d)`
(and the operator-attributed `SetWarningThresholdCtx`, LG-323) returns
the previous threshold, takes effect from the next tick, and lands one
`fx_rate_warning_threshold_retuned` audit event (previous/current
threshold, millisecond integers). The scan interval is revisable the
same way: `FXRateWatch.SetInterval(d)` (and the operator-attributed
`SetIntervalCtx`, LG-324) returns the previous interval, rebuilds the
ticker on the new cadence — a tick that fired while the revision was
in flight is run before the rebuild, so it is never swallowed — and
lands one `fx_rate_watch_interval_retuned` audit event (previous /
current watch interval, millisecond integers). A negative threshold
revision is rejected with `ErrInvalidFXRateWarningThreshold` and the
live value is untouched; a zero threshold revision explicitly silences
stale warnings only (expiry warnings continue) — unlike the sweeper
interval retunes, which reject zero outright, because zero here
silences one warning category, not the worker. A non-positive interval
revision is rejected with `ErrInvalidFXRateWatchInterval` — zero would
stop the whole worker, so the interval retune rejects it outright like
the sweepers. A same-value revision of either knob is a silent no-op.
Three knobs stay distinct: the threshold (how far ahead of expiry a
rate counts as stale), the scan interval (how often the table is
scanned), and each rate's own TTL (its `ExpiresAt`, set by
`SetFXRateRat`). Revising the threshold moves neither the rates nor
the `ErrFXRateExpired` transfer gate, resets neither the dedup marks
nor the counters, and does not survive a restart — the env value
governs the next start.

**Market FX rate provider adapter.** The rate table above is the static
leg; the watch can also poll a caller-implemented `FXRateProvider`
(`FetchRates(ctx) ([]MarketRate, error)`) on its interval and install
the quotes through the `SetFXRateRat` write path — the interface is
defined by the library and implemented by the caller (a market-data
feed client, a treasury pricing service), mirroring realtime-event-bus's
`BridgeTransport`. Opt in with `WithFXRateProvider`; nil (the default)
keeps the static-table behavior byte-for-byte. The source can be swapped
at runtime with `SetFXRateProvider` (nil clears it back to the static
table): the running watch reads the live provider on every tick, so the
next tick polls the new source; already-refreshed rates are untouched,
reinstalling the same instance is a no-op, and the swap lands one
`fx_rate_provider_replaced` audit event. The provider is a caller-held
adapter and rides no snapshot row — after a restore it must be re-set.
Per tick: each quote is
validated like `SetFXRateRat`; a pair under an active manual override
keeps the human price (the feed never writes it); an unchanged static
quote skips the write (no snapshot churn); a moved price is installed
and audited as `fx_rate_moved` (from/to, old and new rate, provider,
TTL). A fetch error is audited as `fx_rate_provider_failed` — never
silent — and never kills the worker; the next tick runs as scheduled.
`ledger_fx_rate_refreshes_total` / `ledger_fx_rate_moved_total` /
`ledger_fx_rate_provider_failed_total` count installs, moves, and
fetch failures.

**FX rate triangular-consistency check.** Each transfer prices its legs
off the rate table independently, so nothing on the write path asks
whether the table is *self-consistent*: if USD→EUR→JPY→USD multiplies
to something far from 1, the book has an arbitrage leak — a payer
routing through the table can mint or burn value across currencies
while every single leg looks legitimate. The background consistency
watch (`LEDGER_FX_CONSISTENCY_INTERVAL`, e.g. `5m`; see
[Environment](#running)) scans the rate table on a ticker, read-only,
and checks every directed 3-cycle with all three legs present. The
product is computed in exact `big.Rat` arithmetic (the table stores
integer num/den, so no float rounding can hide or invent a deviation);
a cycle whose |product − 1| exceeds the opt-in threshold
(`LEDGER_FX_CONSISTENCY_THRESHOLD_BPS`, integer basis points)
edge-triggers an `fx_rate_inconsistent` audit event (path, legs,
exact product, exact deviation in bps) and counts in
`ledger_fx_rate_inconsistency_total`. The threshold is revisable at
runtime without restarting the server:
`FXConsistencyWatch.SetThresholdBps(bps)` (and the operator-attributed
`SetThresholdBpsCtx`, LG-325) returns the previous threshold in
basis points, takes effect from the next tick, and lands one
`fx_consistency_threshold_retuned` audit event (previous/current
threshold, int64 basis points). A negative revision is rejected with
`ErrInvalidFXConsistencyThresholdBps` and the live value is untouched;
a zero revision explicitly disables the consistency check — the watch
itself keeps ticking — unlike the sweeper interval retunes, which
reject zero outright, because zero here silences one alert category,
not the worker (the LG-323 zero semantics). A same-value revision is
a silent no-op. The scan interval is revisable the same way:
`FXConsistencyWatch.SetInterval(d)` (and the operator-attributed
`SetIntervalCtx`, LG-326) returns the previous interval, takes effect
from the next tick — a scan already in progress runs to completion,
and a tick that fired while the revision was in flight runs before
the ticker is rebuilt, so no due scan is swallowed — and lands one
`fx_consistency_watch_interval_retuned` audit event (previous/current
watch interval, millisecond integers). A non-positive revision is
rejected with `ErrInvalidFXConsistencyWatchInterval` and the live
value is untouched, and a cancelled context is fail-closed the same
way. Zero is rejected outright here, unlike the threshold's zero:
zero would stop the whole worker, not silence one alert category.
The dedup marks are not reset: tightening lets a
cycle that newly exceeds the gate report once on the next tick, an
already-alerted cycle is not re-reported, and loosening prunes the
marks of cycles that fall back inside the gate, so re-tightening
re-arms them. Three knobs stay distinct: the threshold (the alert
gate, in basis points), the scan interval (how often the table is
scanned), and each rate's own TTL
(its `ExpiresAt`, set by `SetFXRateRat`). Revising either knob
moves neither the rates nor the `ErrFXRateExpired` transfer gate,
and neither revision survives a restart — the env value governs the next
start. The check is advisory only — it
never blocks a conversion; the inconsistency is a data-quality problem
in the operator's rate feed, not a booking bug. Edge-triggered like the
expiry watch: a cycle that stays inconsistent across ticks alerts once
when it *becomes* inconsistent (dedup identity: the three legs'
num/den values, so a leg-value change re-arms; removing a leg drops the
mark). Unset or invalid interval disables the watcher; unset or invalid
threshold disables the check — the threshold is opt-in, so microscopic
feed wobble never pages by default.

The same scan is also readable on demand, without enabling
the watcher: `GET /fx-rate-inconsistencies?threshold_bps=50`
(LG-603) lists every directed 3-cycle whose exact product
deviates from 1 by more than the given threshold, sorted by
canonical path, in a
`{"fx_rate_inconsistencies": [...], "threshold_bps": 50}`
envelope (each row carries `path`, `legs`, the exact
`product` and `deviation_bps` as `"num/den"` strings, and
`detected_at`). `threshold_bps` is required and must be a
positive integer — missing, non-integer or `<= 0` is a
`400`, never a silently disabled check reported as a
consistent table, and no default gate is invented. A
consistent table is `200 []`, never `null`. The read is
pure: it never emits an `fx_rate_inconsistent` event, bumps
no counter, and leaves the watcher's edge-trigger dedup
marks untouched, so polling it cannot suppress or duplicate
a watcher alert.

**Manual FX rate overrides (dual control).** When the feed is wrong — a
stale quote, a market dislocation — an operator can propose a manual
override price for one directional pair via `SetRateOverride(from, to,
rate, ttl, reason, proposer)` (exact `*big.Rat` price; the reason is
required). Maker-checker applies, following the transfer-review
convention: the override takes effect only after a *second* operator
approves it (`ApproveRateOverride`), and the proposer can never approve
their own. Two guardrails bound the blast radius: the override may not
deviate from the live market rate by more than the configured
basis-points cap (default 10%, `WithRateOverrideMaxDeviationBps`,
checked at proposal and re-checked at approval — a market that moved in
between blocks the approval), and every override auto-expires
(per-call TTL, default one hour via `WithRateOverrideTTL`;
`ExpireRateOverrides` sweeps lapsed overrides). Both guardrails can
also be revised at runtime without rebuilding the ledger:
`SetRateOverrideTTL` installs a new default lifetime (a non-positive
TTL is rejected, never silently re-installed) and
`SetRateOverrideMaxDeviationBps` installs a new cap (a negative cap is
rejected; there is no upper bound); only later proposals stamp the new
TTL, while a tightened cap also re-checks pending approvals at once —
already-active overrides are never repriced and run out on their stored
`ExpiresAt`. Each revision lands one
`fx_rate_override_ttl_amended` /
`fx_rate_override_max_deviation_bps_amended` audit event; the
guardrails do not ride snapshots, so a restored ledger is back on the
one-hour / 1000 bps defaults and must be re-set. While active, the pair's
FX transfers convert at the override price; each conversion emits an
`fx_rate_overridden` audit event binding the transfer to the override's
provenance (proposer, approver, reason, both rates, the measured
deviation), the receipt discloses `override_applied` plus the market
rate and approver, and `ledger_fx_rate_overridden_total` counts them.
Overrides are operational state like transfer reviews — they do not
round-trip through snapshots; after a restore, operators re-propose.

**FX rate-move circuit breaker (LG-214).** Per directional pair,
opt-in: `SetFXRateBreaker(from, to, maxDeviationBps)` installs a
maximum deviation and anchors the pair to the market mid in effect
at that moment (its table rate and effective version). No breaker
configured means no behavior change. Before a spot FX settlement
books anything, the live market mid is compared with the anchor
(exact big-rational math, floored basis points); a move of more than
the threshold trips the breaker — the settlement is rejected
(`422`, `ErrFXRateBreakerTripped`), one `fx_rate_breaker_tripped`
audit event records the pair, anchor, live rate, deviation, and
threshold, and the breaker stays tripped (latching) until an
operator resets it, so later spot settlements for the pair are
rejected even if the rate falls back. `ResetFXRateBreaker` re-anchors
to the current market mid and clears the trip; re-setting a breaker
does the same. `FXRateBreaker` / `FXRateBreakers` report the state.
The breaker measures the live mid, not the dealing price (a wide
spread is not a market jump) and not an admitted price — when the
market has moved past the breaker, even admitted-price settlements
halt until reviewed. Forward settlements are exempt: a forward
settles at its contractually locked price, never at the live price
(LG-110), so a live-market breaker cannot re-price a hedge; an
operator who wants to stop a forward cancels it. This is orthogonal
to the LG-68 expiry watch (warns, never blocks), the LG-76
consistency scan (advises, never blocks), and the LG-69 override
deviation cap (bounds operator-proposed prices, not market moves).
Breakers are operational state like overrides — they do not
round-trip through snapshots; after a restore, operators re-set them.

#### FX revaluation (`POST /revaluations`)

Period-end remeasurement: every non-base-currency balance is revalued at
the current rate table into the reporting currency, and the unrealized FX
gain/loss since the last revaluation is booked as ordinary journal
entries against the configured revaluation P&L account
(`LEDGER_REVAL_ACCOUNT`, or `ledger.WithRevaluationAccount` /
`SetRevaluationAccount` in the Go API; unset means `POST /revaluations`
is rejected with `400`).

```bash
curl -X POST localhost:8080/revaluations \
  -d '{"asof":"2026-10-11T12:00:00Z","base_currency":"USD"}'
# 200 {"as_of":"...","base_currency":"USD","rate_version":3,
#      "items":[{"account":"trader","currency":"EUR","base_currency":"USD",
#        "foreign_balance_cents":10000,"rate_num":12,"rate_den":10,
#        "prior_base_value_cents":11000,"new_base_value_cents":12000,
#        "delta_cents":1000,"entry_id":".../trader/EUR/reval","status":"revalued"},...],
#      "entries":[{...}]}
```

Each revaluation is one base-currency entry per `(account, currency)`:
a gain books debit `account@base` / credit `reval-pnl@base`, a loss the
mirror image — so the account's base-currency row is its unrealized
carrying value and the per-currency accounting equation holds by
construction. The first revaluation books the full converted value
(initial recognition); later runs book only the delta against the stored
baseline, so an unchanged book and rate table book nothing. Entry IDs are
deterministic (`<asof unix>/<account>/<currency>/reval`), making a repeat
run for the same `asof` idempotent.

The run is **best-effort per account/currency, not atomic**: each item
reports `revalued` | `unchanged` | `skipped_duplicate` |
`skipped_no_rate` | `skipped_rate_expired` | `failed`, so one missing rate
or frozen account never blocks the rest. Entries run the `POST` risk
gates in order (frozen, overdraft, daily-limit, period — keyed on the
`asof`, so a revaluation can never book into a closed period) but never
trigger journal rules and never enter dual-control review, like
period-closing entries. `POST /reconcile` reports the unrealized position
in `revaluation_impact` (per-account carrying values and their rates) and
the P&L account in `revaluation_account`; committed entries are counted
in `ledger_revaluations_total`. Baselines and the P&L account survive
disaster-recovery snapshots.

The receipt's `fx` field now discloses both sides of the conversion —
`source_cents` (pre-conversion) and `converted_cents` (post-conversion) —
plus the rate's expiry when the rate carries one; the structured audit
log's `transfer` event seals the same provenance (`source_cents`,
`converted_cents`, `rate_num`, `rate_den`, `rate_effective_version`) in
its hash-chained `Details`, binding the journal's two legs (the `/fx` leg
books the source amount, the principal the converted amount) to the exact
rate that produced them.

Two read-path notes: `GET /accounts/{id}/balance` and
`GET /accounts/{id}/snapshot` keep their historical meaning — the
**default-currency** balance — so existing consumers are unaffected; use
the trial balance's `by_currency` rows (or `BalanceIn` in the Go API) for
a specific currency. Overdraft protection is likewise per-currency: a
protected payer's EUR balance cannot cover a USD outflow.

### `GET /accounts/{id}/balance`

```bash
curl -s localhost:8080/accounts/cash/balance
# {"account":"cash","balance_cents":1000,"available_cents":1000,"frozen":false}
```

`balance_cents` is the journaled net; `available_cents` is the spendable
amount — net minus active authorization holds (see Authorization holds
above). With no holds outstanding the two are equal.

`{id}` is an account reference: a registered alias resolves to the
account it names, anything else is used as the account ID verbatim (see
Account aliases below). When the account has an alias, the response
echoes it as `alias` (omitted when the account has none):

```bash
curl -s localhost:8080/accounts/ops_cash/balance
# {"account":"cash","balance_cents":1000,"available_cents":1000,"frozen":false,"alias":"ops_cash"}
```

### `GET /accounts/{id}/snapshot`

Balance plus the ledger version at read time. The version bumps on every
successful post (idempotent replays and rejected entries don't count), so
two snapshots with the same version are guaranteed to show the same
balance — a cheap change detector for reconciliation jobs.

```bash
curl -s localhost:8080/accounts/cash/snapshot
# {"account":"cash","balance_cents":1000,"version":3,"frozen":false}
```

Like `/balance`, `{id}` accepts an alias, and the response echoes the
account's alias as `alias` when one is bound (omitted otherwise).

### `GET /accounts/{id}/balance-at?version=N[&currency=XXX]`

Time-travel balance query: the account's net balance as of ledger version
N — the balance after exactly N successful posts. The version `/snapshot`
reports can be fed back here to reproduce the balance that was current
then, the primitive for audit replay and point-in-time reconciliation
("what did this account hold when the incident happened"). Version 0 is
the genesis (zero for every account); a version beyond the current one is
`422` (`ErrVersionInFuture` — the future has no balance yet). `currency`
is optional and defaults to USD; unknown accounts report zero, like
`/balance` and `/snapshot`. The scan folds the audit-chain prefix under a
single read lock, so the result is a consistent point-in-time view;
O(version) per query, and the append-only journal means a cached answer
never goes stale.

```bash
curl -s "localhost:8080/accounts/cash/balance-at?version=2"
# {"account":"cash","currency":"USD","version":2,"balance_cents":200}
```

### `GET /balance-history`

Balance time-series query: the sampled balance history of one
(account, currency) over a time window — the read side of the background
recorder (`ledger/balance_history.go`). Where `/balance-at` replays the
journal per query (O(version) each time), the recorder amortizes that
into a background time series: every tick samples all (account,
currency) balances and appends one JSON row per key to per-day JSONL
files (`balance-history-YYYY-MM-DD.jsonl`), so a history query is a
bounded file scan. Each row carries `version`, so a sample can be
cross-checked against `/balance-at` — the primitive behind
reconciliation dashboards and payment reporting ("show me this
settlement account's balance over the last 30 days").

```bash
curl -s "localhost:8080/balance-history?account=cash&currency=USD&since=2026-10-01T00:00:00Z&until=2026-10-31T00:00:00Z"
# {"account":"cash","currency":"USD","points":[
#   {"account":"cash","currency":"USD","balance_cents":12500,"version":42,"at":"2026-10-11T07:00:00.123Z"},
#   ...]}
```

- `account` is required (`400` without it); `currency` defaults to USD;
  `since`/`until` are optional RFC 3339 bounds (`400` on malformed
  input). Points come back ordered by `(at, version)`.
- With no history directory configured the endpoint answers `404`
  fail-closed — an unconfigured series is a missing feature, not an
  empty history.
- The series is append-only and the recorder holds no cursor: after a
  disaster-recovery snapshot restore, a worker pointed at the same
  directory keeps appending to the current day's file — old rows are
  never rewritten, so the series continues instead of resetting. The
  directory is process configuration, not ledger state, and is
  deliberately not part of the snapshot.
- Retention is by file modification time
  (`LEDGER_BALANCE_HISTORY_MAX_AGE_MS`, default 90 days); only the
  recorder's own files are ever pruned. Sampling is read-only: the
  recorder takes the read lock, writes nothing to the books, and never
  bumps the version. Ticks are counted in
  `ledger_balance_history_snapshots_total` (one per tick, not per row);
  failed ticks are logged and retried on the next tick. The sampling
  cadence is revisable at runtime via
  `BalanceHistoryRecorder.SetInterval` (LG-330): the live interval
  moves in place with no restart, while the retention window and the
  query interface stay separate knobs. The retention window is
  revisable at runtime too, via `BalanceHistoryRecorder.SetMaxAge`
  (LG-331): the live window moves in place with no restart and takes
  effect at the next tick's pruning — the revision itself deletes no
  files.

### `GET /accounts/{id}/entries`

Per-account, time-windowed, cursor-paginated journal export — every entry
where the account appears as the debit or the credit leg. Same pagination
contract as `GET /entries`; the per-account index makes it O(k) in the
account's own entries rather than O(N) over the whole journal.

```bash
curl -s 'localhost:8080/accounts/cash/entries?limit=100'
# {"entries":[...],"next_cursor":"..."}   # empty next_cursor = last page
```

- Unknown accounts return `{"entries":[],"next_cursor":""}`, not 404 — the
  journal is append-only, so absence means "nothing yet".

### `GET /accounts/{id}/ofx` — OFX 2.x bank statement export

A bank statement for one account, generated from the journal in OFX 2.x
form (Go: `ledger.ExportOFX`) — the exchange format accounting packages
and bank uploaders import. Query parameters: `currency` (optional; default
exports every currency the account holds as separate `STMTTRNRS` segments
— currencies never mix inside a segment, matching the per-currency books),
`since` / `until` (optional RFC 3339 bounds, half-open `[since, until)`),
`after_entry_id` (optional resume checkpoint).

```bash
curl -s 'localhost:8080/accounts/cash/ofx?currency=USD' -o cash.ofx
```

Semantics, stated so importers can trust them:

- One `STMTTRN` per effective journal row where the account is either leg.
  `FITID` is the journal entry ID — stable across exports, so importers
  can dedupe on it. `DTPOSTED` is the entry's `CreatedAt` in UTC.
- `TRNTYPE` and the `TRNAMT` sign are **account-centric**: the account as
  the debit leg means money was added to it (`CREDIT`, positive amount);
  the account as the credit leg means money left it (`DEBIT`, negative
  amount). Debit always increases the account's balance in this ledger's
  bookkeeping, so `CREDIT` always adds.
- `MEMO` carries the journal memo, `REFNUM` the entry's external
  reference, both XML-escaped.
- `ACCTID` names the account's external identifier when one is mapped in
  the `ofx` system (see External account mappings below) — the identifier
  the importing bank or accounting package expects for the account. An
  unmapped account exports with its internal account ID, as before.
- `LEDGERBAL` is the account's true ledger state at `DTEND`: the balance
  folded from every effective journal row with `CreatedAt < until` —
  not just the exported page. Pending-review rows never touched balances
  and are excluded from the statement and the fold.
- The document is the OFX hybrid form: the classic SGML-style header
  block (`OFXHEADER:100` … `VERSION:211`) followed by the OFX 2.x XML
  body, which is what most importers parse.

Resume: the response carries the last exported entry's ID in the
`X-Ledger-OFX-Checkpoint` header. Pass it back as `after_entry_id` to
continue exactly where the previous page stopped — no duplicates, no
skips. An unknown checkpoint fails `400` rather than silently
re-exporting from the start (which would duplicate rows downstream).
`GET /metrics` counts exports as `ledger_ofx_exports_total`.

### `GET /exports/pain001` — ISO 20022 pain.001 payment instruction export

A `pain.001.001.03` customer credit transfer initiation generated from
the journaled transfer principals (Go: `ledger.ExportPain001`) — the
payment instruction a corporate banking channel uploads. Query
parameters: `from` / `to` (optional RFC 3339 time bounds, half-open
`[from, to)`, the OFX export convention), `debtor` / `creditor`
(optional payer/payee account filters), `currency` (optional ISO 4217
code).

```bash
curl -s 'localhost:8080/exports/pain001?currency=USD' -o payments.xml
```

Semantics, stated so downstream banks and importers can trust them:

- One `CdtTrfTxInf` per transfer; `EndToEndId` is the transfer ID —
  stable across exports, so importers can dedupe on it. The debtor is
  the transfer's payer (`From`), the creditor the payee (`To`).
- Debtor/creditor identifiers are the **registered IBANs** (see
  `ledger.SetAccountIBAN`): ISO 13616 mod-97 validated at registration,
  optional ISO 9362 BICs ride `DbtrAgt` / `CdtrAgt`. Fail-closed: a
  payment whose debtor or creditor has no registered IBAN refuses the
  whole export (`422`) rather than emitting a forged identifier.
- Amounts are the ledger's integer cents rendered as exact decimals —
  no floats anywhere. `CtrlSum` is the overflow-checked sum of every
  exported instruction; payments group into one `PmtInf` per (debtor,
  currency), each with its own `NbOfTxs` / `CtrlSum`.
- `MsgId` is deterministic in (window, filters, content): re-exporting
  the same window renders byte-identical output, and any content change
  changes the ID.
- Pending-review transfers are excluded — a payment instruction must
  never be generated from a frozen transfer. Re-export after approval
  includes it. Split-transfer chunks export as individual instructions;
  cross-currency transfers settle through the FX clearing account as two
  legs (not one direct debtor-to-creditor payment) and are excluded.
- The export is read-only: it takes the read lock, bumps no version,
  appends no chain link, and consumes no idempotency key. Like
  `Reconcile`, it still emits one structured audit event
  (`pain001_exported`, details `msg_id` / `tx_count` /
  `ctrl_sum_cents` / `currency`) so the compliance trail records every
  generated instruction.

A malformed timestamp, an inverted window, or an invalid currency is a
`400`, fail-fast. `GET /metrics` counts exports as
`ledger_pain001_exports_total`.

### `POST /exports/pain001/apply` — ISO 20022 pain.001 inbound initiation (LG-430)

The inbound mirror of the export above: a `pain.001.001.03` customer
credit transfer initiation a customer sends to this ledger, acting as
the customer's bank. Where the export *renders* already-booked
transfers for the bank, this endpoint *receives* the customer's file
and books it — each `CdtTrfTxInf` becomes one transfer through
`PostTransfer` (Go: `ledger.ParsePain001` + `ledger.ApplyPain001`).

```bash
curl -s -X POST localhost:8080/exports/pain001/apply \
  -H 'Content-Type: application/xml' -H 'x-ledger-actor: ops' \
  --data-binary @payments.xml
```

Semantics:

- The wire `DbtrAcct` / `CdtrAcct` IBANs must each name an account the
  ledger already registered an IBAN for (`ledger.SetAccountIBAN`) — an
  unregistered IBAN parks that transaction in the repair queue; the
  ledger never opens an account from a wire identifier.
- `ReqdExctnDt` must be today's UTC date: the ledger has no
  future-date execution scheduling, so a dated block's transactions
  park in the repair queue instead of inventing a holding position.
- Each transaction books through `PostTransfer`, so every gate applies
  (idempotency replay, frozen/overdraft, daily limit, accounting
  period, dual-control review). `EndToEndId` is the journal entry ID
  and the idempotency key is `pain001-<MsgId>-<EndToEndId>`; re-applying
  the same `MsgId` with the same terms returns the stored receipts
  with `duplicate` set, and a `MsgId` reused for different terms — or
  one that already names an exported instruction — is a `422`.
- One bad transaction never blocks the others: the endpoint answers
  `200` with per-transaction results once the document parses, each
  failure carrying its reason and `repair_id`. A malformed document is
  a `400` (parked in the repair queue when it still names a `MsgId`).
- Registration is not execution: booking registers the instruction's
  lifecycle record under the wire `MsgId`, so the transfers enter the
  same receipts / settle lifecycle as exported instructions, and one
  `pain001_initiation_applied` audit event records the batch.
- Single-currency instructions only: `ToCurrency` stays empty, so a
  cross-currency payment can never be booked as one pain.001
  instruction — it still settles through the FX clearing account as
  two legs. `GET /metrics` counts applies as
  `ledger_pain001_applies_total`.

### `GET /exports/pain007` — ISO 20022 pain.007 customer payment cancellation request

The customer-side counterpart of the pain.001 export above
(LG-401): where pain.001 *orders* a payment, pain.007 *asks the bank
to cancel* one already sent — a `pain.007.001.02`
`CustomerPaymentCancellationRequest` for one registered transfer.
Query parameters: `transfer_id` (required, the pain.001
`EndToEndId`), `reason` (optional cancellation reason code:
`DUPL`/`AM09`/`FRAD`/`CUST`, the admitted interbank vocabulary
shared with the pacs.007 reversal export; empty omits the `Rsn`
block, never defaulted). The request names the original instruction
by `OrgnlEndToEndId` plus the `OrgnlTxRef` amount and debtor/creditor
IBANs; when the ledger exported the original instruction, its
deterministic `MsgId` is recovered from the pain.001 instruction
registry as `OrgnlMsgId` (with `OrgnlMsgNmId`
`pain.001.001.03` and the re-derived `OrgnlPmtInfId`) — and omitted,
never invented, when the transfer was never exported. `GrpHdr/MsgId`
is deterministic (`<transferID>/cxl`).

Semantics:

- **Request, not reversal** — the export changes no transfer state
  and opens no record: whether the bank honours the request is
  confirmed by a pain.002 / pacs.002 receipt, never by this document.
  The in-ledger undo stays with `ReverseEntry` (LG-401's gate reuses
  its `ErrAlreadyReversed`).
- **Gates** — unknown transfer `404`; pending-review transfer `422`
  (a frozen transfer never left the ledger, so there is nothing for
  the bank to cancel — approve or reject the review first);
  already-reversed transfer `409` (the money is already undone
  in-ledger; a partial reversal does not block, the remainder is
  still live); missing debtor/creditor IBAN `422`, fail-closed;
  missing `transfer_id` or an invalid reason `400`. `GET /metrics`
  counts exports as `ledger_pain007_exports_total`.
- **Read-only** — read lock throughout, no version bump, no journal
  rows, no audit event. Repeat exports are byte-identical modulo the
  wall-clock `CreDtTm` line; the `MsgId` is the stable identifier.

```bash
curl -s 'localhost:8080/exports/pain007?transfer_id=pay-1&reason=CUST' -o cancel.xml
# 200 pain.007.001.02: <CstmrPmtCxlReq>/<OrgnlPmtInfAndSts>/<TxInfAndSts>/<OrgnlEndToEndId>pay-1
```

Inbound (LG-424): `POST /exports/pain007/apply` consumes a
counterparty customer's `pain.007.001.02` cancellation request —
outbound is asking the bank to cancel, inbound is executing the
cancellation: the request's `OrgnlEndToEndId` names the original
transfer, its `OrgnlTxRef` amount must equal that transfer's
amount (a mismatch fails closed into the repair queue — the
request points at a different payment), and the stated reason
must be one of `DUPL`/`AM09`/`FRAD`/`CUST`. Applying reverses the
transfer's principal journal entry (`ReverseEntryWithMetadata`,
idempotency key `pain007-apply:<GrpHdr MsgId>`), so a re-sent
request is an idempotent no-op returning the stored reversal,
and a transfer the operator already reversed is a no-op the same
way. Unknown original transfer `404`, amount mismatch `422`,
malformed document or illegal reason `400` — each parked in the
repair queue with a `repair_id` in the error body, plus a
`pain007_reversal_rejected` audit event; a fresh reversal emits
`pain007_reversal_applied` (`msg_id`/`orgnl_end_to_end_id`/
`reason_code`/`amount_cents`). No partial cancellation: the
`OrgnlTxRef` amount is the original amount, never a cancellation
amount. Whether the bank accepts the cancellation is still
confirmed by a pain.002 / pacs.002 receipt, never by this
application. Counter: `ledger_pain007_applies_total`.

Go: `ledger.ExportPain007` / `ledger.RenderPain007Request`.

### `GET /exports/mt101` — SWIFT FIN MT101 customer request-for-transfer export

The same instruction in FIN form: `GET
/exports/mt101?debtor=<account>&execute_on=2026-11-12` renders the
registered transfer principals as a SWIFT Category 1 MT101
"Request for Transfer" (see `ledger.ExportMT101`) — the FIN twin
of the pain.001 export, for counterparties and scenarios that
still accept the FIN form. Query parameters: `debtor` (required,
the single debit account — sequence A `:50H:` holds one), `creditor`
(optional payee filter), `currency` (optional ISO 4217 code),
`since` / `until` (optional RFC 3339 time bounds, half-open
`[since, until)`), `execute_on` (optional RFC 3339 timestamp or
`YYYY-MM-DD` date, default the export day UTC), `charge_bearer`
(optional `OUR`/`BEN`/`SHA`, default `SHA`).

Sequence A identifies the instruction (`:15A:` `:20:` =
`MT101-` + the first 10 hex characters of the SHA-256 of the
window, the filters, the exported transfer IDs, and the execution
date — 16 characters, deterministic, so the same execution day
re-renders byte-identical — `:28D:` always `1/1`, `:50H:` =
`/<debtor IBAN>` with no name line, since the ledger holds no legal
holder name, `:52A:` the debtor's registered BIC when one exists,
`:30:` the execution date); sequence B repeats per payment (`:15B:`
`:21:` = the transfer ID, `:32B:` = the currency plus the amount,
`:57A:` the creditor's registered BIC or `:57D:` with the To
account ID when none is registered, `:59:` = `/<creditor IBAN>`,
`:71A:` the charge bearer). There is no `:50a:` in sequence B, no
`:33B:`/`:36:` (a single-currency transfer has no exchange leg),
and no `:70:` (a transfer has no memo field). The filter
vocabulary, the pending-review exclusion, and the fail-closed IBAN
rule are shared with pain.001 — except that zero matching payments
is an explicit refusal (`400`): an MT101 with no sequence B is not
an instruction a bank can act on. The export is read-only and
emits one structured audit event (`mt101_exported`, details
`msg_id` / `tx_count` / `ctrl_sum_cents` / `currency`); it does
not register into the pain.001 instruction lifecycle below — no
pain.002 can answer an MT101, so instruction state tracking stays
on the ISO side. A missing debtor, a bad charge bearer, a bad
execution date, or zero matching payments is a `400`; a payment
whose debtor or creditor has no registered IBAN is a `400` as
well, fail-closed. `GET /metrics` counts exports as
`ledger_mt101_exports_total`.

Inbound: `POST /exports/mt101/apply` consumes a customer's SWIFT FIN MT101
(see `ledger.ParseMT101` / `ledger.ApplyMT101`) — the FIN twin of the
pain.001 inbound intake, sharing the same booked/parked apply entry:
each `:21:` books one transfer through `PostTransfer` (frozen/overdraft,
daily limit, accounting period, denylist, and dual-control gates all
apply), and a transfer refused by any gate parks in the repair queue
instead of blocking the other payments. `:20:` is the message reference
and, together with `:21:`, the idempotency key: re-applying the same
`:20:`+`:21:` with the same terms is a no-op returning the stored
outcome, and reusing it for different terms is a `422`. The `:50H:`
debtor IBAN and every `:59:` creditor IBAN must name a registered
account (unknown is a fail-closed `422` — the ledger never debits or
credits an unknown account); a `:52A:` must match the debtor's
registered BIC and a `:57A:`/`:57D:` must name the creditor's registered
BIC / account ID. `:28D:` must be `1/1`, `:32B:` carries an ISO 4217
currency and a positive amount, `:71A:` is `OUR`/`BEN`/`SHA` (default
`SHA`, the FIN code for the pain.001 `SHAR` default). Each booked
transfer emits one `mt101_transfer_booked` audit event (details
`msg_id` / `transfer_id` / `amount` / `currency`). Parsing is strict
along the MT202 precedent (block structure, field order, full field
validation, CRLF tolerance, out-of-set fields refused, trailing
newline tolerated). There is no pain.001 instruction lifecycle
registration — no pain.002 can answer an MT101 — and no `:70:`,
`:23E:`/`:77B:`, or FX leg. A malformed FIN document is a `400`; an
unknown account or a `:20:`+`:21:` reused for different terms is a
`422`. `GET /metrics` counts applies as `ledger_mt101_applies_total`.

Scope note, stated plainly: cross-border payment instructions
completed the MT→MX migration on 2025-11-22, so the MT101 serves
counterparties and scenarios that still accept the FIN form; it is
not presented as the default channel for a new cross-border
onboarding.

A transfer schedule can be pre-announced to its servicing bank as
a SWIFT FIN MT210 notice to receive: `GET
/exports/mt210?schedule_id=<id>&servicing_bic=<bic>` renders the
next run (see `ledger.ExportMT210Registered`). Where MT300/MT304/MT320
confirm contracts that already exist, MT210 covers the other side
of the timeline — a payment that is due to arrive. The direction
is account owner to account bank: the sender is the To account
(the beneficiary), the receiver the servicing bank named by the
caller, so the bank can prepare liquidity and reconciliation
before the money lands. The notice states `:20:` = the schedule
ID, `:25:` = the account to be credited (the To account's
registered IBAN, falling back to the account ID), `:30:` = the
next run date (6-digit `YYMMDD`), then the repeating sequence
once, for the next run only: `:21:` = the run transfer ID
(`<ID>/run/<seq>`), `:32B:` = the principal to be received,
`:52A:` the ordering institution when the From account has a
registered BIC, otherwise `:50D:` the ordering customer named by
account ID — never both. There is no `:56a:` and no `:72:` (the
repeating sequence stops at `:56a:`, and the schedule's memo rides
the journal entry, not the notice). `:32B:` is the principal only:
a per-run fee is a separate fee leg and never reduces the amount
the beneficiary is told to expect. An FX schedule cannot be
notified — the receivable amount is only known when the rate is
looked up at fire time (400). Only an active schedule notifies: a
paused, cancelled, completed, or exhausted schedule is 422, an
unknown ID 404, and a missing `schedule_id` / `servicing_bic`, an
invalid servicing BIC, or a schedule that cannot be rendered as a
valid MT210 400. One MT210 notifies one run: `:30:` is shared
across the whole message, so a multi-run notice would mix value
dates. Like MT300, the export is read-only and repeat exports are
byte-identical until a run fires (then `RunSeq` advances and
`:21:` / `:30:` move with it). The export is registered under its
`:20:` (the schedule ID): a re-sent export with the same terms
returns the stored message instead of rendering twice, a `:20:`
reused for a different servicing BIC is refused (422), and when a
run fires the next export supersedes the stored notice with the
new run's issue — the registry holds the latest issue, not one
run. The registration is in-memory only: a restart clears it, and
a re-export after a restart re-renders and re-registers. Each
registration lands one `mt210_exported` audit event (msg_id /
schedule_id / run_seq / sender_lt, trace `:20:`); a replay emits
no second event. The registry proves only that this ledger
rendered the notice — not that it was sent — and is the anchor the
MT295 MT210 tier consults (LG-481). `GET /metrics` counts exports as
`ledger_mt210_exports_total`.

The inbound direction is the mirror: `POST /exports/mt210/apply`
consumes a counterparty's SWIFT FIN MT210 notice to receive (see
`ledger.ParseMT210` / `ledger.ApplyMT210`) — the FIN equivalent
of the camt.057 inbound half, registering into the same
`ExpectedReceipt` registry. The body is the raw FIN text; `:20:`
is the MsgId (the replay key), `:21:` the NotificationID, `:25:`
the account to be credited (a registered IBAN, else the account
ID — never a fabricated BIC), `:30:` the expected value date
(6!n `YYMMDD`, rendered `YYYY-MM-DD`), `:32B:` the principal
only (a per-run fee never reduces it), and `:50a:` / `:52a:`
exactly one ordering party — `:52A:` the BIC when the ordering
party is a financial institution, else `:50D:` the ordering
customer named by account ID — carried verbatim as the debtor.
Only the forecast registers: no journal rows, no version bump, no
money moved — the registered receipt counts as the fifth
intraday-liquidity source (`notified_inflow_cents`) on its
expected value date and nowhere else, so it can never
double-count against a later pacs.008/pacs.009 receipt of the same
money. A re-sent `:20:` with the same notification is an
idempotent no-op; a `:20:` reused for a different notification is
a conflict (422). A malformed FIN document is a 400, an unknown
`:25:` account a 404 — like camt.057's unknown `Acct`, not like
MT320's unknown deposit (422): the notice names an account to be
credited, not a contract to match — and fail-closed refusals park
in the repair queue, the error body carrying the repair record ID.
No cancellation is built here: a counterparty's camt.058 advice
already cancels `ExpectedReceipt` records by MsgId, so an MT210
registration is naturally cancellable the same way a camt.057 one
is. `GET /metrics` counts applies as
`ledger_mt210_applies_total`.

A sent MT210 can be withdrawn with a SWIFT FIN MT292
cancellation of notification to receive: `GET
/exports/mt292?schedule_id=<id>&servicing_bic=<bic>&original_date=<YYYY-MM-DD>&reason=<text>`
renders the next run's cancellation request (see
`ledger.ExportMT292`). MT292 is MT210's twin — that one notifies,
this one cancels the same notification — and the FIN twin of the
camt.058 cancellation advice below: same source (the same
schedule, the same next run), same direction (account owner to
account bank), same state gate. The message carries `:20:` = a
deterministic reference (`MT292-` plus the first 10 lowercase hex
characters of the SHA-256 of the run transfer ID
`<ID>/run/<seq>`, exactly 16 characters), `:21:` = the schedule
ID (the original MT210's `:20:`), `:11S:` = `210` plus the
original MT210's issue date (`YYMMDD`), and `:79:` only when a
reason is given (verbatim free text). `original_date` is required
and is never defaulted: the ledger records neither whether an
MT210 was sent nor when, so the caller supplies the issue date
from its own records — `NextRunAt` is the next run's date, not
the notice's issue date, and is never substituted. An FX schedule
can be cancelled — the MT292 carries no amount. Only a schedule
whose notification premise is dead exports: paused, cancelled,
completed, or an active schedule whose next run has passed its
`EndsAt` is 200; a still-active schedule with a live next run is
422; an unknown ID is 404; and a missing `schedule_id` /
`servicing_bic` / `original_date`, an unparseable `original_date`,
an invalid servicing BIC, or a schedule that cannot be rendered
as a valid MT292 is 400. Operator flow for correcting a notice:
pause the plan, export the MT292 to withdraw the old notice,
resume the plan, and issue a new MT210. The export is the
cancellation request, not the cancellation itself — the schedule
keeps its status, and whether the bank honours the request is
confirmed by its own reply, which arrives as an inbound MT296
(registered below) — not an inbound MT292 (the reverse direction
is parsed, below).
One MT292 cancels one run: the next run only. Like MT210, the
export is read-only and repeat exports are byte-identical (`:20:`
pinned to schedule plus `RunSeq`, `:11S:` pinned to the
caller-supplied `original_date`). `GET /metrics` counts exports
as `ledger_mt292_exports_total`.

The export is registered under its `:20:` (`mt292Exports`): the
registry records the schedule, run, options, and rendered message,
so a re-sent `:20:` with the same terms returns the stored message
(a no-op success) and a `:20:` reused for different terms (a
different servicing BIC, original date, or reason) is a 422.
Registration proves only that this ledger rendered the message —
not that it was sent (block 1 session/sequence are zero-filled)
and not that the bank honoured it (that is confirmed by its reply,
the inbound MT296 below). The registry is in-memory only: the
hash-chained `mt292_exported` audit event (`msg_id` /
`related_reference` / `schedule_id` / `run_seq` / `sender_lt`) is
the durable record, and a restart clears it — a late MT296 answer
arriving after a restart falls back to the shape gate, exactly as
before. A new run sequence exports under a new `:20:` and never
collides with the old registration.

The reverse direction — a counterparty's MT292 cancelling one of
its MT210 notices to this ledger — is `POST /exports/mt292/apply`
with a JSON body `{"mt292": "<FIN text>"}` (see
`ledger.ParseMT292`/`ApplyMT292`), the FIN twin of the camt.058
apply below: `:20:` is the request's own reference (the replay
key), `:21:` the original MT210's `:20:`, `:11S:` must read `210`
plus the original issue date (any other type is refused
fail-closed — the ledger only ever registers MT210 notifications),
and `:79:` is carried verbatim as the cancellation reason.
Applying marks the stored receipt cancelled — no journal rows, no
version bump, no money moved — and the cancelled notice stops
counting in intraday liquidity; a re-sent `:20:` is an idempotent
no-op and a `:20:` reused for a different original is a conflict.
A malformed document is 400, an unknown `:21:` original is 422
(parked in the repair queue, the error body carrying the repair
record ID), and a conflict is 422. `GET /metrics` counts applies
as `ledger_mt292_applies_total`.

The bank's answer to our MT292 — or to our MT295 query about one,
or to our MT202 transfer, or to our MT296 answer, or to our MT210
notice — comes back as a SWIFT FIN MT296:
`POST /exports/mt296/apply` with the raw FIN text as the body
(see `ledger.ParseMT296`/`ApplyMT296`). The answer's `:20:` is
its own reference (the replay key), its `:21:` names the MT292 it
answers — which must have the `MT292-` plus 10 lowercase hex
shape our own MT292 `:20:`s carry and be registered in the
outbound MT292 registry (a shape alone is not enough: the answer
must name a cancellation request this ledger actually rendered) —
or the MT295 it answers,
which must have the `MT295-` plus 10 lowercase hex shape and be
registered in the outbound MT295 registry (a shape alone is not
enough: the answer must name a query this ledger actually
rendered), or the MT202 it answers, which must be registered in
the outbound MT202 registry (the caller-supplied `:20:` carries
no shape, so the lookup alone anchors it), or the MT296 it
answers, which must be registered in the outbound MT296 registry
(the operator-supplied `:20:` carries no shape, so the lookup
alone anchors it), or the MT210 it answers, which must be registered in the
outbound MT210 registry (the schedule ID `:20:` carries no shape, so the lookup
alone anchors it). Its `:76:` carries the bank's
answer lines verbatim (`/CNCL/`, `/RJCR/`, `/PDCR/`, or any other
text: the ledger runs no accept/reject code table off them), and
its `:77A:` and `:79:` carry the narrative verbatim. Registering
an answer moves nothing — no journal rows, no schedule status
change, no version bump — and the `:21:` lives only in the
registration and the `mt296_answer_received` audit event. The five
tiers are deliberately asymmetric: tiers (a) and (b) are shape
plus their own registry, tiers (c), (d) and (e) are pure registry lookups with
no shape gate at all. No tier does a `:21:`→schedule reverse
lookup (the SHA-256 is irreversible); the operator matches the
answer to the request from the `:21:` and the audit event. The
registries are in-memory: after a restart, or for an MT292
rendered before registration existed, a late MT296 parks in the
repair queue instead of registering — the evidence is kept (the
repair queue holds the verbatim answer), and the recovery is
deterministic: re-export the MT292 (`GET /exports/mt292` — the
same schedule and run derive the same `:20:`), or re-export the
MT296 answer (`POST /exports/mt296` — the same `:20:` with the
same terms re-renders the same answer, so the export
re-registers it), or re-export the MT210 notice
(`GET /exports/mt210` — the same schedule ID re-renders the same
notice, so the export re-registers it), and re-apply the
same MT296. An answer naming a query this ledger never rendered
parks, as does an answer naming a transfer this ledger never
rendered, or an answer this ledger never rendered, or a notice
this ledger never rendered. A
malformed document is 400, a `:21:` matching no tier (or a
`MT292-` shape naming no rendered MT292, or a `MT295-` shape
naming no rendered query, or an unregistered MT202
`:20:`, or an unregistered MT296 `:20:`, or an unregistered MT210 `:20:`) is 422 (parked in the
repair queue, the error body carrying the repair record ID), and a
`:20:` reused for different terms is 422;
a re-sent `:20:` with the same terms is an idempotent no-op.
`GET /metrics` counts applies as `ledger_mt296_applies_total`.

Answering the other way — this ledger answering a correspondent
bank's MT292 or MT295 — is `POST /exports/mt296` with a JSON body
(see `ledger.ExportMT296ForAnswered`): `sender_lt` /
`receiver_lt`, the export's own `:20:` (`transaction_reference`,
the replay key), the `:21:` (`related_reference`, the answered
request's `:20:`), the operator's `:76:` answer lines (`answers`,
mandatory — 1–6 lines of up to 35 characters each), and the
optional `:77A:` (`narrative`) and `:79:` (`description`). The
`:21:` anchors in two tiers: the `:20:` of a registered inbound
MT292 cancellation request, or the `:20:` of a registered inbound
MT295 query. The `:76:` is the operator's statement, organised per
answered object and rendered verbatim — the published answer codes
(`/CNCL/`, `/RJCR/`, `/PDCR/`) are text lines inside `:76:`, and
the ledger invents no accept/reject code table and runs no status
machine off them — the opposite of the MT196 export, whose `:76:`
is rendered from the registered answer snapshot, because a status
query asks for ledger facts while a cancellation answer reports a
decision. Rendering moves nothing — no journal rows, no
ExpectedReceipt cancellation flip, no version bump — and the audit
event is `mt296_answer_exported` (details `msg_id` /
`related_reference` / `answered_kind` / `sender_lt`). A malformed
body or invalid field is 400, an unknown `:21:` (including one
shaped like our own outbound MT292's `:20:` — registered in
`mt292Exports`, but this export answers registered inbound queries,
not our own exports) is 422 (parked in the repair queue), and a
`:20:` reused for different terms is 422; a re-sent `:20:` with
the same terms is an idempotent no-op returning the stored
message. `GET /metrics` counts exports as
`ledger_mt296_exports_total`.

The other direction of the Category 2 question-answer chain — a
correspondent bank asking this ledger about a Category 2 message
it holds — is `POST /exports/mt295/apply` with the raw FIN text
as the body (see `ledger.ParseMT295`/`ApplyMT295`). The query's
`:20:` is its own reference (the replay key), its `:21:` names the
queried message's `:20:` — an MT210 notification, an inbound
MT292 cancellation request, an inbound MT202 transfer, an outbound
MT292 cancellation request (the outbound MT292 `:20:` shape,
registered in `mt292Exports`), an outbound MT202 transfer
(registered in `mt202Exports`), an outbound MT296 answer
(registered in `mt296Exports`), or an outbound MT210
notification (registered in `mt210Exports`), looked up in the
ledger's own registries in that order, inbound tiers first — its `:75:`
carries the coded question verbatim (mandatory: a query with no
question text is malformed), and its `:77A:` and `:79:` carry the
narrative verbatim. Registering a query moves nothing — no journal
rows, no schedule status change, no ExpectedReceipt cancellation,
no version bump — and no answer snapshot is built: the answer is
organised per queried object by the later MT296 export, so a
query is evidence for the answer to come, not an answer itself.
The outbound registries are in-memory only: a restart clears
them, and a query arriving after a restart about an export made
before it parks exactly as an unknown `:21:` would — recovery is
re-export (`GET /exports/mt292` deterministically re-derives the
same `:20:`; `POST /exports/mt202` with the same `:20:` and terms
replays Duplicate; `POST /exports/mt296` with the same `:20:` and
terms replays Duplicate; `POST /exports/mt210` with the same `:20:`
and terms replays Duplicate) and then re-apply the same query. A `:21:`
naming nothing the ledger holds — including one shaped like our
own outbound MT292's `:20:` that names no rendered MT292 — is 422 (parked in
the repair queue, the error body carrying the repair record ID), a
`:20:` reused for different terms is 422, and a malformed document is 400; a re-sent `:20:`
with the same terms is an idempotent no-op. The chain now reads:
query registration (here) → answer registration (`POST
/exports/mt296/apply`, above) → answer rendering (`POST
/exports/mt296`, above) — the Category 2 twin of the Category 1 MT195/MT196
loop. `GET /metrics` counts applies as
`ledger_mt295_applies_total`.

Asking the other way — this ledger asking a correspondent bank
about a cancellation request it sent, or about a transfer it
sent — is `POST /exports/mt295`
with a JSON body (see `ledger.ExportMT295ForCancelled` /
`ledger.ExportMT295ForMT202` / `ledger.ExportMT295ForMT296` /
`ledger.ExportMT295ForMT210`): `schedule_id` / `run_seq` (the run whose outbound MT292 is
queried), or `mt202_reference` (the outbound MT202's `:20:`,
LG-475), or `mt296_reference` (the outbound MT296's `:20:`,
LG-477), or `mt210_reference` (the outbound MT210's `:20:`,
LG-481) — the four anchors are mutually exclusive — plus
`sender_lt` / `receiver_lt`, and the question — the
`:75:` coded question (`queries`, mandatory — 1–6 lines of up to
35 characters each), and the optional `:77A:` (`narrative`) and
`:79:` (`description`). The `:21:` is the queried MT292's `:20:`
(`MT292-` plus 10 lowercase hex, derived from the schedule and
run), or the queried MT202's `:20:` itself, caller-supplied, or
the queried MT296's `:20:` itself, caller-supplied, or the
queried MT210's `:20:` itself — the schedule ID, stable across
runs; and the `:20:` is derived too (`MT295-` plus 10 lowercase
hex of the SHA-256 of that `:21:` and the question body, the MT195
precedent) — neither is supplied in the body. The `:21:` anchors
in four tiers: the MT292 tier, where the schedule must exist, it must be in
MT292-exportable state (paused, cancelled, completed, or
exhausted — a still-active schedule with a live next run cannot
have had its MT292 sent), and the MT292 the `:21:` names must be
registered in `mt292Exports` (LG-471, LG-476) — a hit proves the
cancellation request was actually rendered; the MT202 tier, where
the reference must be registered in `mt202Exports` (LG-470) —
a pure registry lookup, no shape to verify, the mirror of the
inbound MT296 tier (c) (LG-472); the MT296 tier (LG-477), where
the reference must be registered in `mt296Exports` (LG-467) —
a pure registry lookup, no shape to verify, the mirror of the
inbound MT296 tier (a) (LG-469) — so the ledger can ask whether
its own MT296 answer was received and how it was disposed of,
instead of waiting for the correspondent to ask first; and the
MT210 tier (LG-481), where the reference — the schedule ID —
must be registered in `mt210Exports` (LG-479) — a pure registry
lookup, no shape to verify, the mirror of the inbound MT296
tier (d) (LG-480) — so the ledger can ask whether its own MT210
notification was received and how it was disposed of, and the
run never enters the question: a run firing supersedes the
stored notice with the next issue under the same `:20:`, so the
tier anchors the latest issue, not any one run. All four
registries are in-memory only: a restart clears them, and a query arriving before the
queried message is re-exported still parks fail-closed — re-export
the MT292 (`GET /exports/mt292` derives the same `:20:` for the
same schedule and run), the MT202, the MT296, or the MT210 (`GET
/exports/mt210` with the same schedule ID and the same servicing
BIC re-renders and re-registers the latest issue) first, then re-ask. The `:75:` / `:77A:` / `:79:` ride verbatim from the
operator — the codewords inside `:75:` are the operator's words,
never interpreted — and no query snapshot is built: the question
is the operator's words, not a fact computed at export time.
Rendering moves nothing — no journal rows, no schedule status
change, no ExpectedReceipt cancellation, no version bump — and
the audit event is `mt295_query_exported` (details `msg_id` /
`related_reference` / `schedule_id` / `sender_lt` on the MT292
tier, `msg_id` / `related_reference` / `queried_kind` /
`sender_lt` on the MT202, MT296, and MT210 tiers, which name no
schedule). A malformed body or invalid field is 400, a body
naming any two anchors is 400, an unknown schedule, a schedule
still active, or an unregistered MT292 reference is 422 (parked
in the repair queue, the error body carrying the repair record
ID), an unregistered MT202, MT296, or MT210 reference is 422 the
same way, and a `:20:` reused for different terms is 422; a
re-sent `:20:` with the same terms is an idempotent no-op
returning the stored message. `GET /metrics`
counts exports as `ledger_mt295_exports_total`. The chain now
reads both ways: inbound query registration (`POST
/exports/mt295/apply`, above) → outbound query rendering (here)
→ answer registration (`POST /exports/mt296/apply`, above) — the
outbound query is the half the inbound half alone could never
prove, and its answer comes back as an inbound MT296 whose `:21:`
names this export's `:20:` — the inbound gate's second tier
(LG-469), which registers exactly when the `:21:` is a `MT295-`
shape found in the `mt295Exports` registry built here (a
`MT295-` shape naming no rendered query still parks fail-closed).

The same notice exists in ISO 20022 syntax: `GET
/exports/camt057?schedule_id=<id>&servicing_bic=<bic>` renders
the next run as a camt.057.001.07 `NotificationToReceive` (see
`ledger.ExportCAMT057`), the MX twin of the MT210 above — same
source (the same schedule, the same next run), same direction
(account owner to account bank: the To account is the
beneficiary, the servicing bank named by the caller is the
receiver), same limits: one run per notice, the per-run fee is a
separate leg and never reduces the amount, and an FX schedule
cannot be notified (400) because the receivable amount is only
known when the rate is looked up at fire time. The document
carries `GrpHdr` with a deterministic `MsgId`
(`camt057-<schedule>-<runSeq>`) and a wall-clock `CreDtTm`, and
one `Ntfctn` with `Id` repeating the `MsgId`, `Acct` naming the
account to be credited (the To account's registered IBAN,
falling back to the account ID), `AcctSvcr` naming the servicing
bank, `TtlAmt` the principal, `XpctdValDt` the next run date,
`Dbtr` the From party (its registered BIC as an agent, else the
account ID as a party name), and a single mandatory `Itm` with
the run transfer ID (`<ID>/run/<seq>`), the same amount, and the
same value date. Only an active schedule notifies: a paused,
cancelled, completed, or exhausted schedule is 422, an unknown
ID 404, and a missing `schedule_id` / `servicing_bic`, an invalid
servicing BIC, or a schedule that cannot be rendered as a valid
camt.057 400. Repeat exports are byte-identical modulo the
`CreDtTm` line until a run fires (then `RunSeq` advances and
`MsgId` / `XpctdValDt` move with it). `GET /metrics` counts
exports as `ledger_camt057_exports_total`.

The inbound direction is the mirror: `POST /exports/camt057/apply`
consumes a counterparty's camt.057.001.07 `NotificationToReceive`
(see `ledger.ApplyCAMT057`) — outbound is this ledger pre-advising
its own bank of a receipt, inbound is a counterparty pre-advising
this ledger of money it will send. The body is the raw XML; the
notification's `Acct` selects the account to be credited (a
registered IBAN, else the `Othr/Id` account ID — never a fabricated
BIC), its `GrpHdr MsgId` is the replay key, and its `TtlAmt` /
`XpctdValDt` / `Dbtr` are recorded with the applying operator.
Only the forecast registers: no journal rows, no version bump, no
money moved — the registered receipt counts as the fifth
intraday-liquidity source (`notified_inflow_cents`) on its expected
value date and nowhere else, so it can never double-count against
a later pacs.008/pacs.009 receipt of the same money. A malformed
document is 400, an unknown `Acct` 404, a `MsgId` reused for a
different notification 422; fail-closed refusals park in the
repair queue and the error body carries the repair record ID.
`GET /metrics` counts applies as `ledger_camt057_applies_total`.

One registered notice reads back by MsgId:
`GET /expected-receipts/{msg_id}` (LG-623, read-only) returns the
current record in an `{"expected_receipt": {...}}` envelope —
account, amount, expected value date, debtor, and items exactly
as registered — so an operator can confirm after the fact
whether the notice still stands or was withdrawn, with the
`cancelled` / `cancel_msg_id` / `cancel_reason` fields when it
was; a cancelled receipt no longer counts in intraday
liquidity's `notified_inflow_cents`. The registry is shared, so
notices registered through the MT210 inbound route
(`POST /exports/mt210/apply`) read back on the same route. The
MsgId matches exactly (case preserved); a blank MsgId is 400 and
an unknown one 404 (`expected receipt not found`).

A camt.057 notice can be withdrawn with its cancellation advice:
`GET /exports/camt058?schedule_id=<id>&servicing_bic=<bic>&reason=<text>`
renders the next run as a camt.058.001.08
`NotificationToReceiveCancellationAdvice` (see
`ledger.ExportCAMT058`), the twin of the camt.057 above — same
source (the same schedule, the same next run), same direction
(account owner to account bank: the To account is the
beneficiary, the servicing bank named by the caller is the
receiver), one run per advice. The document carries `GrpHdr` with
a deterministic `MsgId` (`camt058-<schedule>-<runSeq>`) and a
wall-clock `CreDtTm`, and `OrgnlNtfctn` carrying only the original
notification's identifiers: `OrgnlMsgId` and `OrgnlNtfctnId` are
both the camt.057 deterministic `MsgId`
(`camt057-<schedule>-<runSeq>`) for the same schedule and run —
no amount is restated, so an FX schedule is revocable here, the
opposite of camt.057. `CxlRsn` carries the operator's free-form
reason (`Rsn` / `Prtry`) only when one is given; an empty reason
omits the block entirely, never a defaulted code. The status gate
is deliberately the opposite of camt.057's active-only gate: a
paused, cancelled, completed, or exhausted schedule exports with
200, while an active schedule with a live next run is 422 — the
money is still coming, so withdrawing the notice would be a false
statement. An unknown ID is 404, and a missing `schedule_id` /
`servicing_bic`, an invalid servicing BIC, or a schedule that
cannot be rendered as a valid camt.058 is 400. The operator flow
for correcting a notice is pause the plan, cancel the old notice
with this advice, resume the plan, and re-issue a new notice; the
advice itself cancels no plan and the ledger records neither
whether camt.057 was sent nor when. Repeat exports are
byte-identical modulo the `CreDtTm` line until a run fires (then
`RunSeq` advances and both `MsgId`s move with it). `GET /metrics`
counts exports as `ledger_camt058_exports_total`.

Inbound, a counterparty's advice is consumed the same way:
`POST /exports/camt058/apply` takes a raw camt.058.001.08
`NtfctnToRcvCxlAdvc` document — `GrpHdr MsgId` is the advice's
replay key, `OrgnlNtfctn` names the camt.057 notification it
withdraws (`OrgnlMsgId` and `OrgnlNtfctnId`, which must agree
with the registered receipt both ways), and `CxlRsn/Rsn/Prtry`
carries the reason verbatim into the audit event. The two
directions are exact mirrors: outbound is our advice to
disregard our own notice, inbound is consuming the
counterparty's advice to disregard theirs. Applying an advice
marks the stored receipt cancelled and keeps the record for
audit — it only cancels the forecast, never the books: no
journal rows, no version bump, no money moved, and the
cancelled notification stops counting in intraday liquidity
(`notified_inflow_cents`) on its day and every later day. A
replayed advice MsgId, and a second advice on an
already-cancelled notification, are both duplicate no-ops. A
malformed document is 400, an unknown original notification
404, a reused MsgId or a disagreeing `OrgnlNtfctnId` 422;
fail-closed refusals park in the repair queue and the error body
carries the repair record ID. `GET /metrics` counts applies as
`ledger_camt058_applies_total`.

### pain.001 付款指令状态机（LG-99）

每次 `GET /exports/pain001` 导出都会在账本内注册一条付款指令
（`PainInstruction`），以确定性的 `MsgId` 为键。同一参数、同一内容
的重复导出是幂等的：返回已有记录，不产生新的注册、不写审计事件。

**指令级状态**：`registered` → `exported` → `accepted` / `rejected` →
`settled`。其中 `rejected` 与 `settled` 为终态——被银行拒绝或已结算
的指令不会复用同一 `MsgId` 重发，修正原因后重新导出会得到新的
`MsgId`。

**逐笔（per-tx）状态**（合法转移表）：

| 当前状态 | 银行回执 / 操作 | 新状态 |
|---|---|---|
| `exported` | `accepted` | `accepted` |
| `exported` | `rejected`（可带 `reason`，原文保存） | `rejected` |
| `accepted` | 对账确认（`POST .../settle`） | `settled` |

- 同一状态的回执重放是 no-op（幂等），不产生转移、不写审计事件。
- 非法转移（如 `accepted` → `rejected`、`settled` 之后再收回执）整批
  拒绝，返回 `422`，记录保持原样（回执按整批原子应用）。
- 指令级状态由逐笔状态汇总得出：全部 `settled` → `settled`；全部
  `accepted`/`settled` → `accepted`；全部 `rejected` → `rejected`；
  其余（有未回执或混合）保持 `exported`。
- `POST .../settle` 只把银行已 `accepted` 的笔推进到 `settled`，
  **绝不替银行接受**：未回执（`exported`）的笔保持不动，被拒绝的笔
  保持拒绝。这是刻意设计——结算是操作员的确认动作（attestation），
  而不是自动对账扫描的副作用。

**新增端点**：

- `GET /exports/pain001/{msgid}/status` — 指令记录：`msg_id`、`state`、
  `exported_at`、`tx_count`、`ctrl_sum_cents`、`currency` 与逐笔状态。
  未知 `msg_id` → `404`。
- `GET /exports/pain001/instructions` — 全部指令记录按 `msg_id` 排序的
  清单（信封 `{"pain_instructions":[...]}`，空为 `[]`），可用
  `?state=registered|exported|accepted|rejected|settled` 与 `?currency=`
  过滤（两者取交集；未知 state → `400`，未知 currency → 空清单）。
- `POST /exports/pain001/{msgid}/receipts` — 录入银行回执（pain.002
  风格），body 为 `{"receipts":[{"tx_id":"…","status":"accepted|rejected","reason":"…"}]}`。
  空批量 → `400`；未知 `msg_id` → `404`；未知 `tx_id`、未知状态、非法
  转移 → `422`。操作员身份来自 `x-ledger-actor` 请求头。
- `POST /exports/pain001/{msgid}/settle` — 操作员对账确认，把已接受
  的笔推进到 `settled`。未知 `msg_id` → `404`。

**审计**：每次状态转移（逐笔与指令级）都会写一条哈希链审计事件，
`op` 为 `pain001_status`，`details` 包含 `msg_id` / `tx_id` / `from` /
`to`（银行给出的 `reason` 一并记录），`trace_id` 为 `msg_id`。

**对账报告**：`POST /reconcile` 的报告新增 `pain001_pending` 小节，
列出所有未达到 `settled` 终态的指令（含被拒绝的——它的钱从未结算，
操作员需要看到它去修正重发），即操作员的对账确认工作清单。

**快照**：指令注册表随快照配置 round-trip（按 `msg_id` 确定性排序），
恢复后的账本保留每条指令的回执/结算位置，可继续转移；损坏的快照
记录（未知状态、重复 `msg_id`/`tx_id`）在导入时直接拒绝。

`GET /metrics` 新增 `ledger_pain001_status_queries_total`、
`ledger_pain001_receipts_total`、`ledger_pain001_settlements_total`。

```bash
# 查状态
curl -s localhost:8080/exports/pain001/<msgid>/status | jq .state
# 录银行回执
curl -s -X POST localhost:8080/exports/pain001/<msgid>/receipts \
  -H 'Content-Type: application/json' \
  -d '{"receipts":[{"tx_id":"st1","status":"accepted"},{"tx_id":"st2","status":"rejected","reason":"AC03"}]}'
# 对账确认（结算）
curl -s -X POST localhost:8080/exports/pain001/<msgid>/settle \
  -H 'x-ledger-actor: night-ops'
```

### pain.002 银行状态回盘（LG-162）

`POST /exports/pain002/apply` 是 pain.001 出站状态报告的逆操作：解析银行返回的
ISO 20022 pain.002.001.03（`CstmrPmtStsRpt`），按 `OrgnlMsgId` 找到对应的
pain.001 付款指令，把每笔 `TxInfAndSts` 的银行 verdict 推进转账状态机。
`OrgnlEndToEndId` 即导出时的 transfer ID（EndToEndId），天然关联原指令的幂等键。

状态映射：

| TxSts | 含义 | ledger 状态 |
|---|---|---|
| `ACSC` | AcceptedSettlementCompleted（已结算） | `accepted` |
| `ACCP` | AcceptedCustomerProfile（已受理） | `accepted` |
| `RJCT` | Rejected（拒绝） | `rejected`，`StsRsnInf/Rsn/Cd` + `AddtlInf` 原文进审计事件 reason |
| `PDNG` | Pending（银行未定论） | 跳过，保持 `exported`，不记事件 |

语义：
- 解析 fail-loud：XML 非法、`OrgnlMsgNmId` 既非 `pain.001.001.03` 又非
  `pain.008.001.02`（LG-406）、`TxSts` 非法 → 400，整份拒绝。`pain.008.001.02`
  的回盘走 `POST /exports/pain008/apply`（见 pain.008 节），同一解析器、同一
  TxSts 词汇表，pacs.010 前缀仍拒。
- 应用复用 `RecordPain001Receipts`：整批先校验后应用、重放幂等（same-state no-op）、每笔转移记哈希链 `pain001_status` 审计事件 + outbox。
- 全 `PDNG` 的回盘是显式 no-op：返回指令不变，不记事件——pending 是信息，不是 verdict。
- 刻意**不**驱动 `PayoutInstruction`：`SettlePayout`/`FailPayout` 需要银行对账单行证据并记账冲销，是操作员 attestation，read-only 的回盘不能代行；`GrpSts` 仅作参考，与逐笔 verdict 不一致时以逐笔为准。
- `404` 未知 `OrgnlMsgId`；`422` 未知转账/非法转移。`x-ledger-actor` 取操作员身份。计数器 `ledger_pain002_applies_total`。

```bash
curl -s -X POST localhost:8080/exports/pain002/apply \
  -H 'Content-Type: application/xml' -H 'x-ledger-actor: night-ops' \
  --data-binary @bank-status-pain002.xml | jq '{state, txs: [.txs[] | {tx_id, state}]}'
# 200 {"state":"exported","txs":[{"tx_id":"st1","state":"accepted"},{"tx_id":"st2","state":"rejected"}]}
```

### pain.002 客户付款状态报告导出（LG-205）

`GET /exports/pain002?msgid=<pain.001 MsgId>` 是 LG-162 入站回盘的出站镜像：
为企业客户生成 ISO 20022 pain.002.001.10（`CstmrPmtStsRpt`），报告其发起的
付款在银行侧的处理状态。`OrgnlMsgId` 即原 pain.001 指令 MsgId，
`OrgnlMsgNmId` 为 `pain.001.001.03`；每笔 `TxInfAndSts` 的
`OrgnlEndToEndId` 即 transfer ID。

状态映射（入站映射的精确逆操作）：

| ledger 状态 | TxSts | 含义 |
|---|---|---|
| `exported` | `PDNG` | Pending（银行未定论） |
| `accepted` | `ACCP` | AcceptedCustomerProfile（已受理、待结算） |
| `settled` | `ACSC` | AcceptedSettlementCompleted（已结算） |
| `rejected` | `RJCT` | Rejected（拒绝，银行 reason 原文进 `StsRsnInf/AddtlInf`） |

语义：

- `GrpSts` 由逐笔状态推导：全一致时取该状态，混合时为 `PART`——混合报告
  绝不宣称逐笔不支持的组 verdict。
- `GrpHdr MsgId` 确定性：由原 MsgId + 逐笔状态派生（`pain002-<orig>-<hash>`），
  同状态重导出得同一 MsgId，状态变化则 MsgId 变化（与 pain.001 MsgId 同款
  内容绑定原则）。
- 只读导出：不 bump 版本、不落账、不消费幂等键；仅记一条
  `pain002_exported` 审计事件（msg_id/orgnl_msg_id/tx_count/grp_sts）。
- 刻意不对称：`ACSC` 只来自操作员结算确认（`SettlePain001Instruction`），
  银行受理（`ACCP`）绝不直接宣称为已结算——ledger 从不替银行宣称钱已到账。
- `400` 缺 msgid；`404` 未知指令（`ErrUnknownPainInstruction`，fail-closed：
  没导出过的指令的状态报告是编造，不是报告）。计数器
  `ledger_pain002_exports_total`。

```bash
curl -s 'localhost:8080/exports/pain002?msgid=<msgid>' -H 'Accept: application/xml'
# 200 <?xml ...?><Document xmlns="urn:iso:std:iso:20022:tech:xsd:pain.002.001.10">...
```

### pacs.004 退汇入站处理（LG-206）

`ParsePacs004` + `ApplyPacs004Return` 是 LG-169 出站 pacs.004 导出的入站
镜像：银行发回的 pacs.004（`PmtRtr`，接受 `.001.02` 与 `.001.10` 两个
版本）报告一笔已结算 payout 的资金退回，ledger 据此过账并推进状态。

- 匹配键：`OrgnlEndToEndId` 即 payout ID（LG-169 导出时即以 payout ID
  填充该字段），故本仓自己发出的退汇可往返解析入账；原因码复用出站
  的 admitted 词汇（`DUPL`/`AM09`/`AC03`/`CUST`），未知原因码解析即拒。
- 全额退汇 only：退汇金额与币种必须与结算 payout 完全一致。部分退汇
  （金额或币种不一致）是另一种商业事件（部分退款、扣费、争议切片），
  ledger 不猜——连同未匹配原付款一起 fail-closed 进 repair queue
  （LG-177），返回 repair record ID，绝不静默丢弃银行报文。
- 入账：冲正分录为结算腿的镜像（debit clearing / credit payee，
  确定性 ID `payout/<id>/return`），payout 状态 settled → `returned`
 （新状态；camt.056 默认分支 fail-closed 拒绝已退汇指令）。记一条
  `pacs004_return_applied` 审计事件。
- 幂等：同一 MsgId 重复入账为 no-op 成功（返回原冲正分录 ID，不重记
  账）；另一 MsgId 对已退汇 payout 的二次退汇以
  `ErrPacs004AlreadyReturned` 拒绝——钱已回来，无可再冲。
- repair queue 中的退汇记录是可见性停车，不是可重提指令：其 Maker
  恒为空，CreatePayout 门永远过不了——重提一个被停车的退汇绝不能凭空
  造出一笔付款；操作员在账外与银行解决，记录随 repair TTL 过期。
- HTTP 入口 `POST /exports/pacs004/apply`（LG-413）：请求体为原始
  pacs.004 XML，`x-ledger-actor` 记操作员身份；`200` 回
  `Pacs004ReturnResult`（`applied`/`duplicate`/`payout_id`/
  `reversal_entry_id`）。错误映射：解析拒 `400`；未知原付款 `404`
  （repair_id 随错误体返回）；未结算、已退汇、金额不符 `422`
  （金额不符同样带 repair_id，未结算与已退汇无 repair 记录可给）。
  同一 MsgId 重放为 `200` no-op 成功。计数器
  `ledger_pacs004_applies_total`。

### pain.010 授权修改导出（LG-207）

`GET /exports/pain010?mandate=<id>&creditor_scheme_id=<scheme>&effective_date=<YYYY-MM-DD>&new_creditor_iban=&new_debtor_iban=&new_max_amount_cents=&new_frequency=`
是 LG-199 pain.009 发起的后续：为一笔已注册 mandate 生成 ISO 20022
pain.010.001.02（`MndtAmdmntReq`），向债务人银行申请修改授权——债权人
或债务人账户变更、单笔扣款上限调整、扣款周期变更。

- 结构：`OrgnlMndt`（原授权号 + 债权人 scheme ID）+ `AmdmntInf`
  （实际修改项 + 生效日期 `FrDt`）。只渲染真正修改的字段：未改字段
  不出现在报文中，绝不把旧值重述一遍；零修改项的空修改请求直接
  拒绝，不发空文。
- 只读导出：不 bump 版本、不落账、不改 mandate 行；仅记一条
  `pain010_exported` 审计事件（msg_id/mandate_id/creditor_scheme_id/
  effective_date/amended_fields）。导出的是修改请求，不是修改本身——
  银行在生效日执行修改，ledger 下一次按新条款 pain.008 扣款是独立
  的操作员决策，导出本身不自动改变任何扣款行为。
- Fail-closed：缺 scheme、零修改项、缺生效日、负上限、无效 IBAN、
  频率不在 mandate 词汇内、未知授权、授权未有效激活（暂停/取消/
  过期）一律拒绝；其中“修改未生效”对应授权本身未有效激活——对已死
  授权的修改无从谈起。过去生效日不拒绝：回溯修改是银行的决定，
  ledger 不替银行立政策。
- `GrpHdr MsgId` 确定性：`pain010-<mandate>-<生效日>`，同一修改轮次
  重导出得同一 ID，不同生效日换 ID。`400` 缺参数/非法修改项；
  `404` 未知授权；`422` 授权未激活。计数器
  `ledger_pain010_exports_total`。

入站（LG-425）：`POST /exports/pain010/apply` 消费对方债权人发来
的 `pain.010.001.02`（`MndtAmdmntReq`）——出站是我方请求修改、入
站是登记对方请求的修改：`OrgnlMndt` 指明授权，`AmdmntInf` 的修
改项逐项走既有 amend 入口（债权人/债务人账户、上限、`MaxAmt` 的
币种、频率），另记一条 `pain010_amendment_applied` 审计事件
（msg_id/mandate_id/changed_fields）。`FrDt` 是修改生效日（必
填），不是授权的有效期起止——报文不载有效期窗口修改，本项亦
不改 `ValidFrom`/`ValidUntil`。同一 `MsgId` 同条款重放幂等
no-op，不同条款拒（`422`）；未知授权 `404`，未激活授权 `422`
（沿出站守门），缺生效日/零修改项/非法字段 `400`。先登记修改、
再收银行回执（LG-405 pain.012 是银行对修改请求的裁决，不是修
改本身）。计数器 `ledger_pain010_applies_total`。

### pain.011 授权撤销请求导出（LG-402）

`GET /exports/pain011?mandate=<id>&creditor_scheme_id=<scheme>&reason=<可选>`
是 mandate 生命周期的收尾：为一笔已注册 mandate 生成 ISO 20022
pain.011.001.03（`MndtCxlReq`），向债务人银行请求撤销授权——
此后不再按该授权扣款。

- 版本核对：pain.011.001.02 并非注册版本——注册表只有 .001.01
  （2009 年 Payments Mandate MDR，`MandateCancellationRequestV01`）
  与 .001.03（2013 年 Payments Mandates MDR，
  `MandateCancellationRequestV03`；Nordea 亦只有 .01/.03 两版
  MIG），故本导出取 .001.03。报文形按 LG-402 规格取简化的
  `Mndt{OrgnlMndt, CxlRsn}` 渲染（`OrgnlMndt` 载原授权号 +
  债权人 scheme ID；`CxlRsn` 仅在 reason 给定时写，`Rsn/Prtry`
  承载自由文本原因，不编造原因码允许值表），而非 V03 完整的
  `UndrlygCxlDtls` + 全套 Cdtr/Dbtr 块——银行侧校验如需完整形，
  留待后轮升级。
- **“请求撤销”与“内部取消”的分野**：本项只生成对外请求，
  导出本身不取消任何授权——授权在账本内仍保持原状态，直至
  操作员另行调用 `CancelMandate`；银行确认与否由 pain.012 回执
  确认（见下节 LG-405）。顺序是先导出请求、银行确认、再内
  部取消。
- 与 pain.009/010 的两处分野：其一，**suspended 授权可撤销**——
  暂停中的授权在银行侧仍然存在，仍须通知撤销，active-only 门
  会把最需要撤销的授权挡在门外；其二，**IBAN 非必需**——撤销
  请求只标识授权本身（MndtId + CdtrSchmeId），报文定义不载账
  户，缺 IBAN 的授权仍可撤销。
- 只读导出：不 bump 版本、不落账、不改 mandate 行；仅记一条
  `pain011_exported` 审计事件（msg_id/mandate_id/creditor_scheme_id/
  reason_code）。已取消的授权拒绝（`ErrMandateNotActive`），已
  过期的拒绝（`ErrMandateExpired`）。
- `GrpHdr MsgId` 确定性：`pain011-<mandate>-<scheme>`，同一撤销
  请求重导出除 `CreDtTm` 外字节相同。`400` 缺参数/缺 scheme；
  `404` 未知授权；`422` 已取消/已过期。计数器
  `ledger_pain011_exports_total`。
- **入站方向（LG-426）**：`POST /exports/pain011/apply` 消费对方债权人发来的
  pain.011.001.03（`MndtCxlReq`）：按 `OrgnlMndt/MndtId` 找到授权后经
  `CancelMandate` 执行撤销——出站是“我方请求撤销”，入站是“执行对方的
  撤销请求”；active 与 suspended 均可撤销，已取消授权同 MsgId 重放幂等
  no-op（不重复记审计事件），未知授权 `404`、已过期 `422`。原因原文
  （`CxlRsn/Rsn/Prtry`）verbatim 记入 `pain011_cancellation_applied`
  审计事件（无原因则不记该字段），不翻译、不编造原因码允许值表。银行
  对本次撤销的确认仍由 pain.012 回执承载（见下节 LG-405）。计数器
  `ledger_pain011_applies_total`。

### pain.017 授权副本请求导出（LG-433）

`GET /exports/pain017?mandate=<id>&creditor_scheme_id=<scheme>`
为一笔已注册 mandate 生成 ISO 20022 pain.017.001.03
（`MndtCpyReq`），向债务人银行索取银行侧持有的授权副本——
对账、争议举证、授权迁移时，凭标准报文拿到对方的副本，而
不只是读己方登记。

- 版本与结构核对：pain.017.001.03（2013 年 Payments Mandates
  MDR，`MandateCopyRequestV03`；docs.rs `iso-20022-pain`
  crate `pain_017_001_03` 模块：`Document` 根字段
  `mndt_cpy_req`，`MandateCopyRequestV03` = GrpHdr +
  UndrlygCpyReqDtls [1..n]；`MandateCopy3` = OrgnlMsgInf [0..1]
  + OrgnlMndt [1..1] + MndtSts [0..1]）。报文形取简化的
  `MndtCpyReq{GrpHdr, UndrlygCpyReqDtls{OrgnlMndt, MndtSts}}`
  渲染（`OrgnlMndt` 载原授权号 + 债权人 scheme ID，沿 pain.011
  前例——完整 V03 在该 choice 后是全套 Mandate17 块或裸
  OrgnlMndtId；`OrgnlMsgInf` 省略，账本不存原发起报文可引用），
  而非 V03 完整的全套 Cdtr/Dbtr 块——银行侧校验如需完整形，
  留待后轮升级。
- **状态码核对**：`MndtSts/Cd` 取
  ExternalMandateStatus1Code，核对后钉死——该码表恰好只有四
  码，与账本四种有效状态一一对应：active → `ACTV`、suspended
  → `SUSP`、cancelled → `CANC`、expired → `EXPI`。未编造映射，
  也未把账本状态串原文写进报文。
- **“请求副本”与“持有登记”的分野**：本项只向银行索取对方
  持有的副本，`GetMandate` 读的是己方登记；导出的是副本请求，
  不是副本本身——银行回传的副本不在本项消费（回传解析为后轮
  另立项）。导出本身不改授权状态。
- **无状态门**：与 pain.009/010/011/018 有意的分野——副本请求
  是记录索取，不是生命周期移动，active/suspended/cancelled/
  expired 四态皆可索取；已取消授权的副本正是争议举证时最需
  要的。唯一门是存在性：未知授权 `404`、缺 scheme `400`。
  **IBAN 非必需**——与 pain.011 同，请求只标识授权本身，缺
  IBAN 的授权仍可导出。
- 只读导出：不 bump 版本、不落账、不改 mandate 行；仅记一条
  `pain017_exported` 审计事件（msg_id/mandate_id/
  creditor_scheme_id），索取授权副本是合规敏感动作。
- `GrpHdr MsgId` 确定性：`pain017-<mandate>-<scheme>`，同一请求
  重导出除 `CreDtTm` 外字节相同。`400` 缺参数/缺 scheme；
  `404` 未知授权；无 `422`。计数器
  `ledger_pain017_exports_total`。
- **入站方向（LG-437）**：`POST /exports/pain017/apply` 答复对方
  债权人发来的 pain.017.001.03（`MndtCpyReq`）：按
  `OrgnlMndt/MndtId` 找到授权后经 `GetMandate` 视图原样奉上
  副本——出站是“我方索取副本”，入站是“答复对方的索取请求”；
  active/suspended/cancelled/expired 四态皆可答复，无状态门，
  已取消授权的副本正是争议举证时最需要的。`MndtSts` 若给出须
  与有效状态一致（ACTV/SUSP/CANC/EXPI 四码映射），不一致 `422`
  ——请求方所持状态视图已过期，带争议状态答复副本不诚实；不带
  `MndtSts` 则直接答复。只读：不改 mandate 行、不 bump 版本、
  不落账，仅记一条 `pain017_copy_served` 审计事件（msg_id/
  mandate_id/creditor_scheme_id/status）。同 MsgId 同 terms 复放
  幂等 no-op（不重复记审计事件），同 MsgId 异 terms `422`。
  未知授权 `404`、报文缺字段 `400`。计数器
  `ledger_pain017_applies_total`。

### pain.018 授权暂停请求导出（LG-432）

`GET /exports/pain018?mandate=<id>&creditor_scheme_id=<scheme>&reason=<必填>`
为一笔已注册 mandate 生成 ISO 20022 pain.018.001.03
（`MndtSspnsnReq`），向债务人银行请求暂停授权——此后暂不按
该授权扣款，但授权本身并未终结。

- 版本与结构核对：pain.018.001.03（2013 年 Payments Mandates
  MDR，`MandateSuspensionRequestV03`；docs.rs `iso-20022-pain`
  crate `pain_018_001_03` 模块：`Document` 根字段
  `mndt_sspnsn_req`，`MandateSuspensionRequestV03` = GrpHdr +
  UndrlygSspnsnDtls）。报文形按 LG-432 规格取简化的
  `MndtSspnsnReq{SspnsnReqId, OrgnlMndt, SspnsnRsn}` 渲染
  （`OrgnlMndt` 载原授权号 + 债权人 scheme ID；`SspnsnReqId`
  复用确定性 MsgId；`SspnsnRsn/Rsn/Prtry` 承载自由文本原因，
  不编造原因码允许值表），而非 V03 完整的 `UndrlygSspnsnDtls`
  + 全套 Cdtr/Dbtr 块——银行侧校验如需完整形，留待后轮升级。
- **原因必填**：完整 V03 定义里 `MandateSuspension3.sspnsn_rsn`
  是非 Option 的 `MandateSuspensionReason2` 字段，即 [1..1] 强制，
  故缺 reason 时 handler `400`，不编造缺省码、也不渲染无原因
  文档；导出恒含 `SspnsnRsn`。
- **“请求暂停”与“内部暂停”的分野**：本项只生成对外请求，
  导出本身不暂停任何授权——授权在账本内仍保持 active，直至
  操作员另行调用 `SuspendMandate`；银行确认与否由 pain.012 回执
  确认。顺序是先导出请求、银行确认、再内部暂停（恢复则由
  LG-431 `ResumeMandate` 管）。
- 与 pain.011 的分野：**active-only 门**——暂停请求针对活授权，
  已 suspended 者再请求暂停是空话，故 suspended/已取消均拒绝
  （`ErrMandateNotActive`），已过期拒绝（`ErrMandateExpired`）；
  而 pain.011 允许 suspended 授权撤销。**IBAN 非必需**——与
  pain.011 同，请求只标识授权本身，缺 IBAN 的授权仍可暂停。
- 只读导出：不 bump 版本、不落账、不改 mandate 行；仅记一条
  `pain018_exported` 审计事件（msg_id/mandate_id/creditor_scheme_id/
  reason_code）。
- `GrpHdr MsgId` 确定性：`pain018-<mandate>-<scheme>`，同一暂停
  请求重导出除 `CreDtTm` 外字节相同。`400` 缺参数/缺 scheme/缺
  reason；`404` 未知授权；`422` 已暂停/已取消/已过期。计数器
  `ledger_pain018_exports_total`。
- **入站方向（LG-436）**：`POST /exports/pain018/apply` 消费对方债权人发来的
  pain.018.001.03（`MndtSspnsnReq`）：按 `OrgnlMndt/MndtId` 找到授权后经
  `SuspendMandate` 执行暂停——出站是“我方请求暂停”，入站是“执行对方的
  暂停请求”；仅 active 授权可暂停，已暂停授权同 MsgId 重放幂等
  no-op（不重复记审计事件），新 MsgId 再请求则走 `SuspendMandate` 门控
  拒绝（`ErrMandateNotActive`）。原因原文（`SspnsnRsn/Rsn/Prtry`）
  必填、verbatim 记入 `pain018_suspension_applied` 审计事件；`CdtrSchmeId`
  只记审计 details、不与存储值校验（账本不存 scheme ID，无值可对）。
  银行对本次暂停的确认仍由 pain.012 回执承载（见下节 LG-405）。计数器
  `ledger_pain018_applies_total`。

### pain.012 授权接受报告回盘解析与应用（LG-405）

`POST /exports/pain012/apply` 消费银行发回的 ISO 20022
pain.012.001.03（`MndtAccptncRpt`）：银行对 pain.009/010/011
请求的接受或拒绝回执。每条授权一条 verdict——`Accptd` 真为
accepted、假为 rejected，银行原因码与原文（`RjctRsn/Cd` 或
`Prtry` + `AddtlRjctRsnInf`）verbatim 记入回执与审计事件，不
解释、不翻译、不编造原因码允许值表。

- 版本核对：pain.012.001.02 并非注册版本——精确短语检索无此
  文档；注册表只有 V01（2009 年，`MandateAcceptanceReportV01`）
  与 V03（2013 年 Payments Mandates MDR，
  `MandateAcceptanceReportV03`；Nordea MIG pain.012.001.03），
  故本解析取 .001.03。报文形：`GrpHdr`（MsgId）+
  `UndrlygAccptncDtls` [1..n]，每条载 `OrgnlMsgInf`
  （MsgId/MsgNmId）、`AccptncRslt`（`Accptd` [1..1]、
  `RjctRsn` [0..1]、`AddtlRjctRsnInf` [0..n]）与 `OrgnlMndt`
  （`OrgnlMndtId` [1..1]，或完整授权臂 `OrgnlMndt/MndtId`）。
- **“请求与回执”的分野**：本项只消费银行回执，不生成请求、
  不改授权。`OrgnlMsgNmId` 只接受 pain.009.001.02 /
  pain.010.001.02 / pain.011.001.03 三者，且 `OrgnlMsgId`
  前缀须与之对应（pain009-/pain010-/pain011-），前缀与报文
  名不匹配、未知授权与空 verdict 一律 fail-closed。
- 应用：先整批校验再应用；同一报告 MsgId 重放幂等 no-op，
  返回原回执（`replayed: true`），不重复记审计事件。每条
  verdict 记入 `mandateAcceptances`（mandate ID → 最近一次
  回盘：report MsgId、原报文名、verdict、原因、actor、时间），
  并追加 hash-chained 审计事件 `pain012_mandate_accepted` /
  `pain012_mandate_rejected`（msg_id/mandate_id/orgnl_msg_nm_id/
  verdict/reason_code）。
- **回执不改状态机**：RJCT 不自动取消/暂停授权，授权在账本
  内保持原状态，直至操作员另行调用 `CancelMandate` 决策；
  pain.012 无 PDNG 语义，verdict 只有 accepted/rejected 二值。
- `400` 报文不可解析/原报文名不在允许表/前缀不匹配；`404`
  未知授权；`422` verdict 非法（缺 `Accptd`）。计数器
  `ledger_pain012_applies_total`。


### pain.013 债权人付款激活请求导出（LG-407）

`GET /exports/pain013?rfp_id=<id>` 把一条已发出的 Request
for Payment（RfP，LG-171）渲染成银行可收的 ISO 20022
pain.013.001.07（`CdtrPmtActvtnReq`）——FedNow/RTP 的收款
请求报文。债权人（merchant）请债务人（customer）付款，债务
人逐笔接受或拒绝；本项只生成请求，不移动资金。

- 版本核对：注册表有 pain.013.001.05 与 .001.07；.07 为
  FedNow/RTP 版（`CreditorPaymentActivationRequestV07`），
  三源一致：moov-io rtp20022 `gen/pain_013_001_07` 绑定、IBM
  TCH pain.013.001.05/.001.07 mapper 文档、TCH RTP Customer
  Display Requirements（pain.013.001.07 即 Request for
  Payment）。故本导出取 .001.07。
- 结构核对（以 moov-io .07 绑定为准，另以全 XSD 的 .05 绑定
  交叉核对）：`GrpHdr`（MsgId/CreDtTm/NbOfTxs/InitgPty）+
  `PmtInf`（PaymentInstruction31：PmtInfId、PmtMtd TRF、
  ReqdExctnDt、XpryDt、Dbtr、DbtrAcct、DbtrAgt、CdtTrfTx，皆
  [1..1]）+ `CdtTrfTx`（CreditTransferTransaction35：PmtId、
  Amt、ChrgBr SLEV、CdtrAgt、Cdtr、CdtrAcct，皆 [1..1]）。
  注意嵌套关系——**Cdtr/CdtrAcct 与 Amt 不在 PmtInf 直属，
  而在 CdtTrfTx 内**（Amt 作 `Amt/InstdAmt` 携 Ccy 属性）；
  XpryDt 与 Dbtr/DbtrAcct 才是 PmtInf 直属；ReqdExctnDt 与
  XpryDt 皆为 DateAndDateTime2Choice（取 `<Dt>`/`<DtTm>` 子
  元素，非裸日期）。EndToEndId 在 `CdtTrfTx/PmtId` 内，取 RfP
  ID。
- 两处有意的省略，皆已在 ledger/pain013.go 头部写明原因：
  其一，CdtTrfTx 内不写 PmtTpInf——账本不持有任何 scheme
  service level / local instrument / category purpose，编造
  一枚（如 SDVA）等于伪造 scheme 数据，全 XSD 的 .05 绑定
  亦将其标为 [0..1]；其二，账户与代理取 base-XSD 形
  `<Id><IBAN>` 与 `<FinInstnId><BIC>`（moov 的 RTP profile
  把二者剪裁为仅 Othr / 仅 ClrSysMmbId，账本沿 pain008/009
  前例取 base 形）。银行侧 profile 如需 PmtTpInf，留待后轮
  补。
- 字段映射：MsgId 确定性 `pain013-<rfp id>`；EndToEndId =
  RfP ID；Cdtr/Dbtr 取 RfP 的 Creditor/Debtor 账户名，
  CdtrAcct/DbtrAcct 取其注册 IBAN，CdtrAgt/DbtrAgt 取其注册
  BIC；Amt/Currency 取 AmountCents/Currency；
  ReqdExctnDt 取 RfP 创建日的 `<Dt>`（取创建日而非墙钟，
  使重导出除 CreDtTm 外字节相同）；XpryDt 取 ExpiresAt
  全量时间戳 `<DtTm>`。
- 状态门只认 issued：paid/rejected 拒（`ErrRfPNotIssued`），
  已过期拒（`ErrRfPExpired`，含懒过期与已扫过期）；两方
  缺 IBAN 拒（`ErrMissingAccountIBAN`），缺 BIC 拒（新哨兵
  `ErrMissingPain013AgentBIC`）——V07 的 DbtrAgt/CdtrAgt
  皆 [1..1]，无 BIC 的代理块无法诚实渲染，宁缺勿造。
- **“请求”与“回应”的分野**：本项只生成请求，付款方回应
  由 pain.014 承载（LG-416，见下条）；导出 ≠ 接受，RfP 导出后仍为
  issued，接受仍走 `AcceptRfP`。
- 入站 `POST /exports/pain014/apply`（LG-416）：债务人发来的
  pain.014.001.07（`CdtrPmtActvtnReqStsRpt`）是出站请求的镜像——
  `OrgnlEndToEndId` 关联已登记 RfP（即 pain.013 的 EndToEndId），
  `TxSts` 为 verdict：`ACCP` 走 `AcceptRfP` 发款（issued→paid，
  全 Post gate）、`RJCT` 走 `RejectRfP`（issued→rejected）；其余
  TxSts（PDNG/ACSP 等）与非 pain.013.001.07 的 `OrgnlMsgNmId`
  皆为解析拒（`400`）。`OrgnlTxRef/Amt` 与 `PmtCondSts/AccptdAmt`
  若声明，金额/币种须与原请求一致，否则 `422`（LG-163 金额门）；
  未知 EndToEndId `404`；已付/已拒/已过期 `422`。同一 `MsgId`
  重放为 `200` no-op（不二次记账、不重复审计）；`MsgId` 复用于
  不同回应 `422`。审计事件为入站 op `pain014_response_applied`
  （msg_id/rfp_id/response/transfer_id），与 `rfp_accepted` /
  `rfp_paid` / `rfp_rejected` 区分。计数器
  `ledger_pain014_applies_total`。
- 出站 `GET /exports/pain014`（LG-429）：本账本作为债务人侧
  发出回应——上条的出站镜像。`TxSts` 取自 RfP 状态：
  paid→`ACCP`（`PmtCondSts/AccptdAmt` 为全额，无部分接受语
  义）、rejected→`RJCT`；issued 拒（尚无 verdict 可报）、
  expired 拒、未知 RfP `404`。`OrgnlMsgId` 取
  `pain013-<rfp id>`、`OrgnlMsgNmId` 取常量
  `pain.013.001.07`、`OrgnlPmtInfId` 取同一 MsgId、
  `OrgnlEndToEndId` 取 RfP ID；`GrpHdr MsgId` 确定性
  `pain014-<rfp id>`；`OrgnlTxRef/Amt` 取原请求金额与币种。
  `reason_code` 查询参数仅 RJCT 时渲染为
  `StsRsnInf/Rsn/Cd`（原文 verbatim，不解释不翻译、不编造
  原因码表；空则不渲染该块），ACCP 时忽略不渲染。渲染复用
  入站 wire struct 做 Marshal，往返 `ParsePain014` 一致。
  只读导出：不改 RfP 状态、不 bump 版本；导出 ≠ 接受/拒
  绝，状态仍由 `AcceptRfP`/`RejectRfP` 决定——顺序是先本
  地接受/拒绝、再导出 verdict 告诉债权人。审计事件为出站
  op `pain014_exported`（msg_id/rfp_id/tx_sts，RJCT 有原因
  时加 reason_code）。计数器
  `ledger_pain014_exports_total`。
- 入站 `POST /exports/pain013/apply`（LG-427）：对端债权人发来
  的 pain.013.001.07 是出站请求的镜像——本账本以债务人银行侧
  登记对方的请求：`EndToEndId` 为 RfP ID（自然键，无空白），
  `CdtrAcct`/`DbtrAcct` 的 IBAN 须各指一个已注册 IBAN 的账户
  （未知账户 `404` 进 repair queue，绝不自动开户），金额/币种
  取 `Amt/InstdAmt`，`XpryDt` 为到期日；注册复用 `CreateRfP`，
  全部字段门皆适用（同方拒、非正金额拒、到期不在未来拒，皆
  `400` 进 repair queue）；同一 `MsgId` 重放为 `200` no-op
  （不二次登记、不重复审计），`MsgId` 复用于不同请求 `422`。
  登记 ≠ 接受：只登记 RfP（仍为 issued），不移动资金，接受仍
  走 `AcceptRfP`，过期仍走 `ExpireRfPs`。审计事件为入站 op
  `pain013_request_received`（msg_id/rfp_id/creditor/debtor/
  amount_cents/currency/expires_at）。计数器
  `ledger_pain013_applies_total`。
- 只读导出：不 bump 版本、不落账、不改 RfP 行；仅记一条
  `pain013_exported` 审计事件（msg_id/rfp_id）。`400` 缺
  rfp_id；`404` 未知 RfP；`422` 已付/已拒/已过期/缺 IBAN/
  缺 BIC。计数器 `ledger_pain013_exports_total`。

### CSV 批量付款文件导入（LG-208）

企业批量付款的文件通道：`ImportPaymentCSV` 解析一笔付款文件的 CSV
（列：`payer,payee,amount,currency,purpose,execution_date`，可选
`payer_iban,payee_iban,payer_bic,payee_bic`），逐行校验后把通过的行
组成待复核 batch，操作员以 `ApproveCSVBatch` 批准后经 LG-160
`PostBatchTransfer` 原子过账。

- 逐行隔离：坏行进 repair queue（LG-177，操作员可见、Maker 为空、
  永不自行重提），其余行照常入批——一个坏行不堵整批文件。
- 校验复用 pain.001：IBAN 走 ISO 13616 mod-97（`validIBAN`）、BIC 走
  ISO 9362（`validBIC`），不另写第二套规则；金额为十进制字符串转
  整型 cents（无浮点，最多两位小数，超位即坏行）；币种须为 3 位
  大写字母；执行日须为真实 `YYYY-MM-DD` 日期；用途（purpose）即
  过账时的 transfer memo（≤255 字符）。
- 导入本身不落账：不 bump 版本、不写 journal；批准时才按行执行日
  作为 transfer 日期、用途作为 memo、批次号作为外部引用过账；批准
  时全部 LG-160 校验（denylist、冻结、透支、限额）仍然生效，批准
  失败整批不落账、批次保持待复核，可修因后重批。
- 文件幂等：同一文件字节的 SHA-256 重导入返回原报告（`Duplicate`），
  不重复入批、不重复进 repair queue；批次批准同样幂等（批次号即
  `PostBatchTransfer` 幂等键），重批返回原收据。
- 单批读回：`GET /csv-batches/{batch_id}`（LG-622，只读）按
  `batch_id` 精确匹配返回 `{"csv_batch": {...}}` 信封——批准前可逐行
  复核暂存行（文件行序、金额 cents、IBAN/BIC），批准后可核对
  `receipt` 与 `approved_at`；未知 id `404`、空白 id `400`。坏行不在
  批次内、不随单查返回，坏行经 `GET /repairs/{id}`（LG-602）查其
  repair 记录。导入与批准仍走 Go API，不经 HTTP。
- 与 LG-160 正交（LG-160 是程序化批量 API，本项是文件通道）；与 OFX
  导入正交（OFX 是银行对账单格式，本项是企业付款文件）。大额行若
  命中付款方复核阈值，仍按 LG-42 挂 pending-review，再走 LG-149 批
  量复核——CSV 批次批准不豁免逐笔复核。

### SWIFT gpi UETR 跨境追踪（`GET /gpi/track/{uetr}`）

每笔 payout 指令都是跨境支付发起：`POST /payouts` 起草时自动分配
UETR（Unique End-to-end Transaction Reference，RFC 4122 UUID v4，
`crypto/rand` 生成），并打开一条 gpi 跟踪记录，状态 `tracked`。
记录镜像该笔跨境支付在代理行链路中的旅程：

| 状态 | 含义 |
|---|---|
| `tracked` | 已跟踪（初始） |
| `ACSP` | AcceptedSettlementInProcess（银行已受理） |
| `ACSC` | AcceptedSettlementCompleted（已结算） |
| `ACCP` | AcceptedCustomerProfile（已入账受益人，终态） |
| `RJCT` | Rejected（拒绝，终态，需原因码） |

语义：
- 状态机只向前：允许跳步（如 `tracked`→`ACSC`），永不回退；
  同状态推进是幂等 no-op；`ACCP`/`RJCT` 为终态。
- `RJCT` 必须带原因码（fail-closed），原因码原文进审计——拒绝必须说明原因。
- 两条推进路径：操作员经 `POST /gpi/track/{uetr}/advance`（`{"status","reason_code?"}`，
  `x-ledger-actor` 记身份）；银行经 pain.002 回盘自动推进——`POST /gpi/link`
  把 transfer（其 EndToEndId）关联到 UETR 后，`POST /exports/pain002/apply`
  的每笔 verdict 自动镜像到 gpi 状态（`ACSC`→`ACSC`、`ACCP`→`ACCP`、
  `RJCT`→`RJCT` 带银行原因码；`PDNG` 不动）。EndToEndId 仍是 pain.001
  的幂等键；gpi 只做镜像，且迟到的回盘永不把已 `ACCP` 的记录往回拨。
- 一笔 transfer 只关联一个 UETR（冲突 409）；关联是操作员 attestation，
  进哈希链审计（`gpi_linked` / `gpi_status`）。
- 跟踪记录与 payout 指令一样是内存态（in-memory）：持久记录是哈希链
  `gpi_status` 审计事件。计数器 `ledger_gpi_tracked_total` /
  `ledger_gpi_settled_total` / `ledger_gpi_rejected_total` 进 `/metrics`。
- 盘点面 `GET /gpi/tracks`（LG-559）按 UETR 序列出全部跟踪记录，
  信封 `{"gpi_tracks": [...]}`（空表 `[]`）；`?status=`（五态精确匹配，
  `tracked` 小写、银行码大写，非法值 400）与 `?payout_id=`（未知 payout
  空表非 404）可过滤、双参交集，只读无审计无指标。

```bash
# 起草 payout 即得 UETR
curl -s -X POST localhost:8080/payouts \
  -d '{"id":"po-x","payee_account":"saver","amount_cents":250000,"destination":"FPS:6222000012345678","maker":"alice"}' | jq .uetr
# "9f2c8e1a-3b4d-4f5a-8c6d-7e8f9a0b1c2d"

# 查询跟踪记录（含完整 transition history）
curl -s localhost:8080/gpi/track/9f2c8e1a-3b4d-4f5a-8c6d-7e8f9a0b1c2d | jq '{status, history}'

# 操作员推进（银行已受理）
curl -s -X POST localhost:8080/gpi/track/<uetr>/advance \
  -H 'x-ledger-actor: night-ops' -d '{"status":"ACSP"}' | jq .status
# "ACSP"

# 关联 transfer，后续 pain.002 回盘自动推进 gpi
curl -s -X POST localhost:8080/gpi/link \
  -H 'x-ledger-actor: night-ops' -d '{"uetr":"<uetr>","transfer_id":"st1"}' | jq .transfer_id
# "st1"
```

Go: `ledger.AdvanceGPI` / `ledger.LinkGPITransfer` / `ledger.GetGPITrack` /
`ledger.GPITracks` / `ledger.ListGPITracksByStatus` /
`ledger.ListGPITracksByPayout` / `ledger.GPICounts`。

### `POST /sla/check` — 结算 SLA 达成监控（LG-185）

gpi 回答"钱在哪"，SLA 回答"钱迟到了吗"：与 LG-165 的 gpi 状态追踪正交，
本项是 SLA 合规监控层。per-rail 结算 SLA 可配（`ledger.SetSLAConfig`）：

| rail | 默认 SLA | 含义 |
|---|---|---|
| `fednow` | 20s | FedNow 即时结算承诺 |
| `rtp` | 20s | RTP 即时结算 |
| `sepa` | 24h | SEPA 当日 |
| `swift` | 48h | 非 gpi 跨境汇款 |
| `gpi` | 24h | SWIFT gpi 按 UETR 预期（同日 value） |
| `ach` | 48h | ACH 批量（次日结算，LG-187 路由扩展 rail 词汇表） |

- `POST /payouts` / `POST /transfers` 接受可选 `rail`（rail 词汇表外 fail-closed）；
  payout 提交（`POST /payouts/{id}/submit`）即按 rail 打开 SLA watch（`OpenedAt` +
  该 rail SLA = `Deadline`）；未声明 rail 的 payout 默认走 `gpi` rail（每笔
  payout 都是带 UETR 的跨境发起，LG-165）；未声明 rail 的 transfer 不开 watch。
- gpi 状态机推进时同步更新 SLA 时钟：每次 transition 刷新 watch 的
  `last_progress_at`（但 deadline 不动——SLA 是 deadline，进展不重谈判），
  `ACCP` 按 settled 关闭、`RJCT` 按 rejected 关闭；`POST /payouts/{id}/settle` /
  `fail` 同样关闭 watch。
- `POST /sla/check` 评估所有 open watch：超过 deadline 未结算的触发一次
  `sla_breached` 哈希链审计事件（`{id,kind,rail,opened_at,deadline,overdue}`），
  并 bump `ledger_sla_breaches_total{rail}` 计数器；每个 watch 最多 breach 一次，
  breach 标记 sticky（事后结算也不抹掉——breach 发生过就是发生过）。
- 生产可用后台 sweeper：`LEDGER_SLA_SWEEP_INTERVAL`（如 `30s`，未设置=禁用），
  每 tick 对默认租户跑一次 `CheckSLAClocks(time.Now().UTC())`。评估间隔可
  在运行时原地修订、无需重启：`SLASweeper.SetInterval(d)`（及带操作员归属
  的 `SetIntervalCtx`）只移动评估 cadence——同一 goroutine 继续 tick、
  watch 与计数器不动，新间隔自下一个 tick 起生效（已在途的评估跑完）。
  非正间隔以 `ErrInvalidSlaSweepInterval` 拒绝、live 值不动；与 live 值
  相同的修订是无审计的 no-op；每次真实修订记一条
  `sla_sweep_interval_retuned` 审计事件（previous/current 毫秒整数）。
  间隔只决定评估频率——各 watch 的 `Deadline` 仍决定何时 breach，rail
  的 SLA 时长仍由 `SetSLAConfig` 管；修订不随快照持久化，重启恢复 env 值。
- watch 是内存态（与 payout/gpi 同惯例）；持久记录是 `sla_breached` 审计事件。
- `GET /sla/watches`（LG-561）按 ID 列出全部 watch（信封
  `{"sla_watches": [...]}`，空表 `[]`），运营盘点哪些付款还 open 在 SLA 时钟内、
  哪些已 breached，不必等审计事件被动发现；`?kind=payout|transfer`、
  `?rail=fednow|rtp|sepa|swift|gpi|ach`（大小写归一，同写路径）、
  `?state=open|closed`（派生态：`closed_at` 零值=open）、`?breached=true|false`
  四过滤可组合交集，非法值 400 明示枚举；只读，不评估时钟（breach 触发仍归
  `POST /sla/check` / sweeper）。`GET /sla/watches/{id}`（LG-631）按付款 ID
  单查一只 watch（信封 `{"sla_watch": {...}}`，与列表行同形、不派生 state），
  运营拿 payout/transfer ID 即可确认是否已 breach、deadline 与关闭原因；
  未知 ID 404、空白 400；同样纯读，绝不评估时钟、不触发 breach。

```bash
# 起草一条 fednow rail 的 payout 并提交
curl -s -X POST localhost:8080/payouts \
  -d '{"id":"po-sla","payee_account":"saver","amount_cents":250000,"destination":"FPS:6222000012345678","maker":"alice","rail":"fednow"}'
curl -s -X POST localhost:8080/payouts/po-sla/approve -d '{"approver":"bob"}'
curl -s -X POST localhost:8080/payouts/po-sla/submit
# 评估 SLA 时钟（20s 内无 breach，返回空列表）
curl -s -X POST localhost:8080/sla/check | jq .breached
# []
```

Go: `ledger.SetSLAConfig` / `ledger.SLADuration` / `ledger.CheckSLAClocks` /
`ledger.SLAWatch` / `ledger.SLAWatches` / `ledger.ListSLAWatchesByKind` /
`ledger.ListSLAWatchesByRail` / `ledger.ListSLAWatchesByState` /
`ledger.ListSLAWatchesByBreached` (LG-561) / `ledger.SLABreachCounts` /
`ledger.StartSLASweeper` / `ledger.SLASweeper.SetInterval` (LG-322, runtime
retune of the sweeper interval, no restart)。

### `GET /exports/pain008` — ISO 20022 pain.008 直接扣款指令导出

`pain.001` 的反向：`pain.001` 是付款人主动贷记（credit transfer），
`pain.008.001.02`（`CstmrDrctDbtInitn`）是债权人发起的直接扣款——
merchant 凭 debtor 的授权（mandate）从 debtor 银行扣款。`ExportPain008`
把一条 mandate（代扣协议，LG-125）下已记账的扣款渲染成发给银行的
pain.008 指令文件；与 pain.001 正交（借记 vs 贷记）。pain.002 回答
pain.001 与 pain.008（LG-406），不回答 pacs.010：`OrgnlMsgNmId` 既非
`pain.001.001.03` 又非 `pain.008.001.02` 的回盘会被拒绝，命名
pacs.010 `MsgId` 的回盘亦然。

SeqTp（sequence type）按 mandate 自身扣款历史自动判定——账本是
mandate 使用情况的 system of record：

| SeqTp | 含义 | 判定 |
|---|---|---|
| `FRST` | 首次扣款 | 该 mandate 下无历史扣款 |
| `RCUR` | 周期性扣款 | 有历史扣款，且还有后续窗口 |
| `FNAL` | 末次扣款 | 本笔落在 mandate 最后一个可扣款窗口 |
| `OOFF` | 一次性扣款 | mandate 整个有效期落在单个扣款窗口内（至多只能扣一次） |

语义（SEPA 分组规则：同一 creditor、同一 `ReqdColltnDt`、同一 SeqTp
为一组 `PmtInf`，每组携带自己的 SeqTp）：
- 每笔已记账扣款一条 `DrctDbtTxInf`；`EndToEndId` 即 journal entry ID，
  跨导出稳定，银行可据此去重。
- debtor = mandate payer（客户），creditor = mandate payee（商户）；
  账户标识为注册 IBAN（BIC 走 `DbtrAgt`/`CdtrAgt`）。
- `MndtId` = mandate ID；`DtOfSgntr` = mandate `ValidFrom` 日期（债务人
  授权日）；`ReqdColltnDt` = 扣款记账日。
- `CdtrSchmeId` 必填（SEPA 强制，账本不存 creditor identifier，无
  默认值可编——缺失 fail-closed）。
- fail-closed：未知/暂停/取消/过期的 mandate 拒绝导出；缺 creditor
  scheme、缺 debtor/creditor IBAN 拒绝整个导出（不伪造标识）。
- `MsgId` 确定性（同 mandate+scheme+窗口+内容重渲字节一致）；
  `CtrlSum` 溢出检查（`int64` 上溢则拒绝导出）。
- 只读：读锁、无 version bump、无链追加、无幂等键消耗；照例记一条
  `pain008_exported` 审计事件。计数器 `ledger_pain008_exports_total`。

```bash
curl -s 'localhost:8080/exports/pain008?mandate=m-sub&creditor_scheme_id=DE98ZZZ09999999999' -o collections.xml
# 200 pain.008.001.02: <CstmrDrctDbtInitn>/<PmtInf>/<SeqTp>FRST</SeqTp>/...
```

Go: `ledger.ExportPain008`。

#### `POST /exports/pain008/apply` — pain.002 回盘接纳 pain.008 指令 verdict

银行对 pain.008 直接扣款指令的裁决经 pain.002 回盘落盘
（LG-406）：回盘的 `OrgnlMsgNmId` 为 `pain.008.001.02`、
`OrgnlMsgId` 为指令 `MsgId`（`pain008-…`），每笔
`OrgnlEndToEndId` 即 journal entry ID，直接 join 指令登记。

- 逐笔 `ACSC`/`ACCP` → `accepted`，`RJCT` → `rejected`（银行原因码
  与原文 verbatim 进 `pain008_status` 审计事件），`PDNG` 跳过（扣款
  仍 `exported`，银行未裁决不发明状态）；全 `PDNG` 报告显式 no-op；
  同一报告重放幂等，无重复审计事件。
- 逐笔状态变迁追加 hash-chained 审计事件 `pain008_status`
  （details 含 `msg_id`/`entry_id`/`verdict`/`reason_code`）+ domain
  outbox 事件 `pain008_status_changed`。
- verdict 永不移动资金、永不改 journal entry、永不推进 payout 状态机
  （银行证据而已；`SettlePayout`/`FailPayout` 仍须操作员凭银行对账单确认）。
- 错误映射：报文不可解析 400、未知 `MsgId` 404、未知 entry ID 或非法
  变迁 422；pacs.010 前缀回盘仍拒。计数器
  `ledger_pain008_applies_total`。

```bash
curl -s -X POST localhost:8080/exports/pain008/apply --data-binary @status-report.xml
# 200 {"msg_id":"pain008-…","state":"accepted","txs":[{"entry_id":"d-1","state":"accepted"},…]}
```

Go: `ledger.ApplyPain002ToPain008`、`ledger.Pain008Instruction`。

#### `POST /exports/pain008/initiate` — pain.008 入站：接收客户发起的直接扣款文件并记账

出站是**我方渲染已记账扣款**（`GET /exports/pain008`），入站是**债权人银行侧接收客户发起文件并记账**（LG-428）：客户发来的 pain.008.001.02（`CstmrDrctDbtInitn`）经 `ParsePain008` 解析、`ApplyPain008` 逐笔应用，每笔经 `DebitWithMandate` 记账。只接**单 mandate 文件**（多 mandate 文件整批进 repair queue，不静默拆批）。

- `CdtrSchmeId` 必填非空（SEPA 强制，账本不存 scheme 注册表故只验非空、原文记审计）；`ReqdColltnDt` 须为当日 UTC 日（账本无未来日代扣排期口，未来日进 repair queue）；wire `SeqTp` 须在 `FRST`/`RCUR`/`FNAL`/`OOFF` 词表内，记账用 SeqTp 由 `pain008SeqTp` 按 mandate 扣款历史导出（账本是 system of record），wire 值与导出值不符者该笔进 repair（不静默改写）；wire `DbtrAcct`/`CdtrAcct` IBAN 须等于 mandate payer/payee 的已注册 IBAN，不符者该笔进 repair。
- 逐笔应用经 `DebitWithMandate`（`IdempotencyKey` 为 `pain008-<MsgId>-<EndToEndId>`，`CreatedAt` 为 `ReqdColltnDt` 当日 UTC，`Memo` 取 `RmtInf/Ustrd`），其全部 mandate 门适用（未知/非 active/过期/超额/币种不符/频率窗口），失败进 repair queue，不阻塞其余笔；成功登记 `Pain008Instruction`（以 wire `MsgId` 为键），使 LG-406 的 pain.002 回盘可回答本次入站文件（`OrgnlMsgId` 即 wire `MsgId`；回盘解析仍要求 `pain008-` 前缀，见 LG-406 家族分隔）。
- 同一 `MsgId` 重放幂等回原收据（不重复记账）；`MsgId` 复用于不同条款、或已命名一条导出指令时为冲突（422）。审计 `pain008_initiation_applied`（details 含 `msg_id`/`mandate_id`/`tx_count`/`ctrl_sum_cents`/`creditor_scheme_id`），失败笔另记 repair 项。
- 错误映射：报文不可解析 400（命名空间错、CtrlSum 不符等，具名文件进 repair queue）、多 mandate 文件或 `MsgId` 冲突 422、逐笔失败为 200 体内的逐笔错误 + `repair_id`。计数器 `ledger_pain008_initiates_total`。

```bash
curl -s -X POST localhost:8080/exports/pain008/initiate --data-binary @initiation.xml
# 200 {"msg_id":"pain008-…","duplicate":false,"results":[{"end_to_end_id":"e-1","mandate_id":"m-sub","amount_cents":1000,"currency":"USD","entry_id":"e-1"},…]}
```

Go: `ledger.ParsePain008`、`ledger.ApplyPain008`。`POST /exports/pain008/apply` 仍为 pain.002 回盘口，不受影响。

### `pain.009` — ISO 20022 pain.009 直接扣款授权发起导出

已登记的 mandate 可以用 ISO 20022 `pain.009.001.02`
（`MndtInitnReq`）发起：债权人把该 mandate 发给债务人银行，
使之成为银行认可的直接扣款授权——授权发起本身不移动资金、
不下达任何一笔扣款。

语义：
- 与 pain.008（LG-166）正交：pain.009 是**授权发起**
  （`MndtId` + `CdtrSchmeId` + `Dbtr`），pain.008 是**执行扣款**
  （`DrctDbtTxInf`、`SeqTp`、扣款日）；与 mandate_preauth
  （LG-192）正交：预授权是账本内部额度占用，从不上报文。
- `CdtrSchmeId` 必填（SEPA 强制，账本不存 creditor
  identifier，无默认值可编——缺失 fail-closed）；debtor/
  creditor 均需已登记 IBAN，debtor BIC 已登记则随 `DbtrAgt`。
- `FrDt` 为 mandate `ValidFrom` 日期（零值省略——自始有效），
  `ToDt` 为 `ValidUntil` 日期（创建时强制非零，故恒有值）；
  授权发起报文不带金额——每笔上限留在账本，不上报文。
- `MsgId` 确定性：`pain009-<mandate ID>-<scheme ID>`。
- fail-closed：未知/暂停/取消/过期的 mandate 拒绝导出；缺
  creditor scheme、缺 debtor/creditor IBAN 拒绝整个导出。
- 只读：读锁、无 version bump、无链追加、无幂等键消耗；照例记
  一条 `pain009_exported` 审计事件。

Go: `ledger.ExportPain009`。

HTTP: `GET /exports/pain009?mandate=…&creditor_scheme_id=…`。

入站方向是其镜像：`POST /exports/pain009/apply` 消费对方债权人发来的
pain.009.001.02（`MndtInitnReq`，见 `ledger.ApplyPain009`）——出站是我方
作为债权人发起授权，入站是本账本作为债务人银行登记对方发起的授权。
请求体为原始 XML；`MndtId` 为授权标识，`DbtrAcct`/`CdtrAcct` 的 IBAN
须各对应本账本内已登记 IBAN 的账户（未知账户 fail-closed 进 repair
queue，绝不自动开户），`ToDt` 必填（无结束日的授权创建时即拒）。
报文不带金额与频率：每笔上限与频率由债务人银行的操作员以本地政策在
查询参数里传入（`max_amount_cents`，必填、> 0；`frequency`，必填、
per-day/per-week/per-month），绝不从报文编造；报文也不带币种，登记
的授权记在账本默认币种下。登记复用 `CreateMandate`（`mandate_created`
审计与 `MandateCreated` outbox 不变），另记一条
`pain009_mandate_registered` 审计事件。同一 `MndtId` 相同条款重放为
幂等 no-op，条款不同则拒 `ErrMandateIDConflict`；只登记授权，不收款、
不扣款、不发 pain.008。报文畸形为 400、缺政策参数为 400、未知账户为
404、`MndtId` 条款冲突为 422；fail-closed 的拒绝进 repair queue，
错误体带 repair record ID。`GET /metrics` 计入站为
`ledger_pain009_applies_total`。

### `GET /exports/pacs002` — ISO 20022 pacs.002 银行间状态报告导出

gpi 跟踪的 FI-to-FI 视角：`pacs.002.001.03`（`FIToFIPaymentStatusReport`）
是银行间状态报告——与客户级的 pain.002（LG-162）正交：pain.002 回答
pain.001 与 pain.008 给客户看，pacs.002 报告底层 FI-to-FI 转账的结算状态给代理行链路。
`ExportPacs002` 把一条 gpi 跟踪记录（LG-165）渲染成 pacs.002 报文：

状态映射（gpi 镜像，不做新 verdict）：

| gpi 状态 | TxSts |
|---|---|
| `tracked`（初始，无银行 verdict） | `ACSP`（在链路中） |
| `ACSP` | `ACSP` |
| `ACSC` | `ACSC` |
| `ACCP` | `ACCP` |
| `RJCT` | `RJCT`，`StsRsnInf/Rsn/Prtry` 携带原因码原文 |

语义：
- `TxInfAndSts/OrgnlUETR` 携带原始 UETR——UETR 是整条 pacs 链的
  end-to-end key；`OrgnlEndToEndId` 为已关联的 transfer ID（未关联时为
  payout ID）；`OrgnlGrpInfAndSts` 把原指令建模为 `pacs.008.001.02`
 （payout 结算的 FI-to-FI 客户贷记转账）。
- `MsgId` 确定性：`<uetr>/<seq>`，seq = 已记录的 gpi 转移数——同状态
  重复导出 MsgId 不变，每次推进产生新 MsgId。
- 只读：读锁快照、无 version bump、无记账、无审计链追加——与
  `ExportCAMT053` / `GenerateStatement` 同契约；跟踪旅程的持久记录
  仍是哈希链 `gpi_status` 审计事件。
- 刻意**不**驱动 payout 指令：状态报告是事实陈述，不是操作员
  attestation（与 pain.002 回盘同理）。
- `400` 缺 `uetr`；`404` 未知 UETR。计数器
  `ledger_pacs002_exports_total`。

```bash
curl -s 'localhost:8080/exports/pacs002?uetr=9f2c8e1a-…' -o status.xml
# 200 pacs.002.001.03: <FIToFIPmtStsRpt>/.../<OrgnlUETR>9f2c8e1a-…</OrgnlUETR>/<TxSts>ACSP</TxSts>
```

Go: `ledger.ExportPacs002`。

### `POST /exports/pacs002/apply` — pacs.002 回盘推进 gpi 跟踪

代理行对 pacs.008 指令的裁决经 pacs.002 回盘落盘（LG-409）：回盘的
`OrgnlMsgNmId` 为 `pacs.008.001.02`、`OrgnlMsgId` 为该 payout 的
pacs.008 导出 `MsgId`（`<payout>/pacs008`），`TxInfAndSts/OrgnlUETR`
join gpi 跟踪记录，`TxSts` 推进其状态机。导出与回盘的分野：本项只
消费代理行回执，不生成报告、不驱动 payout。

- `ACSP`/`ACSC`/`ACCP` 各推进一级（`tracked → ACSP → ACSC → ACCP`，
  可跳级、不可倒退）；`RJCT` 须带原因码（`StsRsnInf/Rsn/Prtry` 原文
  进 `gpi_status` 审计事件），无原因拒；同一报告重放幂等，无重复审
  计事件；终态 `ACCP`/`RJCT` 后再收 verdict 拒。
- verdict 永不移动资金、永不改 payout 状态机（银行证据而已；
  `SettlePayout`/`FailPayout` 仍须操作员凭银行对账单确认）。
- 错误映射：报文不可解析 400、未知 UETR 404、外来 `MsgId` 400、
  非法 `TxSts`/非法变迁/`RJCT` 无原因 422。计数器
  `ledger_pacs002_applies_total`。

```bash
curl -s -X POST localhost:8080/exports/pacs002/apply --data-binary @status-report.xml
# 200 {"uetr":"…","payout_id":"po-1","status":"ACSC",…}
```

Go: `ledger.ParsePacs002`、`ledger.ApplyPacs002Report`。

### `GET /exports/pacs028` — ISO 20022 pacs.028 银行间状态请求导出

pacs.002 的反向：`pacs.028.001.03`（`FIToFIPaymentStatusRequest`）是
向代理行链路**问**一笔付款状态的请求，而不是陈述状态。
`ExportPacs028` 把一条 gpi 跟踪记录（LG-165）渲染成 pacs.028 报文：

语义：
- `GrpHdr`：`MsgId` 确定性 `<uetr>/sts-req`，`CreDtTm` 为被跟踪付款的
  创建时间戳，`Reqstr/Id` 携带请求方标识原文。
- `OrgnlGrpInfAndSts`：原指令建模为 `pacs.008.001.02`（pacs.002 同惯例），
  `OrgnlUETR` 携带原始 UETR——请求只针对一笔付款，UETR 在组级命名该
  付款；`Reqstr/Id` 重复请求方标识以便回盘路由。
- 确定性 + 只读：全部字段来自跟踪记录快照与请求方参数，同输入导出
  字节相同（重试不产生第二个可区分请求）；无 version bump、无记账、
  无审计链追加。
- 闭环拒绝：未知 UETR 不伪造请求（`404`，`ErrPacs028UnknownUETR`）；
  空请求方拒绝（`400`），不默认补一个身份。
- `400` 缺 `uetr` 或 `requester`；`404` 未知 UETR。计数器
  `ledger_pacs028_exports_total`。

```bash
curl -s 'localhost:8080/exports/pacs028?uetr=9f2c8e1a-…&requester=ledger-ops' -o status-request.xml
# 200 pacs.028.001.03: <FIToFIPmtStsReq>/.../<OrgnlUETR>9f2c8e1a-…</OrgnlUETR>/.../<Id>ledger-ops</Id>
```

Go: `ledger.ExportPacs028`。

### `POST /exports/pacs028/answer` — ISO 20022 pacs.028 银行间状态请求答复

问与答的分野：`GET /exports/pacs028` 是**我方**向代理行链路提问
（出站请求），`POST /exports/pacs028/answer` 是**消费对方银行
的提问**并以 pacs.002 作答（入站答复）。对方银行发来
`pacs.028.001.03`（`FIToFIPmtStsReq`），`ParsePacs028` 解析、
`AnswerPacs028` 按 `OrgnlUETR` 定位 gpi 跟踪记录、再以
`ExportPacs002` 把该记录当前状态渲染为 `pacs.002.001.03`
（`FIToFIPmtStsRpt`）原样返回。

语义：
- `OrgnlMsgNmId` 只接受 `pacs.008.001.02`（与 pacs.002 回盘同门），
  `OrgnlMsgId` 须为该 UETR 跟踪记录的 payout ID（按我方导出约定，
  不编造）；请求方 `Reqstr/Id` 非空，无 identified 请求方即无人可答。
- 答复即“读 track、渲染 pacs.002”：不推进 gpi、不记账、不追加审计
  事件、不 bump 版本（答复行为本身不是 operator attestation）。
- 同一请求重复答复的 `MsgId`（`<uetr>/<seq>`，seq 为已记变迁数）
  与 `TxSts` 均来自 track 快照；只有 pacs.002 报文的 `CreDtTm`
  是 wall-clock 时间戳。
- 错误映射：报文不可解析/外来 `MsgId`/空请求方/错误
  `OrgnlMsgNmId` 400、未知 UETR 404。计数器
  `ledger_pacs028_answers_total`。

```bash
curl -s -X POST localhost:8080/exports/pacs028/answer --data-binary @status-request.xml
# 200 pacs.002.001.03: <FIToFIPmtStsRpt>/.../<OrgnlUETR>9f2c8e1a-…</OrgnlUETR>/.../<TxSts>ACSC</TxSts>
```

Go: `ledger.ParsePacs028`、`ledger.AnswerPacs028`。

### camt.056 支付撤销 + camt.029 决议（`POST /cancellations`）

已发出但未结算的 payout 可用 ISO 20022 `camt.056.001.02`
（`FIToFICancellationRequest`）向银行发起撤销：`POST /cancellations`
`{"uetr","reason_code"}` 按 UETR 定位原指令并附撤销原因码（CxRsn），
打开一条撤销记录（状态 `requested`）；`GET /exports/camt056?uetr=`
渲染出真正发给银行的 camt.056 报文。对手方以 `camt.029.001.03`
（`FIToFICancellationStatusReport`）决议：`POST /exports/camt029/apply`
送入对手方回盘。

撤销状态机：

| 状态 | 含义 |
|---|---|
| `requested` | 已请求，待对手方决议 |
| `confirmed` | 对手方接受（camt.029 `ACCR`）：payout 标记 `cancelled` |
| `rejected` | 对手方拒绝（camt.029 `RJCR`）：payout 保持 `submitted`，原因码进审计 |

语义：
- fail-closed：未知 UETR、已结算（gpi `ACCP`）/终态（`RJCT`）的跟踪、
  已撤销的 payout、未发出（draft/approved，用 `CancelPayout`）或已失败
  的 payout、无原因码的请求一律拒绝；已结算资金的撤销请走冲正
  （reversal）——camt.056 只召回在途指令。
- 幂等：`requested` 状态下重复请求返回原记录（200）；确认后重请求
  409；拒绝后可发起新一轮（新 seq、新 `MsgId`）。
- `confirmed` 时 payout `submitted`→`cancelled`，记 `payout_cancelled`
  审计事件 + outbox 事件（`CancelPayout` 惯例）——钱从未离账，不记
  冲销分录；gpi 跟踪**不**动（撤销不是银行的结算 verdict）。
- camt.029 解析 fail-loud：XML 非法、无 `RslvdCxl`、空 `OrgnlUETR`、
  `CxlSts` 非 `ACCR`/`RJCR` → 400；决议重放幂等（同决议 no-op），
  冲突决议 422；无 open 请求的决议 404（有请求才有决议）。
- 记录为内存态（payout/gpi 惯例）：持久记录是哈希链
  `cancellation_requested` / `cancellation_resolved` 审计事件。
- 入站 `POST /exports/camt056/apply`（LG-414）：对手方发来的
  camt.056.001.08 撤销请求是出站的镜像——同一条 open 撤销记录，
  `RequestedBy` 记对手方（`Assgnmt/Assgnr`），与我方主动请求的
  operator 身份区分；`200` 回记录。解析拒（非 `.001.08`、缺 UETR、
  空原因码）`400`；未知 UETR `404`；已结算/终态/已撤销/未发出
  `422`；同一 MsgId 重放为 `200` no-op；其后对手方 camt.029 决议
  沿既有路径解决。审计事件为入站 op `camt056_request_applied`，
  与出站 `cancellation_requested` 区分。
- 入站 `POST /exports/camt026/apply`（LG-417）：对手方发来的
  camt.026.001.07（`UblToApply`）“无法执行/无法核对”报告是调查
  家族的终端状态——`Undrlyg`（`Initn`/`IntrBk`/`StmtNtry` 三臂择
  一）以 UETR 或 EndToEndId 关联原指令（payout/transfer/RfP，
  两引用须一致），`Justfn`（`AnyInf`/`MssngOrIncrrctInf`/
  `PssblDplctInstr` 三臂择一）说明无法执行的原因，原因码
  （首个 `MssngInf`/`IncrrctInf` `Cd`）原文进审计与结果。只记
  状态、不动资金：无分录、不碰冻结/透支/限额/期间门、不改原指令
  金额与终态；已终态（已撤销/已结算/gpi 已 `ACCP`/`RJCT`、已入
  账 transfer、已付/已拒/已过期 RfP）的指令记审计后 no-op
  （`terminal: true`），永不复活。解析拒（非 `.001.07`、无
  `Undrlyg` 臂、无引用、无 `Justfn`）`400`；未知引用或两引用
  不一致 `404`（拒绝本身记 `camt026_unable_to_apply_rejected`
  审计、不写状态、不阻塞后来的有效报告）；同一 `MsgId` 重放为
  `200` no-op（`duplicate: true`），复用于不同报告 `422`。
  审计事件为入站 op `camt026_unable_to_apply`。计数器
  `ledger_camt026_applies_total`。
- 出站 `POST /exports/camt026`（LG-461）：我方发出的
  camt.026.001.07（`UblToApply`）“无法执行/无法核对”报告是入站
  的镜像——同一条原指令（`Undrlyg` 以 UETR 或 EndToEndId 关联
  payout/transfer/RfP，UETR 优先解析），`Justfn` 三臂择一说明无
  法执行的原因（`MssngOrIncrrctInf` 渲染为一条 `MssngInf`，
  原因码原文进审计与结果）；`MsgId` 由指令与原因确定性派生
  （`CAMT026-` + SHA-256 前 10 位小写 hex），同一指令同一原因
  重复导出字节相同。只渲染、不记账：无分录、不改原指令状态、
  不推进 gpi；无状态门（已终态指令亦可报告）。`Assgnr` 缺省取
  指令账户已登记 IBAN 的 BIC、否则账户 ID，`Assgne` 缺省取
  payout 的 `Destination`/transfer 的贷方账户/RfP 的债务人
  账户——均为信封字段，不参与 `MsgId` 派生与 terms 比较。
  引用未知 `404`；字段非法（无引用、无 `justification`、
  `missing-or-incorrect` 无原因码、其余两臂带原因码/附加信息）
  `400`；同一 `MsgId` 复用于不同 terms `422`；同一 `MsgId` 重放
  为 `200`（`duplicate: true`，返回首次渲染的字节）。审计事件
  为出站 op `camt026_unable_to_apply_exported`（details 含
  `msg_id` / `uetr` / `end_to_end_id` / `justification`）。
  计数器 `ledger_camt026_exports_total`。问—答闭环：出站
  camt.026 报告我方无法执行，对方回 camt.029 或重新发起。
- `GET /cancellations`（LG-558）列出全部撤销记录（按 UETR 排序，
  每 UETR 一行最新尝试），信封 `{"cancellations": [...]}`（空为
  `[]`）；`?status=requested|confirmed|rejected` 按状态过滤，
  非法值 `400` 并明示枚举。Go：`ledger.ListPayoutCancellations` /
  `ledger.PayoutCancellationsByStatus`。
- 计数器 `ledger_camt056_exports_total` /
  `ledger_camt056_applies_total` /
  `ledger_camt029_applies_total` /
  `ledger_camt029_exports_total`（出站 camt.029 决议导出）。
- 出站 camt.029 决议导出：`GET /exports/camt029?cancellation=<uetr>`
  把已决议（`confirmed`/`rejected`）的撤销记录渲染为
  `camt.029.001.03`（`FIToFICancellationStatusReport`）报文
  （`ACCR`/`RJCR` + 决议理由），只读不落账——`ExportCAMT029Resolution`
  → `ParseCAMT029` → `ApplyCAMT029Report` 为精确往返（重放为幂等
  no-op）；未决议/未知 UETR 返回 404。

```bash
curl -s -X POST localhost:8080/cancellations \
  -H 'Content-Type: application/json' -H 'x-ledger-actor: night-ops' \
  -d '{"uetr":"9f2c8e1a-…","reason_code":"DUPL"}'
# 201 {"uetr":"9f2c8e1a-…","status":"requested","msg_id":"9f2c8e1a-…/cxl/1",...}
curl -s 'localhost:8080/exports/camt056?uetr=9f2c8e1a-…' -o cancel.xml

### camt.055 客户支付撤销请求（`GET /exports/camt055`）

camt.056 是行间（FI-to-FI）撤销，camt.055 是它的客户侧对应物：
同一条 open 撤销记录的另一种报文形态——发起方（客户）向自己的
银行请求撤销已发出的支付指令（`camt.055.001.01`
`CustomerPaymentCancellationRequest`），`GET /exports/camt055?uetr=`
渲染出真正发给银行的报文；对手方同样以 camt.029 决议
（`POST /exports/camt029/apply`）。`Assgnmt/Id` 与 `CxlId` 均为
确定性 `MsgId`（`<uetr>/cxl/<seq>`），`Assgnr` 为发起方标识
（payee 账户注册 BIC，无则内部账户 ID），`Assgne` 为 payout 的
`Destination`，`CreDtTm` 取请求的 `RequestedAt`；`Undrlyg/TxInf`
以 payout ID（`OrgnlGrpInf/OrgnlMsgId` 与 `OrgnlInstrId`，原指令
`pacs.008.001.02`）与 UETR 定位原指令，原因码进
`CxlRsnInf/Rsn/Prtry`。`Case` 与 `CtrlData` 省略（规范可选、账本
无此数据），`OrgnlEndToEndId` 省略（账本无独立 EndToEndId，不编造）。
只读：读锁快照、无版本 bump、不记账、不追加审计链；重复导出字节
相同。门与 camt.056 相同：仅 open（`requested`）撤销可导出，无
open 撤销 → 404。入站是相反方向：客户的撤销请求走
`POST /exports/camt055/apply`（LG-419），`ParseCAMT055` +
`ApplyCAMT055` 消费对方发来的 `CustomerPaymentCancellationRequest`
——出站是我方客户侧发起撤销、入站是消费客户的撤销请求。入站以
`OrgnlUETR`（`OrgnlInstrId` 备用，两引用须一致）经 gpi track
关联 payout，`OrgnlGrpInf` 须指向同一 payout，`CxlId` 为重放键、
原因码必填，复用 `RequestPayoutCancellation` 开同一条
`PayoutCancellation`（`requested`、`<uetr>/cxl/<seq>`、审计
`cancellation_requested`、已开撤销 no-op、已确认拒重复、已拒绝
可新开一期）；未知 UETR、已结算、终态、未发出 payout、空原因码
沿既有 fail-closed 闭集，拒进 repair queue（错误体带
`repair_id`）。只开撤销、不销账：资金动作仍走 camt.029 决议
（`POST /exports/camt029/apply`）或银行回盘。计数器
`ledger_camt055_exports_total`、`ledger_camt055_applies_total`。

Go: `ledger.ExportCAMT055`、`ledger.ParseCAMT055`、`ledger.ApplyCAMT055`。
curl -s -X POST localhost:8080/exports/camt055/apply \
  -H 'Content-Type: application/xml' -H 'x-ledger-actor: night-ops' \
  --data-binary @customer-camt055.xml
# 200 {"uetr":"9f2c8e1a-…","status":"requested","msg_id":"9f2c8e1a-…/cxl/1",...}
# 200 camt.056.001.02: <FIToFICxlReq>/.../<CxlId>9f2c8e1a-…/cxl/1</CxlId>/<OrgnlUETR>9f2c8e1a-…</OrgnlUETR>
curl -s -X POST localhost:8080/exports/camt029/apply \
  -H 'Content-Type: application/xml' --data-binary @bank-camt029.xml
# 200 {"uetr":"9f2c8e1a-…","status":"confirmed",...}  # payout -> cancelled
```
curl -s 'localhost:8080/exports/camt029?cancellation=9f2c8e1a-…' -o resolution.xml
# 200 camt.029.001.03: <FIToFICxlStsRpt>/.../<CxlSts><Cd>ACCR</Cd></CxlSts>/<OrgnlUETR>9f2c8e1a-…</OrgnlUETR>

Go: `ledger.RequestPayoutCancellation` /
`ledger.ExportCancellationRequest` / `ledger.ParseCAMT029` /
`ledger.ApplyCAMT029Report` / `ledger.ResolvePayoutCancellation` /
`ledger.ExportCAMT029Resolution`。

### `GET /exports/pacs004` — ISO 20022 pacs.004 跨境支付退汇导出

已结算的 payout 可以用 ISO 20022 `pacs.004.001.02`
（`PaymentReturn`）渲染银行间退汇报文：资金已离账，对手方（或
银行）把钱退回。`GET /exports/pacs004?uetr=&reason=` 按 UETR 定位
原支付，`OrgnlUETR` 关联原支付，`RtrdIntrBkSttlmAmt` 携带退回金额
（币种 + 金额），`RtrRsnInf/Rsn/Prtry` 携带退汇原因码（RtrRsn）。

退汇原因码（银行间真实词汇，闭集校验）：

| 代码 | 含义 |
|---|---|
| `DUPL` | 重复支付：已贷记的支付又来一笔重复 |
| `AM09` | 金额错误：结算金额与指令金额不符 |
| `AC03` | 收款账户无效：受益人账户关闭/误填，资金退回发起方 |
| `CUST` | 受益人要求退回：收款方拒收（如不愿保留超额汇款） |

语义：
- 与 camt.056（LG-168）正交：camt.056 是**结算前**召回在途指令
  （钱从未离账），pacs.004 是**结算后**退汇（钱已离账又回来）；
  两条报文互补不重叠——未结算（draft/approved/submitted/
  cancelled/failed）的 payout 一律拒绝，未知 UETR、空原因码、
  不在闭集内的原因码同样拒绝（fail-closed，不做新 verdict）。
- `OrgnlGrpInf` 把原指令建模为 `pacs.008.001.02`（payout 结算的
  FI-to-FI 客户贷记转账，pacs.002 惯例）；`MsgId` 确定性：
  `<uetr>/rtr`——导出不开记录，同支付同原因重复导出 MsgId 不变。
- 只读：读锁快照、无 version bump、无记账、无审计链追加——与
  `ExportPacs002` / `ExportCAMT053` 同契约；刻意**不**驱动 payout
  指令（退汇报告是事实陈述，不是操作员 attestation）。
- `400` 缺 `uetr`/`reason` 或原因码不在闭集；`404` 未知 UETR；
  `422` 支付未结算。计数器 `ledger_pacs004_exports_total`。

```bash
curl -s 'localhost:8080/exports/pacs004?uetr=9f2c8e1a-…&reason=DUPL' -o return.xml
# 200 pacs.004.001.02: <PmtRtr>/.../<OrgnlUETR>9f2c8e1a-…</OrgnlUETR>/.../<Prtry>DUPL</Prtry>
```

Go: `ledger.ExportPacs004`。入站回盘（银行发回的退汇）走
`POST /exports/pacs004/apply`（LG-413），见上文“pacs.004 退汇入站处理
（LG-206）”节。

### `pacs.007` — ISO 20022 pacs.007 已结算付款撤销导出

已结算的 payout 可以用 ISO 20022 `pacs.007.001.02`
（`FIToFIPmtRvsl`）撤销：贷记方发起、把已结算的付款本身
撤销（不是像 pacs.004 那样退一笔新钱回来，也不是 camt.056
那样结算前召回在途指令）。

语义：
- 与 pacs.004（LG-169）正交：pacs.004 是**退汇**（受益人把钱
  退回），pacs.007 是**撤销**（已结算指令本身被 undo）；
  与 camt.056（LG-168）正交：camt.056 是**撤销请求**
  （结算前），pacs.007 是**撤销执行报文**（结算后）。
- `OrgnlGrpInf` 把原指令建模为 `pacs.008.001.02`（pacs.002
  惯例）；`TxInf` 含 `RvslId`、`OrgnlUETR`、`RvsdIntrBkSttlmAmt`、
  `RtrRsnInf/Rsn/Prtry` 与 `OrgnlTxRef`（原指令引用只含金额、
  币种、end-to-end ID，不含当事人名）。
- `MsgId` 确定性：`<uetr>/rvsl`——导出不开记录，同支付同
  原因重复导出 MsgId 不变。
- 原因码闭集：`DUPL`（重复支付）/`AM09`（金额错误）/
  `FRAD`（欺诈支付）/`CUST`（贷记方请求）；未知 UETR、未结算
  payout、空原因码、闭集外原因码一律 fail-closed。
- 只读：读锁快照、无 version bump、无记账、无审计链追加——与
  `ExportPacs004` 同契约；刻意**不**驱动 payout 指令。

Go: `ledger.ExportPacs007`。

HTTP: `GET /exports/pacs007?uetr=…&reason=DUPL`。

### `POST /exports/pacs007/apply` — pacs.007 撤销回盘应用

对方银行发来的 pacs.007 撤销报文（`FIToFIPmtRvsl`）可以用
`POST /exports/pacs007/apply` 消费并应用：已结算的 payout
移入新终态 `reversed`，同时记一笔确定性冲销分录
（debit payout-clearing / credit payee，
`"payout/<id>/reversal"`）并追加 `pacs007_reversal_applied`
审计事件。

导出与回盘的分野：导出（`GET /exports/pacs007`）是**我方发起
撤销请求**——只读，不驱动 payout；回盘是**消费对方银行的
撤销报文**——状态变更 + 记账。两者共享原因码闭集
（`DUPL`/`AM09`/`FRAD`/`CUST`）与 wire struct，但效应正交。

语义：
- join 键是 `OrgnlUETR`：直通 gpi track 再到 payout；
  `OrgnlMsgId` 须为该 payout 的 ID（LG-409 的配对门），
  `OrgnlMsgNmId` 只接受 `pacs.008.001.02`；对不上的一律 400。
- 全额撤销 only：`RvsdIntrBkSttlmAmt` 与 `OrgnlTxRef` 金额/币种
  须等于已结算 payout；部分撤销、币种不符进 repair queue
  （`repair_id` 随 422 错误体返回），不猜测、不强制。
- 幂等：同一 `GrpHdr/MsgId` 重放为 no-op 成功（`duplicate` 置
  位、无重复分录）；另一 MsgId 对已撤销 payout 拒（422）。
- gpi track 不动：pacs.007 是 payout 级撤销、不是结算进度
  verdict，不走 `AdvanceGPI`（与 LG-409 分野）。
- `400` 报文不可解析/外来 MsgId；`404` 未知 UETR；`422` 未结算
  原指令/已撤销/金额不符。计数器
  `ledger_pacs007_applies_total`。

与 pacs.004 回盘（LG-206）正交：pacs.004 是**退汇**
（settled → `returned`、分录 `"payout/<id>/return"`），
pacs.007 是**撤销**（settled → `reversed`、分录
`"payout/<id>/reversal"`）——不同终态、不同分录，不可混淆。
已撤销的 payout 不能重新结算、不能取消（camt.056 默认分支
fail-closed 拒绝）。

Go: `ledger.ParsePacs007`、`ledger.ApplyPacs007Reversal`。

HTTP: `POST /exports/pacs007/apply`（请求体为原始 pacs.007 XML）。

```bash
curl -s -X POST localhost:8080/exports/pacs007/apply \
  -H 'Content-Type: application/xml' -H 'x-ledger-actor: ops' \
  --data-binary @reversal.xml
# 200 {"applied":true,"payout_id":"po-…","reversal_entry_id":"payout/po-…/reversal"}
```

### `POST /exports/mt103` — SWIFT FIN MT103 跨境汇款导出

已审批（approved）或已提交（submitted）的 payout 可以用 SWIFT FIN
`MT103`（single customer credit transfer）渲染跨境汇款报文：银行把
指令交给代理行（correspondent）的电文。报文含 block 1（基本头：
发送方 LT 地址）、block 2（应用头：接收方 LT 地址）、block 3
（`{108:MUR}` 消息用户引用）与 block 4 字段集 `:20:` / `:23B:` /
`:32A:` / `:50K:` / `:52A:` / `:57A:` / `:59:` / `:70:` / `:71A:`。

语义：
- 与 pacs.008 出站（LG-176）正交：pacs.008 走 FedNow 即时支付
  （USD-only、XML），MT103 走代理行网络（多币种、FIN）；与
  nacha.go（ACH）、pain001.go（SEPA）共同构成境内/区域/跨境三通道。
- 生命周期 fail-closed：payout 必须是 approved 或 submitted——MT103
  是结算**前**的出款指令；draft（未授权）、failed、cancelled、
  settled（一笔钱只发一次指令，防 double-pay）一律拒绝。settled
  后的资金退回走 pacs.004（LG-169）。
- 身份接线（不做 SWIFT 会员假设）：发送方 BIC 取自请求
  `sender_bic`，或回退到 payee 账户已注册的 IBAN BIC
  （`SetAccountIBAN`，LG-150）；两者皆无则拒绝，绝不猜测。
  `receiver_lt` 必填（账本无路由表，不替操作员选代理行）；
  BIC8/BIC11 自动补齐为 12 字符 LT 地址。
- 字段纪律（nacha.go 惯例）：`x` 字符集校验（`a-zA-Z0-9` +
  `/-?:().,'+` + CR/LF/空格 + `*=!"%_#&$@<>{}`；花括号在 block-4
  内容中另行拒绝，防 FIN 分帧破坏）、`:20:` 16 字符上限、
  `:32A:` 金额 15d（12 位整数 + 逗号 + 2 位小数，`2500,00`）、
  `:52A:`/`:57A:` opt-in（直汇省略、代理行路径填写）。
- `:20:` 即 payout ID（也是 `{108:MUR}`），是账本连回 gpi UETR 的
  join key（MT103 本身无 UETR 字段）；`:59:` 受益人账户默认取
  payout destination 去掉 `<scheme>:` 前缀（如 `FPS:6222…` → 账号）。
- 只读：读锁快照、无 version bump、无记账、无审计链追加；重复导出
  字节一致（value date 默认取 payout 的 submit/approve/create 时间）。
- block 5 省略：CHK 由 SWIFT 网络在接收时计算，生成器不伪造校验和；
  block 1 的 session/sequence 填零（由发送方 SWIFT 接口在发送时分配）。
- `400` 请求体非法/选项值非法；`404` 未知 payout；`422` payout 未
  approved/submitted。计数器 `ledger_mt103_exports_total`。

```bash
curl -s -X POST localhost:8080/exports/mt103 \
  -H 'Content-Type: application/json' \
  -d '{"payout_id":"po-1","receiver_lt":"BANKDEFF","beneficiary_account":"DE75512108001245126199","remittance_info":"invoice 42"}' -o mt103.fin
# 200 text/plain: {1:F01BANKUS33XXX0000000000} ... :20:po-1 ... :32A:261022USD2500,00 ... :71A:SHA
```

Go: `ledger.ExportMT103` / `ledger.MT103ExportOptions`。

### `POST /exports/mt103/apply` — SWIFT FIN MT103 跨境汇款入站

代理行发来的 SWIFT FIN `MT103`（single customer credit
transfer）可以直接入账：报文含 block 1（基本头）、block 2（应用头
`I103`）、block 3（`{108:MUR}`）与 block 4 字段集 `:20:` / `:23B:` /
`:32A:` / `:50K:` / `:52A:` / `:57A:` / `:59:` / `:70:` / `:71A:`。
这是出站导出的入站镜像（LG-183 导出、LG-441 入站），与 MX
pain.001 入站（LG-430）同一形态：FIN 入站与 MX 入站共享同一 IBAN
反查 + repair 形态。

语义：
- `:50K:`（付款方）与 `:59:`（受益方）账户行必须是已注册 IBAN：
  按注册表反查到账本账户，未注册者整笔进 repair queue，绝不自动
  开户；`:52A:`/`:57A:` BIC 只记进 `mt103_inbound_applied` 审计
  details，不参与路由（账本无路由表）。
- `:32A:` 值日必须是当日 UTC 日（pain.001 的 LG-430 规则）：未来日
  （与过去日同理）进 repair queue，不做未来日执行排期。
- 通过者调 `PostTransfer`（`Transfer{ID: :20:、IdempotencyKey:
  "mt103-"+:20:}`），全部风控门适用——冻结/透支/每日限额/会计期间/
  双人复核；拒者该笔进 repair queue。同一 `:20:` 重放幂等回原收据，
  不同条款重用 `:20:` 拒绝（422）。
- 解析严格（沿 ParseMT202，LG-204）：块结构/字段序/全字段校验、
  CRLF 容忍、块外字段拒、尾换行容忍；`:23B:` 取 CRED/SPAY/SSTD/
  SPRI、`:71A:` 取 OUR/BEN/SHA；`:50K:`/`:59:` 非 IBAN 账户行是报文
  格式错误（400），不是未注册。
- `400` 报文格式非法；`422` 同一 `:20:` 不同条款重用。计数器
  `ledger_mt103_applies_total`。

```bash
curl -s -X POST localhost:8080/exports/mt103/apply \
  -H 'Content-Type: text/plain' -H 'x-ledger-actor: ops' \
  --data-binary @mt103-inbound.fin
# 200 {"msg_id":"MT103-REF-01","from_account":"cust","to_account":"merchant","receipt":{...},"entry_id":"MT103-REF-01"}
```

Go: `ledger.ParseMT103` / `ledger.ApplyMT103`。

### `POST /exports/mt192` — SWIFT FIN MT192 付款取消请求导出

已审批（approved）或已提交（submitted）的 payout 可以用 SWIFT FIN
`MT192`（request for cancellation）渲染付款取消请求：请代理行撤销
已发出的那笔 MT103。报文含 block 1（基本头：发送方 LT 地址）、
block 2（应用头 `I192`、接收方 LT 地址）、block 3
（`{108:MUR}` 消息用户引用）与 block 4 字段集 `:20:` / `:21:` /
`:11S:` / `:79:`（有 reason 时）。

语义：
- 与 MT103（LG-183）孪生：MT103 是发指令、本项是撤回同一指令——
  `:21:` 即原 MT103 的 `:20:`（payout ID），`:11S:` 即 `103` +
  原 MT103 `:32A:` 的值日（YYMMDD），把取消请求钉死到那一笔原指令。
- 导出 ≠ 取消本身：payout 仍保持原状态，直到银行确认；银行是否
  执行由其回执确认，本账本不解析 MT192 回执。已结算付款的取消走
  pacs.007（LG-411）；MT192 只针对未结算的已发指令。
- 生命周期 fail-closed：payout 必须是 approved 或 submitted——MT192
  是结算**前**已发指令的撤销请求；draft（从未发出，无可撤销）、
  failed、cancelled、settled 一律拒绝。已结算者撤销走 pacs.007。
- 身份接线（不做 SWIFT 会员假设）：发送方 BIC 取自 payee 账户已
  注册的 IBAN BIC（`SetAccountIBAN`，LG-150），无则拒绝，绝不猜测；
  `receiver_lt` 必填——账本不记录 MT103 发往何处，调用方逐次给定
  原 MT103 的接收行；BIC8/BIC11 自动补齐为 12 字符 LT 地址。
- 字段纪律（MT103/nacha.go 惯例）：`:20:` 确定性派生——`MT192-` +
  SHA-256（payout ID）前 10 位小写 hex，共 16 字符、16x 合法（沿
  MT101 的 `:20:` 派生，LG-391）；`:79:` 仅 reason 给定时写，自由
  文本原文、不编造原因码表（至多 35 行 × 35 `x` 字符）；花括号在
  block-4 内容中另行拒绝，防 FIN 分帧破坏。
- 值日缺省规则与 MT103 同款：显式 `original_value_date` 优先，
  缺省按 submit → approval → creation 重算（原 MT103 `:32A:` 的值日）。
- 只读：读锁快照、无 version bump、无记账、无审计链追加；重复导出
  字节一致（全部字段钉死自存量 payout 与调用方给定选项，无墙钟）。
- block 5 省略：CHK 由 SWIFT 网络在接收时计算，生成器不伪造校验和；
  block 1 的 session/sequence 填零（由发送方 SWIFT 接口在发送时分配）。
- `400` 请求体非法/选项值非法；`404` 未知 payout；`422` payout 未
  approved/submitted。计数器 `ledger_mt192_exports_total`。

```bash
curl -s -X POST localhost:8080/exports/mt192 \
  -H 'Content-Type: application/json' \
  -d '{"payout_id":"po-1","receiver_lt":"BANKDEFF","original_value_date":"2026-11-10","reason":"Duplicate payment, please cancel"}' -o mt192.fin
# 200 text/plain: {1:F01BANKUS33XXX0000000000} ... :20:MT192-... :21:po-1 :11S:103261110 :79:Duplicate payment, please cancel
```

Go: `ledger.ExportMT192` / `ledger.MT192ExportOptions`。

- **入站方向（LG-438）**：`POST /exports/mt192/apply` 消费对方代理行
  发来的 SWIFT FIN MT192（`{1:F01…} {2:I192…} {3:{108:…}} {4: :20:
  / :21: / :11S: / :79: }`）：`:21:`（原 MT103 `:20:` 即 payout
  ID）找到 payout 后取其 UETR 调 `RequestPayoutCancellation` 执行
  取消——出站是“我方请求取消”，入站是“执行对方的取消请求”；
  与入站 camt.056（LG-414）共用同一取消入口，是同一入口的 FIN
  路。`:11S:`（103 + 值日）须与 payout 的 MT103 值日一致（提交
  时、再批准时、再创建时），不一致 `422`；`:79:` 全文 verbatim 作
  reasonCode，缺失 `422`（camt.056 reason 必填门）。门控差异明示：
  出站允 approved/submitted，入站只取消已发出的 submitted——
  approved 走 `CancelPayout`（`CancellationNotIssued` 门）；已结算
  走 pacs.007（LG-411）。解析沿 MT202 严格先例（块结构/字段序/
  全字段校验、CRLF 容忍、块外字段拒、尾换行容忍，`:79:` 可跨行）。
  审计沿用 `cancellation_requested`，另记一条
  `mt192_request_applied` marker（msg_id 为 MT192 `:20:`）把
  `:20:` 写进审计链。同 `:20:` 同 terms 复放幂等 no-op（不重复记
  审计事件），同 `:20:` 异 terms `422`。未知 payout `422`（沿出站
  错误）、报文非法 `400`。计数器 `ledger_mt192_applies_total`。

### `POST /exports/mt190/apply` — SWIFT FIN MT190 费用通知入站登记（LG-454）

代理行对一笔已发 MT103 收了手续费时，发 SWIFT FIN `MT190`
（Advice of Charges, Interest and Other Adjustments）通知本账本：
报文含 block 1（发送方 LT 地址）、block 2（应用头 `I190`、接收方
LT 地址）、block 3（`{108:MUR}`）与 block 4 字段集 `:20:` / `:21:`
/ `:32A:` / `:71B:`。`:20:` 为通知自身引用（幂等键），`:21:` 为被
收费原付款的 `:20:`（payout ID），`:32A:` 为带值日的收费金额
（值日/币种/金额，6!n3!a15d），`:71B:` 为费用明细原文（verbatim
携带、不解释、不翻译）。字段号核对：`:32A:` 含值日（Oracle
FLEXCUBE Advice of Charges 表列“Value Date, Currency,
Amount (32)”）；`:32B:`（仅币种+金额、无值日）不在核心集内——无
值日的收费通知无法钉到值日，拒而不静默丢弃日期维度；`:71B:`
6*35x（SWIFT MT190 字段表列 Details of Charges）；`:25:`/`:52a:`/
`:57a:`/`:72:` 同样不在核心集内——账本已知 payout 账户、路由信息
不是证据，一律拒。

语义：通知只记证据、不记账——登记进 payout 的费用通知列表
（`GetPayoutCharges` 按 payout ID 取），不贴分录、不改余额、不
改 payout 状态、不推进 gpi；收费是代理行的费用，与 payout 本身
金额无关，不拿两者比对。币种须与原付款一致（不一致进 repair
queue，`invalid_format`，绝不静默换算）；金额须 > 0（解析层拒，
非正金额不是可路由的报文）。未知 `:21:` fail-closed 进 repair
queue（`unknown_route`，camt.055 形态：结果带 repair ID + 422）。
审计记一条 `mt190_charges_advised`（msg_id/payout_id/currency/
amount_cents/value_date，`:71B:` 原文附后）。同 `:20:` 同 terms
复放幂等 no-op（不重复记审计事件、不重复登记），同 `:20:` 异
terms `422`。报文非法 `400`。计数器
`ledger_mt190_applies_total`。

Go: `ledger.ParseMT190` / `ledger.ApplyMT190` /
`ledger.GetPayoutCharges`。

### `POST /exports/mt191/apply` — SWIFT FIN MT191 费用支付请求入站登记（LG-455）

代理行要求本账本为一笔已发 MT103 支付一笔手续费时，发 SWIFT
FIN `MT191`（Request for Payment of Charges, Interest and
Other Expenses）——与 MT190 相对：MT190 是“已扣费”的通知，
MT191 是“请付费”的请求，钱还没动。报文含 block 1（发送方 LT
地址）、block 2（应用头 `I191`、接收方 LT 地址）、block 3
（`{108:MUR}`）与 block 4 字段集 `:20:` / `:21:` / `:32B:` /
`:71B:`。`:20:` 为请求自身引用（幂等键），`:21:` 为被收费原付
款的 `:20:`（payout ID），`:32B:` 为请求金额（币种/金额，
3!a15d，无值日——请求没有值日可钉，`:32A:` 不在核心集内），
`:71B:` 为费用明细原文（verbatim 携带、不解释、不翻译）。
字段号核对：Oracle SWIFT Messages 指南 §12.1.7 / §14.1.7（两版
一致）MT191 字段表——`:20:` 16x M、`:21:` 16x M、`:32B:`
3!a15d M、`:52a:` A or D O、`:57a:` A, B or D O、`:71B:`
6*35x M、`:72:` 6*35x O；`:71B:` 在 MT191 里是强制（M），与
MT190 的可选不同——不写明收费事由的请求不是操作员能决策的账
单；`:25:`/`:32a:`/`:52a:`/`:57a:`/`:72:` 同样不在核心集内，
一律拒。CBPR+ 路线图把 MT191 配对到 camt.106（Charges Payment
Request）。

语义：请求只登记、不付款——登记进 payout 的费用请求列表
（`GetPayoutChargeRequests` 按 payout ID 取），状态恒为
`pending`，进待操作员决策队列；不贴分录、不改余额、不改 payout
状态、不推进 gpi；凭对方一句话动账是错的，付款（如有）是另一
条独立指令。币种须与原付款一致（不一致进 repair queue，
`invalid_format`，绝不静默换算）；金额须 > 0（解析层拒，非正
金额不是可路由的报文）。未知 `:21:` fail-closed 进 repair
queue（`unknown_route`，camt.055 形态：结果带 repair ID +
422）。审计记一条 `mt191_charges_requested`（msg_id/payout_id/
currency/amount_cents/status，`:71B:` 原文附后）。同 `:20:` 同
terms 复放幂等 no-op（不重复记审计事件、不重复登记），同 `:20:`
异 terms `422`。报文非法 `400`。计数器
`ledger_mt191_applies_total`。

Go: `ledger.ParseMT191` / `ledger.ApplyMT191` /
`ledger.GetPayoutChargeRequests`。

### `POST /exports/mt290/apply` — SWIFT FIN MT290 费用通知入站登记（LG-456）

代理行对一笔已发 MT202 收了手续费时，发 SWIFT FIN `MT290`
（Advice of Charges, Interest and Other Expenses）通知本账本——
MT190 的 MT202 侧对偶：MT190 是 MT103 侧的费用通知，MT290 是
MT202 侧的同款通知。报文含 block 1（发送方 LT 地址）、block 2
（应用头 `I290`、接收方 LT 地址）、block 3（`{108:MUR}`）与
block 4 字段集 `:20:` / `:21:` / `:32B:` / `:71B:`。`:20:` 为通
知自身引用（幂等键），`:21:` 为被收费原 MT202 的 `:20:`（MT202
ID），`:32B:` 为收费金额（币种/金额，3!a15d，无值日——值日钉在
原 MT202 的 `:32A:` 上，通知本身没有值日可钉，`:32A:` 不在核心
集内），`:71B:` 为费用明细原文（verbatim 携带、不解释、不翻
译）。字段号核对：ISO 15022 User Handbook MT n90（Advice of
Charges, Interest and Other Adjustments）字段表——`:20:` 16x M、
`:21:` 16x M、`:25:` 35x M、`:32a:` C or D M、`:52a:` A or D O、
`:71B:` 6*35x M、`:72:` 6*35x O；MT290 取 `:32a:` 的 D 选项
（`:32B:`）；`:71B:` 在 MT290 里是强制（M），与 MT190 的可选不
同——与 MT191 的强制一致，不写明收费事由的通知不是操作员能用的
证据；`:25:`/`:52a:`/`:57a:`/`:72:` 同样不在核心集内，一律拒。
CBPR+ 路线图把 MT190 与 MT290 一并配对到 camt.105。

语义：通知只记证据、不记账——登记进 MT202 的费用通知列表
（`GetMT202Charges` 按 MT202 ID 取），不贴分录、不改余额、不改
MT202 状态；收费是代理行的费用，与 MT202 本身金额无关，不拿两
者比对。`:21:` 两档锚定（LG-484，沿 LG-482/LG-483 锚定档家族）：
先查入站已应用 MT202（`mt202Applied`），再查我方出站 MT202
（`mt202Exports`，`POST /exports/mt202` 登记的 `:20:`）；任一档
命中即接受，币种校验取命中档的 `Request.Currency`，两档重叠时
入站档优先。币种须与命中档的 MT202 一致（不一致进 repair queue，
`invalid_format`，绝不静默换算）；金额须 > 0（解析层拒，非正金
额不是可路由的报文）。未知 `:21:` fail-closed 进 repair
queue（`unknown_route`，camt.055 形态：结果带 repair ID +
422）。审计记一条 `mt290_charges_advised`（msg_id/mt202_ref/
currency/amount_cents/anchored，`:71B:` 原文附后，无 value_date；
`anchored` 为 `mt202` 或 `outbound-mt202`，记命中档，出站档的事件
不带账户——导出不触账本账户）。出站登记在内存中，重启清空，恢复
是重导出（`POST /exports/mt202` 同 `:20:` 同 terms 重放返回
Duplicate）再重放同一 MT290。
同 `:20:` 同 terms 复放幂等 no-op（不重复记审计事件、不重复登
记），同 `:20:` 异 terms `422`。报文非法 `400`。计数器
`ledger_mt290_applies_total`。

Go: `ledger.ParseMT290` / `ledger.ApplyMT290` /
`ledger.GetMT202Charges`。

### `POST /exports/mt195/apply` — SWIFT FIN MT195 付款查询入站登记（LG-453）

代理行对一笔已发 MT103 有疑问（“这笔款到哪了”）时，发 SWIFT FIN
`MT195`（Queries）问本账本：报文含 block 1（发送方 LT 地址）、
block 2（应用头 `I195`、接收方 LT 地址）、block 3
（`{108:MUR}`）与 block 4 字段集 `:20:` / `:21:` / `:75:` /
`:79:`。`:20:` 为查询自身引用（幂等键），`:21:` 为被查询原报文
的 `:20:`（payout ID），`:75:` 为编码问题（STAT/DUPL/PRTY 等，
verbatim 携带、不解释），`:79:` 为自由格式问题描述。字段号核对：
`:75:` 6*35x、`:79:` 50*35x（MT199 叙述同形）；规则 C1（`:79:` 与
原报文强制字段复印件二选一）中复印件形态不解析、作未知字段拒；
`:77A:`（改优先级）与 `:11S:` 不在核心集内——改优先级是另一动作、
值日取自账本而非报文，一律拒。

语义：查询只登记、不推进状态——应答只取账本事实：payout 状态、
MT103 值日（提交时、再批准时、再创建时）与有 gpi track 时的当前
状态；不移动资金、不改 payout 状态机、不推进 gpi；主动问代理行
的出站面见下节（LG-460：`POST /exports/mt195`），代理行问过来的
答复用 MT196（LG-457：应答快照渲染 `:76:` / `:77A:`，再下节）。未知 `:21:` fail-closed
进 repair queue（`unknown_route`，沿 camt.055 形态：结果带 repair
ID、错误仍为 `ErrMT103PayoutNotFound`），`422`；已停车的查询无应
答快照可复放，重发再停车——或 payout 到账后重发即作答。同 `:20:`
同 terms 复放幂等 no-op 回既有应答快照（不重复记审计事件），同
`:20:` 异 terms `422`。审计 `mt195_query_received`（details 含
msg_id / related_reference / payout_id / gpi_status /
value_date）。解析沿 MT192 严格先例（块结构/字段序/全字段校验、
CRLF 容忍、块外字段拒、尾换行容忍，`:75:` / `:79:` 可跨行，至少
其一必填）。计数器 `ledger_mt195_applies_total`。

Go: `ledger.ParseMT195` / `ledger.ApplyMT195` / `ledger.GetMT195Query`。

### `POST /exports/mt195` — SWIFT FIN MT195 付款查询出站导出（LG-460）

今日想主动问代理行“这笔 MT103 到哪了”时，用 SWIFT FIN
`MT195`（Queries）发问：报文含 block 1（发送方 LT 地址）、
block 2（应用头 `I195`、接收方 LT 地址）、block 3
（`{108:MUR}`）与 block 4 字段集 `:20:` / `:21:` / `:75:` /
`:79:`。`:20:` 为本次导出报文自有引用（幂等键），确定性派生——
`"MT195-"` 加 payout ID 与问题正文 SHA-256 前 10 小写 hex，16x
合法，重复导出字节相同；同笔 payout 换个问题派生出另一个
`:20:`。`:21:` 为被查询原报文的 `:20:`（payout ID，须为已知
payout，未知 fail-closed 进 repair queue，`422`）。`:75:` 为编码
问题（STAT/DUPL/PRTY 等，verbatim 携带、不解释），`:79:` 为自由
格式问题描述；至少其一必填，无问题的查询无物可问。HTTP 导出：
`POST /exports/mt195`，JSON 体含 `payout_id` / `receiver_lt` /
可选 `queries`（`:75:`，字符串数组，每行至多 35 字符、至多 6 行）/
可选 `narrative`（`:79:`，字符串数组，每行至多 35 字符、至多 50
行）。响应 `text/plain`，200 直接写 FIN 文本。

语义：只渲染、不记账——无分录、无余额/状态改动、无 gpi 推进、无
version bump；发送方 BIC 取自 payee 账户注册的 IBAN BIC（未注册
fail-closed，不猜），接收方 LT 由调用方每单指定（账本无路由表、
不自选代理行）；同 `:20:` 同 terms（同 payout、同问题）复放幂等
no-op 回已渲染报文（不重复记审计事件），同 `:20:` 异 terms
`422`；发送/接收 LT 为信封、非 terms，复放换 LT 仍回首次渲染。
审计 `mt195_query_exported`（details 含 msg_id /
related_reference / payout_id）。“问—答”闭环：发出的查询登记进
出站注册表，代理行的 MT196 答复即可按 `:21:` 回指（LG-457）。
计数器 `ledger_mt195_exports_total`。

Go: `ledger.ExportMT195` / `ledger.GetMT195Export`。

### SWIFT FIN MT196 答复报文（HTTP 导出）

对一笔已登记 `MT195` 查询的答复用 SWIFT FIN `MT196`（Answers）
渲染：`:21:` 取被答查询的 `:20:`，`:76:` 答案由该查询登记时
的应答快照渲染（payout 状态、MT103 值日、有 gpi track 时的当前
状态），`:20:` 为本次导出报文自有引用（幂等键），`:77A:` 为可选
的补充说明。报文含 block 1（发送方 LT 地址）、block 2（应用头
`I196`、接收方 LT 地址）、block 3（`{108:MUR}`）与 block 4 字段集
`:20:` / `:21:` / `:76:` / `:77A:`。字段号核对：KELER RCMS via
SWIFT 用户指南 v3.0 第 1.3 节“MT196 – Answers”与 Oracle Banking
Payments Cloud Service “Answers”（表 6-5）两版一致——`:20:` 16x
M、`:21:` 16x M、`:76:` 6*35x M、`:77A:` 20*35x O；`:11a:`（原报文
MT 与日期）不在核心集内——原报文已由 `:21:` 锚进已登记查询，不另
抄一份可能不一致的副本。HTTP 导出：`POST /exports/mt196`，JSON
体含 `sender_lt` / `receiver_lt` / `transaction_reference`
（`:20:`）/ `related_reference`（`:21:`，被答查询的 `:20:`）/
可选 `narrative`（`:77A:`，0–20 行字符串数组，每行至多 35 字符）。
响应 `text/plain`，200 直接写 FIN 文本。

语义：只渲染、不记账——无分录、无余额/状态改动、无 gpi 推进、无
version bump；`:76:` 逐行取快照事实（`PAYOUT STATUS: <状态>` /
`VALUE DATE: <YYMMDD>` / 有 gpi 时 `GPI STATUS: <状态>`），无 gpi
track 时该行省略、不虚构状态；`:76:` 不用 `/CNCL/` 式决策码——那
是答 MT192 撤销请求的码，MT195 状态查询要的是事实、不是撤销决
定。未知 `:21:` fail-closed 进 repair queue（`unknown_route`，
沿 MT195 未知 `:21:`），`422`；同 `:20:` 同 terms（同查询、同
`:77A:` 正文）复放幂等 no-op 回已渲染报文（不重复记审计事件），
同 `:20:` 异 terms `422`；发送/接收 LT 为信封、非 terms，复放换
LT 仍回首次渲染。审计 `mt196_answer_exported`（details 含
msg_id / related_reference / payout_id）。解析沿 MT199 严格先例
（块结构/字段序/全字段校验、CRLF 容忍、块外字段拒、尾换行容忍，
`:76:` / `:77A:` 可跨行，`:77A:` 为末字段、其续行可含冒号）。
计数器 `ledger_mt196_exports_total`。

纠偏：立项时写 `:77E:` 叙述有误——两处来源均确认 MT196 的叙述
字段是 `:77A:`，实现按 `:77A:`、`:77E:` 作未知字段拒（测试锁定）。

Go: `ledger.MT196` / `ledger.ParseMT196` / `ledger.ExportMT196` /
`ledger.ExportMT196ForQuery` / `ledger.GetMT196Export`。

### `POST /exports/mt196/apply` — SWIFT FIN MT196 答复入站登记（LG-462）

代理行答回本账本发出的 `MT195` 查询时，发 SWIFT FIN
`MT196`（Answers）作答：报文含 block 1（发送方 LT 地址）、
block 2（应用头 `I196`、接收方 LT 地址）、block 3
（`{108:MUR}`）与 block 4 字段集 `:20:` / `:21:` / `:76:` /
`:77A:`。`:20:` 为答复自身引用（幂等键），`:21:` 为被答的出站
查询的 `:20:`（须为已登记出站查询，未知 fail-closed 进
repair queue，`422`），`:76:` 为代理行的答案（1–6 行、每行至
多 35 字符，verbatim 登记、永不按账本事实重算），`:77A:` 为
可选的补充说明（0–20 行）。HTTP 入站：`POST
/exports/mt196/apply`，请求体为原始 FIN 文本（`text/plain`，
`MaxBytesReader` 惯例），响应 200 写登记结果 JSON。

语义：只登记、不记账——无分录、无余额/状态改动、无 gpi
推进、无 version bump；答复按原样登记：`:76:` / `:77A:`
逐字存入 `mt196Answers` 注册表（键为 `:21:`，即被答查询，
一问一答——同查询的第二份不同答复亦为冲突），供将来查询状
态查询（`GetMT196Answer` 按查询取、`GetMT196AnswerByReference`
按答复 `:20:` 取）。未知 `:21:` fail-closed 进 repair queue
（`unknown_route`，结果带 repair ID、错误仍为
`ErrMT196QueryNotFound`），`422`；实施轮决断：不取 `404`——
入站的银行答复绝不能无记录地丢掉，且出站注册表是内存态、重
启即空，重启后到的合法迟答若走 `404` 将无迹可查；与
`ApplyMT195` / `ExportMT196ForQuery` / `ApplyMT292` 的未知引用
处理一致。同 `:20:` 同 terms（同查询、同 `:76:`、同 `:77A:`
正文）复放幂等 no-op 回已登记答复（不重复记审计事件），同
`:20:` 异 terms `422`；发送/接收 LT 为信封、非 terms，复放换
LT 仍回首次登记。审计 `mt196_answer_applied`（details 含
msg_id / related_reference / query_ref / payout_id）。“问—答”
闭环至此合拢：出站 `MT195` 问出去（LG-460），对方 `MT196` 答
回来即登记（本项）；本账本答别人的问仍走 `POST /exports/mt196`
（LG-457）。计数器 `ledger_mt196_applies_total`。

Go: `ledger.ParseMT196` / `ledger.ApplyMT196` /
`ledger.GetMT196Answer` / `ledger.GetMT196AnswerByReference`。

### SWIFT FIN MT202 银行间汇款（库级解析 + 导出）

银行间资金划转用 SWIFT FIN `MT202`（general financial institution
transfer）渲染：一方金融机构指令另一方动用自有资金账户划款。
报文含 block 1（发送方 LT 地址）、block 2（应用头 `I202`、接收方
LT 地址）、block 3（`{108:MUR}`）与 block 4 核心字段集 `:20:` /
`:21:` / `:32A:` / `:52A:` / `:58A:`。

语义：
- 与 MT103（LG-183）正交：MT103 是客户汇款（ordering 方为客户
  `:50K:`，动客户的钱），MT202 无客户字段——`:52A:` 汇款行与
  `:58A:` 收款行均为银行，动银行自有资金；与 MT940 正交：MT940
  是账户对账单（事后报告），MT202 是事前指令，报告与指令绝不混淆。
- 覆盖范围（fail-closed）：只实现 `:52a:` / `:58a:` 的 A（BIC）
  变体，D（名称地址）变体与可选 `:72:` 附言字段一律拒绝——不静默
  丢字段、不从名称猜 BIC。字段顺序固定为
  `:20:` → `:21:` → `:32A:` → `:52A:` → `:58A:`，缺字段、重字段、
  乱序、未知字段一律拒绝。
- 字段纪律（MT103/nacha.go 惯例）：`:20:` / `:21:` 均为 1–16 `x`
  字符（花括号另行拒绝）；`:32A:` 为 YYMMDD + 3 位大写币种 +
  `<整数>,<2 位小数>`（15d，整数部分 ≤12 位，金额必须为正）；
  `:52A:` / `:58A:` 必须为有效 ISO 9362 BIC；block 1/2 的 LT 地址
  按 MT103 规则归一化（BIC8 → BIC8+`XXX`）。
- block 3 只做形状校验（`{3:{108:<1–16 x>}}`），内容不进业务记录
  （`:20:` 才是业务键）；导出时 MUR 写 `:20:`（MT103 惯例）。
  block 5 省略（CHK 由 SWIFT 网络计算，不伪造）；block 1 的
  session/sequence 填零（发送方接口分配）。
- HTTP 导出（LG-378，登记 LG-470）：`POST /exports/mt202` + JSON，调用方给齐
  全部字段（`sender_lt` / `receiver_lt` / `transaction_reference`
  （`:20:`）/ `related_reference`（`:21:`，必填）/ `value_date`
  （`YYYY-MM-DD`，必填）/ `currency` / `amount_cents` /
  `ordering_institution_bic` / `beneficiary_institution_bic`），
  导出登记进 `mt202Exports` 注册表（`:20:` 为键）：`:20:` 调用方提供、登记只证渲染不证发送（block 1 会话/序号填零、发送方接口在传输时赋值）、同 `:20:` 同 terms 重放返回已存报文（字节一致）、异 terms `422`、重启清空；字段非法一
  律 400（ledger 哨兵错原样透出），无 404；无 version bump、无记账、只记一条 `mt202_exported` 审计事件（msg_id / related_reference / sender_lt）；重复导出字节一致。库级 `ParseMT202` /
  `ExportMT202` 仍在（MT940 同款定位），解析接受 CRLF。

Go: `ledger.MT202` / `ledger.ParseMT202` / `ledger.ExportMT202` / `ledger.ExportMT202Registered` / `ledger.GetMT202Export` / `ledger.MT202ExportResult`。

HTTP: `POST /exports/mt202` + `{"sender_lt":"BANKUS33","receiver_lt":"BANKDEFF","transaction_reference":"MT202REF1","related_reference":"RELREF202","value_date":"2026-10-22","currency":"USD","amount_cents":250000,"ordering_institution_bic":"DEUTDEFF","beneficiary_institution_bic":"BNPAFRPP"}` → 200 text/plain FIN 文本。

- 入站执行（LG-442）：`POST /exports/mt202/apply` + 原始 FIN 文本，把对方行发来的 MT202 记进账本——`:52A:` / `:58A:` 的 BIC 在 nostro 登记表里按 Correspondent 字符串精确反查（运营方须把 Correspondent 登记为该 BIC 字符串），`:52A:` 侧只借记 kind 为 nostro 的账户、`:58A:` 侧只贷记 kind 为 vostro 的账户，任一 BIC 未登记或 kind 不符整笔进 repair 队列（不自动开户、不猜账户）；`:32A:` 值日须为当日 UTC（LG-430 规则，未来/过去日期进 repair）；同 `:20:` 同 terms 复放幂等 no-op（返回原 receipt、`duplicate` 置位）、异 terms `422`；`:21:` 只记审计 details、不参与路由；成功记一条 `mt202_inbound_applied` 审计事件（msg_id / ordering_bic / beneficiary_bic / amount_cents / currency / related_reference），记账走 `PostTransfer`（ID 与幂等键均为 `mt202-`+`:20:`，全部风控门适用，拒付进 repair）。报文非法 `400`、`:20:` 冲突 `422`。计数器 `ledger_mt202_applies_total`。

Go: `ledger.ApplyMT202` / `ledger.MT202ApplyResult`。

### SWIFT FIN MT900/MT910 借记/贷记确认（库级解析 + 已结算导出）

已结算付款的事后确认用 SWIFT FIN `MT900`（confirmation of debit，借记确认）/
`MT910`（confirmation of credit，贷记确认）渲染：银行通知账户持有人，
某笔款项已从其账户借记/贷记。报文含 block 1（发送方 LT 地址）、block 2
（应用头 `I900`/`I910`、接收方 LT 地址）、block 3（`{108:MUR}`）与 block 4
字段集 `:20:` / `:21:` / `:25:` / `:32A:` / `:52A:` / `:72:`。

语义：
- 时态是全部：MT900/MT910 报告已发生的 movement，不是下达指令——与
  MT103（LG-183，客户指令）、MT202（LG-204，银行间指令）正交：那两者
  下达尚未发生的划款，本项确认已经结算的划款。确认绝不移动资金、不
  记账、不 bump version、不追加审计事件。
- 门控 fail-closed：账本导出 `ExportMT900910ForPayout` 只接受状态为
  `settled` 的 payout——draft/approved/submitted（pending）、failed、
  cancelled、returned 一律拒绝。向尚未结算的付款发确认，等于告诉账户
  持有人钱已动而实际未动；已退汇（returned）的付款也不发原借记确认，
  其资金已回流。`:20:` 为 payout ID、`:21:` 默认 `NONREF`、`:25:` 默认
  结算腿借记的 payee 账户、`:32A:` 日期默认结算时间戳；方向（900 借记
  默认 / 910 贷记）由调用方明示，账本不从 payout 猜方向。
- 字段纪律（MT103/MT202 惯例）：`:20:` / `:21:` 均为 1–16 `x` 字符；
  `:25:` 为 1–35 `x` 字符；`:32A:` 为 YYMMDD + 3 位大写币种 +
  `<整数>,<2 位小数>`（15d，金额必须为正）；`:52a:` 只实现 A（BIC）
  变体，D 变体拒绝；`:72:` 可选，至多 6 行、每行至多 35 `x` 字符，
  且为 block 4 末字段——其后续行均为续行（含以冒号开头的行也不
  会被误读为新字段）。字段顺序固定，缺字段、乱序、未知字段一律拒绝；
  block 3 只做形状校验、导出时 MUR 写 `:20:`；block 5 省略（CHK 由
  SWIFT 网络计算，不伪造）；解析接受 CRLF；重复导出字节一致。

Go: `ledger.MT900910` / `ledger.ParseMT900910` / `ledger.ExportMT900910` /
`ledger.Ledger.ExportMT900910ForPayout`。

入站（LG-451）：`ledger.Ledger.ImportMT900910` 解析银行发来的
MT900/MT910 确认、返回预入账核对报告——单笔已结算 movement 按 `:21:`
相关引用（四形态键：分录 `mt940LineRef` 原样、剥离 `mt103-`/`mt202-`
前缀、payout 派生键、出站 MT202 导出登记 `:20:`）配金额与方向，`:21:` 为 `NONREF` 时退化为金
额+币种+方向+起息日单候选搜索；`:32A:` 起息日在引用路径下只原样载
入报告、不作匹配键；出站 MT202 形态（LG-486）：`:21:` 命中已登记出站
MT202 `:20:` 时按导出记录核金额+方向，`EntryID` 留空、`export_reference`
载该 `:20:`，分录与导出同 `:21:` 时分录优先；重启后须先重导出同 `:20:`
同 terms 再等新确认文档；一切不入账、不进哈希链、不发审计事件，同文档
重导返回原报告且 `duplicate=true`。HTTP: `POST /mt900910/import`，
JSON 体 `{"account": ..., "mt900910": "<FIN 文本>"}`；错账户/空文档/
畸形文档 → 400，未知账户 → 422。

HTTP: `POST /exports/mt900910`（LG-377）以 JSON 导出已结算付款的确认：

```json
{"payout_id": "po-1", "message_type": "900", "receiver_lt": "BANKDEFFXXXX"}
```

`message_type` 省略即 `"900"`（借记确认），`"910"` 为贷记确认；
`sender_lt` / `related_reference` / `account` /
`ordering_institution_bic` / `sender_to_receiver_info`（≤ 6 行）/
`value_date`（YYYY-MM-DD）可选，未填时分别取 payee 账户登记 BIC、
`NONREF`、payee 账户、结算时间戳。只读、确定性：重复导出字节相同，
不改 payout 状态、不落账、不追加审计事件。错误映射：未知 payout
→ 404，未 settled → 422，无 sender BIC / 非法 `message_type` /
缺 `payout_id` / `receiver_lt` / 畸形 JSON → 400；响应
`text/plain; charset=utf-8`，直接写 FIN 文本。

### SWIFT FIN MT199 自由格式报文（HTTP 导出）

无金额语义的自由格式通知用 SWIFT FIN `MT199`（free format message）
渲染：查询、说明、通知均走正文，不下达指令、不确认结算。报文含
block 1（发送方 LT 地址）、block 2（应用头 `I199`、接收方 LT 地址）、
block 3（`{108:MUR}`）与 block 4 字段集 `:20:` / `:21:` / `:79:`。
HTTP 导出：`POST /exports/mt199`，JSON 体含 `sender_lt` /
`receiver_lt` / `transaction_reference`（`:20:`）/ 可选
`related_reference`（`:21:`）/ `narrative`（`:79:`，1–50 行字符
串数组，每行至多 35 字符）。响应 `text/plain`，200 直接写 FIN
文本（block 1/2/3/4，MUR 即 `:20:`，block 5 省略）。纯渲染：无
金额语义、无 ledger 查找、无状态门控、无 version bump、无审计事
件；全部校验失败均为 400，无 404/422；重复导出字节相同。

```json
{"sender_lt": "DEUTDEFF", "receiver_lt": "CHASUS33",
 "transaction_reference": "REF-2026-001",
 "related_reference": "PAY-99",
 "narrative": ["Please confirm receipt", "of the free format notice."]}
```

语义：
- 与结构化报文正交：MT103（LG-183）与 MT202（LG-204）是指令（含
  `:32A:` 金额）、MT900/MT910（LG-209）是已结算确认——MT199 两者
  都不是：结构体根本没有金额、币种、起息日字段，MT199 永远不可能
  被误读为一笔付款，付款也不可能经由自由格式通知偷渡。
- 上下文锚点（诚实说明）：`:21:` 为可选字段，填入所涉 transfer /
  payout 的 ID（至多 16 字符）作锚点；gpi UETR（LG-165）为 36 字符
  UUID、装不进 `:21:` 的 16x 上限，故绝不截断/哈希 UETR 硬塞——需
  引用完整 UETR 时写进 `:79:` 正文（调用方按行切分，或用
  `WrapMT199Narrative` 按词边界裹行），UETR↔transfer 的链接本身
  仍在 gpi track（`LinkGPITransfer`）里。
- 字段纪律（MT103/MT202/MT900 惯例）：`:20:` / `:21:` 均为 1–16 `x`
  字符；`:79:` 必填，1–50 行、每行 1–35 `x` 字符，且为 block 4 末字段
  ——其后续行均为续行（含以冒号开头的行也不会被误读为新字段）；
  `:79:` 之前的任何金额类字段（如 `:32A:`）一律拒绝——那是另一种
  报文类型，不是正文。`WrapMT199Narrative` 按词边界裹行：超 35 字符
  的单个词（UETR、账号、参考号）拒绝拆分，调用方须有意切分；
  空文本与超 50 行亦拒绝。纯值对象：无锁、无 version bump、无记账、
  无审计链追加；block 3 只做形状校验、导出时 MUR 写 `:20:`；block 5
  省略（CHK 由 SWIFT 网络计算，不伪造）；解析接受 CRLF；重复导出
  字节一致。

Go: `ledger.MT199` / `ledger.ParseMT199` / `ledger.ExportMT199` /
`ledger.WrapMT199Narrative`。

### SWIFT FIN MT999 自由格式报文（HTTP 导出，LG-458）

类别 9（现金管理与客户状态）的自由格式通知用 SWIFT FIN `MT999`
渲染：余额、状态与流动性说明均走正文，不下达指令、不确认结算。
与类别 1 的 MT199（LG-380）同形同字段集——block 1（发送方 LT
地址）、block 2（应用头 `I999`、接收方 LT 地址）、block 3
（`{108:MUR}`）与 block 4 字段集 `:20:` / `:21:` / `:79:`——仅所属
类别不同：MT199 是通用自由格式，MT999 是现金管理自由格式。字段
表经 Standards MT November 2017 类别 9 报文参考指南（列出“MT 999
Free Format Message”）与 Oracle SWIFT Message Library 类别 9 表
（“MT 999 | Free Format Message”）双源核对：`:20:` 16x M、`:21:`
16x O、`:79:` 50*35x M。
HTTP 导出：`POST /exports/mt999`，JSON 体含 `sender_lt` /
`receiver_lt` / `transaction_reference`（`:20:`）/ 可选
`related_reference`（`:21:`）/ `narrative`（`:79:`，1–50 行字符
串数组，每行至多 35 字符）。响应 `text/plain`，200 直接写 FIN
文本（block 1/2/3/4，MUR 即 `:20:`，block 5 省略）。只记证据、
不记账：无分录、无余额/状态改动、无 version bump；导出落地一条
`:20:` 注册表记录与一个 `mt999_exported` 审计事件（details
`msg_id` / `related_reference`，trace 即 `:20:`，无 accounts——
自由格式通知不触及任何账本账户）。幂等沿 MT196 的 pain.014 惯例：
同 `:20:` 同 terms（同 `:21:`、同 `:79:` 正文）复放返回已存报文
（`duplicate`），异 terms 拒 422（`ErrMT999MsgIDConflict`），绝不
静默覆盖；发送/接收 LT 为信封非 terms，复放换 LT 仍回首次渲染。
全部校验失败均为 400；重复导出字节相同。

```json
{"sender_lt": "BANKUS33", "receiver_lt": "BANKDEFF",
 "transaction_reference": "FREE-999-001",
 "related_reference": "po-mt999-1",
 "narrative": ["Please advise cash position", "for account po-mt999-1."]}
```

语义：
- 与结构化报文正交：MT900/MT910（LG-209）是已结算确认、MT920
  （LG-459）是报表索要请求——MT999 三者都不是：结构体根本没有
  金额、币种、起息日字段，MT999 永远不可能被误读为一笔付款，付款
  也不可能经由自由格式通知偷渡。
- 字段纪律（MT199 同形）：`:20:` / `:21:` 均为 1–16 `x` 字符；
  `:79:` 必填，1–50 行、每行 1–35 `x` 字符，且为 block 4 末字段
  ——其后续行均为续行（含以冒号开头的行也不会被误读为新字段）；
  `:79:` 之前的任何金额类字段（如 `:32A:`）一律拒绝——那是另一种
  报文类型，不是正文；block 3 只做形状校验、导出时 MUR 写 `:20:`；
  block 5 省略（CHK 由 SWIFT 网络计算，不伪造）；解析接受 CRLF；
  重复导出字节一致。

Go: `ledger.MT999` / `ledger.ParseMT999` / `ledger.ExportMT999`（纯
渲染）/ `(*Ledger).ExportMT999`（注册表 + 审计）/
`ledger.GetMT999Export`。

### `POST /exports/mt999/apply` — SWIFT FIN MT999 自由格式回音入站登记（LG-463）

对方银行回一封 `MT999` 自由格式回音时，发 SWIFT FIN
`MT999` 入站登记：报文形态与出站同形（block 1/2/3/4，`:20:` /
`:21:` / `:79:`）。`:20:` 为回音自身引用（幂等键），`:21:` 为
锚定分三档——先查我方出站 `MT999` 的 `:20:` 注册表（对方答复
我方发出的 `MT999`，沿 `MT196` 的 `:21:` 回指），无匹配再查付
款（`:21:` 亦可载 transfer/payout ID，沿 `ApplyMT190` 的
`:21:→payout` 形态），再无匹配查 `MT202` 划转（`:21:` 命中已应
用入站 `MT202` 或我方出站 `MT202` 的 `:20:`，入站先于出站，沿
`MT290` 的两档顺序；纯查表、无形态可验）；`:21:` 为空则无锚独立通知，直接登记——无
所指的自由格式通知仍是通知。HTTP 入站：`POST
/exports/mt999/apply`，请求体为原始 FIN 文本（`text/plain`，
`MaxBytesReader` 惯例），响应 200 写登记结果 JSON。

语义：只登记、不记账——无分录、无余额/状态改动、无 version
bump；回音按原样登记：`:79:` 逐字存入 `mt999Received` 注册表
（键为 `:20:`，`:79:` 原文进登记记录、可经 getter 取回，不塞审
计 details）。`:21:` 三档皆无时 fail-closed 进 repair queue
（`unknown_route`，结果带 repair ID、错误为新哨兵
`ErrMT999UnknownReference`），`422`；注册表皆为内存态：重启后
到的回音，在重应用入站 `MT202`（`POST /exports/mt202/apply`）
或重导出出站 `MT202`（`POST /exports/mt202`）同一 `:20:` 重登
记前，仍进 repair。实施轮决断：不取 `404`——
入站的银行回音绝不能无记录地丢掉，且出站注册表是内存态、重启
即空，重启后到的合法迟复若走 `404` 将无迹可查。同 `:20:` 同
terms（同 `:21:`、同 `:79:` 正文逐字）复放幂等 no-op 回已登记回
音（不重复记审计事件），同 `:20:` 异 terms 拒 `422`
（`ErrMT999MsgIDConflict`）；发送/接收 LT 为信封、非 terms，复
放换 LT 仍回首次登记。审计 `mt999_received`（details
`msg_id` / `related_reference` / `sender_lt`，trace 即 `:20:`，
无 accounts——自由格式通知不触及任何账本账户）。“问—答”闭环
至此合拢：出站 `MT999` 发出去（LG-458），对方 `MT999` 回音回
来即登记（本项）。计数器 `ledger_mt999_applies_total`。

Go: `ledger.ParseMT999` / `ledger.ApplyMT999` /
`ledger.GetMT999Received`。

### 贷款分期摊还表（预测性只读计算）

贷款的分期表用 `GenerateLoanAmortizationSchedule` 生成：本金（整型
cents）、年利率（基点，1200 = 12.00%）、期数、还款频率（月/季/
半年/年）→ 每期 interest / principal split 与剩余本金。表是预测，
不是记账：生成过程不碰账本状态、不记分录、不 bump version，实际
还款仍走 Post / transfer 入账——给借款人看分期表，绝不能因此凭空
产生一笔账。

语义：
- 与固定资产折旧摊销（LG-141）正交：折旧摊的是资产账面价值，本项
  摊的是贷款本金——同名不同账，代码不共享；与定期转账执行计划
  （schedule.go）正交：那是"到时执行哪些转账"，本项是"每期金额
  如何拆分"。
- 整数精确：全程不用 float64，单期利息为精确有理数
  `remaining * annualBps / (10000 * periodsPerYear)` 四舍五入到
  分（半值远离零）；等额本息的每期还款额由年金公式的精确有理值
  四舍五入得到，零利率时退化为 `round(本金/期数)`。
- 尾期 true-up：末期本金恒等于剩余本金，不用计算切片——本金列
  求和恒等于贷款本金、末期剩余恒为零；等额本金的每期本金切片
  向下取整，整除余数同样由末期 true-up 吸收（100 分分 3 期还
  33、33、34）。不做 true-up 的长周期表会在末期残留几分钱的
  欠/多还，本项从构造上杜绝。
- 门控 fail-closed：本金、期数、利率、频率、模式任一非法即拒绝；
  等额本息某期还款额若覆盖不了一期利息（表永远摊不完），拒绝
  而非输出本金为负的行。

Go: `ledger.GenerateLoanAmortizationSchedule` /
`ledger.LoanAmortizationTerms` / `ledger.LoanAmortizationSchedule` /
`ledger.LoanAmortizationPayment`。

### `GET /exports/accounting/xero` · `GET /exports/accounting/quickbooks` — 会计软件对接导出

日记账可以导出给外部会计软件，做账/报税/审计对账：
- `GET /exports/accounting/xero?account=` — Xero 银行对账 CSV：
  `Date,Amount,Payee,Description,Reference,CheckNumber`（Xero 官方
  bank statement 导入列集）；按账户导出，金额按账户视角带符号
  （入账正、出账负）。
- `GET /exports/accounting/quickbooks` — QuickBooks 总账 IIF：
  每笔分录一对 `TRNS`（借方）/`SPL`（贷方）+ `ENDTRNS`，制表符
  分隔，`DATE` 为 `MM/DD/YYYY`；`account` 可选过滤（两腿照常渲染，
  试算平衡）。

语义：
- 与 audit_export.go（审计链证据导出）、export.go（签名对账导出）
  正交：那两个面向审计方，这个面向会计系统；与支付通道导出
  （nacha/pain.001/pacs/MT103）正交：那些是资金 movement，这个是
  账簿 movement。
- 科目映射表可配：重复 `name=<账本账户>:<显示名>` 参数（如
  `name=saver:Savings+Account`），映射 Xero 的 payee 与 QuickBooks
  的 chart-of-accounts 科目名；未映射的账户渲染原始 ID。
- 单币种规则：两种格式都没有币种列——无 `currency` 过滤且账簿混币
  种时 fail-closed 拒绝（绝不静默折算）；`currency=EUR` 即按币种过滤。
- 多币种汇总行（`多币种汇总行`）：每币种借/贷合计 + 行数，走
  `X-Accounting-Summary` 响应头与 `AccountingExport.Summary` 返回，
  **不**写进导入文件（多余行会破坏 Xero/QuickBooks 导入）。
- 范围诚实：Xero 的税码列映射不在范围内（银行对账单格式本无税码
  列，发票/账单才有；文档注明，不伪造）；IIF 的制表符/换行/控制
  字符 fail-loud 拒绝（防 TSV 分帧破坏），Xero CSV 则按 RFC 4180
  引用转义。
- 经济日期：行日期取分录的 value date（LG-181），无则记账日期；
  `since`/`until`（RFC 3339，可选）同样按经济日期半开区间过滤。
- 只读：读锁快照、无 version bump、无记账、无审计链追加；重复导出
  字节一致。计数器 `ledger_xero_exports_total` /
  `ledger_quickbooks_exports_total`。

```bash
curl -s 'localhost:8080/exports/accounting/xero?account=saver&name=saver:Savings+Account' -o xero.csv
# 200 text/csv: Date,Amount,Payee,Description,Reference,CheckNumber
curl -s 'localhost:8080/exports/accounting/quickbooks?currency=USD' -o qb.iif
# 200 text/plain: !TRNS ... TRNS  GENERAL JOURNAL ... ENDTRNS
```

Go: `ledger.ExportAccounting` / `ledger.AccountingExportOptions` /
`ledger.AccountingExport`。

### `GET /exports/pacs009` — ISO 20022 pacs.009 银行间大额贷记转账导出

已过账的 transfer 可以用 ISO 20022 `pacs.009.001.06`
（`FinancialInstitutionCreditTransfer`）渲染银行间（FI-to-FI）大额贷记
转账报文：代理行/大额结算场景的资金划转。`GET
/exports/pacs009?transfer=` 按 transfer ID 定位主分录（payer = debtor
机构，payee = creditor 机构），`IntrBkSttlmAmt` 携带结算金额（币种 +
金额），`SttlmMtd` 携带结算方式，`DbtrAgt`/`CdtrAgt` 携带代理行链，
`ChrgsBr` 携带费用承担方。

与 fednow_pacs008（LG-163，即时支付客户转账）、gpi（LG-165，追踪）正交：
pacs.009 无客户腿、无 UETR——它是机构间的资金划拨。

语义：
- ledger 用账户建模 FI 对手方，没有 BIC 注册表，所以代理行走专有标识
  （`FinInstnId/Othr/Id` = 账户 ID），诚实映射、绝不编造 BIC；直接
  FI-to-FI 模型下 `Dbtr`/`DbtrAgt`/`InstgAgt` 收敛为 payer 账户、
  `CdtrAgt`/`Cdtr`/`InstdAgt` 收敛为 payee 账户，中介代理行链
  （`IntrmyAgt1..3`）不在范围内、永不输出。
- 结算方式（ISO 真实词汇，闭集校验）：`INDA`（instructed agent，默认，
  普通代理行借记/贷记）、`INGA`、`COVE`、`CLRG`；费用承担方（ISO 真实
  词汇，闭集校验）：`DEBT`（OUR）、`CRED`（BEN）、`SHAR`（SHA）、
  `SLEV`（按服务级别，默认）。
- `MsgId` 确定性：`<transfer ID>/ficdt`——导出不开记录，重复导出 MsgId
  不变。
- fail-closed：未知 transfer（`404`）、跨币种 transfer（`422`——主分录只
  记录了 payer 侧对 FX 清算账户的腿，渲染成单笔 FI 转账会 misstate 资金
  流向）、结算方式/费用承担方不在闭集（`400`）、缺 `transfer` 参数
  （`400`）。
- 只读：读锁快照、无 version bump、无记账、无审计链追加——与
  `ExportPacs004` 同契约。计数器 `ledger_pacs009_exports_total`。
- 业务用途码（LG-180）：transfer 携带 ISO 20022 purpose code 时
  （`Transfer.PurposeCode`），`CdtTrfTxInf` 渲染
  `<Purp><Cd>SALA</Cd></Purp>`；无码时 Purp 元素完全省略——wire
  与 purpose-code 引入前逐字节一致。

```bash
curl -s 'localhost:8080/exports/pacs009?transfer=tx-2026-1042' -o ficdt.xml
# 200 pacs.009.001.06: <FICdtTrf>/.../<MsgId>tx-2026-1042/ficdt</MsgId>/.../<SttlmMtd>INDA</SttlmMtd>/.../<ChrgsBr>SLEV</ChrgsBr>
curl -s 'localhost:8080/exports/pacs009?transfer=tx-2026-1042&sttlm_mtd=COVE&chrgs_br=DEBT' -o ficdt-cove.xml
```

Go: `ledger.ExportPacs009(transferID, ledger.Pacs009Options{SettlementMethod,
ChargesBearer})`。

### `POST /exports/pacs009/apply` — ISO 20022 pacs.009 银行间大额贷记转账入站

出站是我方发往代理行的 FI-to-FI 贷记（上节），入站是消费对方银行
发来的 FI-to-FI 贷记：对方银行的 `pacs.009.001.06`
（`FinancialInstitutionCreditTransfer`）到达本账本时，
`POST /exports/pacs009/apply` 以原始 XML 为 body 解析并记入账回执
（LG-418）。`ParsePacs009` 复用出站 wire struct 反向解析：
`GrpHdr/MsgId` 必填、`NbOfTxs` 须为 1（单 `CdtTrfTxInf`）、
`SttlmMtd` 须在 `INDA/INGA/COVE/CLRG` 闭集内、`ChrgsBr` 须在
`DEBT/CRED/SHAR/SLEV` 闭集内（与出站同一闭集）、`IntrBkSttlmAmt`
正数、`CdtrAgt`（`FinInstnId/Othr/Id` = 账户 ID）必填。

关联与记账（沿 LG-163 pacs.008 入账回执形态）：`EndToEndId`（再
`InstrId`）按 transfer/payout 幂等键关联既有指令——关联上者金额
币种须与原指令一致、`CdtrAgt` 须是原指令的账户之一；无关联者按
`CdtrAgt` 账户独立记贷方 receipt 分录（`CdtrAgt` 须是本账本内已
知账户）。回执分录借记 `CdtrAgt` 账户、贷记 pacs.009 结算账户
（`ledger.SetPacs009SettlementAccount` 配置，未配置时 fail-closed），
分录 ID 确定性 `pacs009/<endtoendid>`。只记资金分录与状态，不碰
FX：关联的原指令若为跨币种 transfer（主分录只记了 payer 侧对
FX 清算账户的腿）直接拒。pacs.009 无 UETR，关联不用 UETR、不推进
gpi track。

Fail-closed：解析拒绝（400：报文不合规、缺 `MsgId` /
`EndToEndId` / `CdtrAgt`、`NbOfTxs` 不为 1、金额非正、币种非法、
结算日格式错误、结算方式/费用承担方不在闭集）与未知 `CdtrAgt`
账户（404）、金额/币种/`CdtrAgt` 与原指令不符（422）均进 repair
queue（错误体带 `repair_id`）；跨币种原指令、未配置结算账户、
同一 `MsgId` 重用于另一笔转账（均为 422）不进 repair queue。
同一 `GrpHdr/MsgId` 重放回原收据（`duplicate` 置位），不重复记
账、不补审计事件；成功记账发 `pacs009_receipt_applied` 审计事件，
`ledger_pacs009_applies_total` 计数（含被拒的）。

```bash
curl -s -X POST localhost:8080/exports/pacs009/apply -H 'Content-Type: application/xml' --data-binary @ficdt-in.xml
# 200 {"applied":true,"entry_id":"pacs009/e2e-1","association":{"kind":"transfer","id":"tx-1",...},"transfer":{"msg_id":"m-1","end_to_end_id":"e2e-1","amount_cents":2500,...},"duplicate":false}
```

Go: `ledger.ParsePacs009(xml)`，`ledger.ApplyPacs009(transfer, actor)`。

### `GET /exports/pacs010` — ISO 20022 pacs.010 银行间直接扣款导出

pain.008（LG-166）把已记账的 mandate 扣款集合渲染为债权人发往其银行的
客户直接扣款发起报文，本节是它的银行间对应物：同一批已记账集合渲染为
ISO 20022 `pacs.010.001.02`（`FinancialInstitutionDirectDebit`）——债权人
银行发往债务人银行的银行间直接扣款，是真正在两家机构之间划拨资金的那
一跳。它与 pacs.009（LG-172，机构间贷记）互为镜像：pacs.009 是机构间
"推"（debtor 机构发起），pacs.010 是机构间"拉"（creditor 机构发起）。

报文：`GrpHdr`（`MsgId` 确定性 `pacs010-<mandate>-<窗口>-<分录>…`，
`NbOfTxs`/`CtrlSum`/`SttlmInf/SttlmMtd`）+ 每个已记账扣款一个
`CdtInstr`：`PmtId`（`InstrId`/`EndToEndId` 均为分录 ID，跨导出稳定，
债务人银行可去重）、`InstdAmt`、`ReqdColltnDt`（记账日期）、`Cdtr`
（mandate payee，发起机构）/`Dbtr`（mandate payer，被扣机构）及各自账
户 IBAN，`DrctDbtTx/MndtRltdInf` 携带 `MndtId` 与 `DtOfSgntr`
（mandate `ValidFrom` 日期，即债务人授权日）。代理行标识复用 pacs009
惯例：有注册 BIC 走 `FinInstnId/BIC`，否则 `FinInstnId/Othr/Id` = 账户
ID，绝不编造 BIC。

与 camt.054 借记通知的对账勾稽：`GET /mandates/{id}/pacs010/reconcile`
把本窗口的已记账集合按 `EndToEndId` 与已导入的 camt.054 借记/贷记通知
逐笔勾稽，逐笔报告 `notified`（银行已确认）/`pending`（仍在途），并给
出通知的 `ntfctn_id` 与三元匹配状态。pain.002 回答 pain.001 与
pain.008，不回答 pacs.010：命名 pacs.010 `MsgId` 的 pain.002 报文被
`ErrPain002ForeignMsgID` 显式拒绝（pain.008 自 LG-406 起走自己的回盘
路径，见上）。

```bash
curl -s 'localhost:8080/exports/pacs010?mandate=m-2026-042' -o fidbt.xml
# 200 pacs.010.001.02: <FIDrctDbt>/.../<MsgId>pacs010-…</MsgId>/.../<MndtId>m-2026-042</MndtId>
curl -s localhost:8080/mandates/m-2026-042/pacs010/reconcile  # {"notified":N,"pending":M,...}
```

Go: `ledger.ExportPacs010(mandateID, ledger.Pacs010ExportOptions{SettlementMethod, Since, Until})`，
`ledger.ReconcilePacs010(mandateID, ledger.Pacs010ReconOptions{Since, Until})`。
导出与对账均为只读（不 bump 版本、不写分录），但各 emits 一条审计事件
（`pacs010_exported` / `pacs010_reconciled`）。

### `POST /exports/pacs010/apply` — ISO 20022 pacs.010 银行间直接扣款入站

上节是债权人银行侧的出站指令，本节是它的债务人银行侧镜像：收到
对方债权人银行发来的 `pacs.010.001.02`（`FinancialInstitutionDirectDebit`）
机构间直接扣款指令后，核验 mandate 并记账。`ledger.ParsePacs010`
新建解析 struct（出站是 strings.Builder 渲染、无 wire struct 可反用）：
`GrpHdr`（`MsgId` / `NbOfTxs` / `CtrlSum` / `SttlmInf/SttlmMtd`）+
每个 `CdtInstr`：`PmtId` / `InstdAmt` / `ReqdColltnDt` /
`Cdtr` / `Dbtr` 及各自账户与代理行、`DrctDbtTx/MndtRltdInf`
（`MndtId` / `DtOfSgntr`）；`ledger.ApplyPacs010` 沿
`ProcessPacs008` 的逐笔形态把整批指令交给 `DebitWithMandate`
记账，分录取自 mandate 本身（借记 payee、贷记 payer），`EndToEndId`
同时是分录 ID 与幂等键。

集合日期：每笔的 `ReqdColltnDt` 是对方银行要求结算的日子，解析后
作为记账时间戳——mandate 有效期窗口与频率窗口都在这一天求值。
不写 `ReqdColltnDt` 的指令按收到当日记账；写错格式的日期是解析
拒绝，不猜。`SttlmMtd` 须在 INDA/INGA/COVE/CLRG 词表内（未写按
出站缺省 INDA）；`CtrlSum` 须与逐笔合计一致（缺失亦拒——无法核验
的批次不凭信任应用），`NbOfTxs` 写了就须与指令数一致。

Fail-closed：解析拒绝（400：报文不合规、缺 `MsgId` /
`EndToEndId` / `MndtId`、金额非正、币种非法、签名日或集合日格
式错误、结算方法在词表外、控制合计不符、无指令）；未知 mandate、
非 active mandate、集合日越出 `[ValidFrom, ValidUntil)`、金额超
`MaxAmountCents`、币种与 mandate 不符、同一频率窗口已用——均为逐
笔错误，记在该笔结果的 `error` 里并附 `pacs010_debit_rejected`
审计事件，不阻塞同批其余指令，整批仍答 200。重复 `MsgId` 重发
回原收据（`duplicate` 置位），不重复记账、不补审计事件；成功记
账发 `pacs010_debit_applied` 审计事件，`ledger_pacs010_applies_total`
计数（含被拒的报文）。

pacs.010 不走 pain.002：命名 pacs.010 `MsgId` 的 pain.002 报文被
`ErrPain002ForeignMsgID` 显式拒绝（LG-406），本端点本身即债务人
银行侧的扣款处理口。

```bash
curl -s -X POST localhost:8080/exports/pacs010/apply -H 'Content-Type: application/xml' --data-binary @fidbt-in.xml
# 200 {"msg_id":"pacs010-in-1","results":[{"end_to_end_id":"e2e-1","mandate_id":"m-sub","amount_cents":1200,"currency":"USD","entry_id":"e2e-1","duplicate":false}]}
```

Go: `ledger.ParsePacs010(xml)`，`ledger.ApplyPacs010(doc, actor)`。

### `GET /exports/pacs003` — ISO 20022 pacs.003 银行间客户直接扣款导出

pacs.010（LG-190）是机构间的直接扣款，本节是它的客户对应物：已过账
的 transfer 渲染为 ISO 20022 `pacs.003.001.08`
（`FIToFICstmrDrctDbt`）——债权人银行发往债务人银行的客户直接扣款指
令，凭 mandate 从债务人账户"拉"款。它与 pacs.008（LG-176，客户贷记
"推"）方向相反，与 pacs.010（机构间"拉"）的区别在于被扣方是客户而
非机构。

报文：`GrpHdr`（`MsgId` 确定性 `<transfer>/drctdbt`，`NbOfTxs`，
`InitgPty` = 债权人银行）+ 一个 `DrctDbtTxInf`：`PmtId`
（`InstrId`/`EndToEndId`/`TxId` 均为 transfer ID，跨导出稳定）、
`InstdAmt`（transfer 金额与币种）、`DrctDbtTx/MndtRltdInf`
（`MndtId` 必填、`DtOfSgntr` 可选）、`CdtrSchmeId`（可选）、
`CdtrAgt`/`Cdtr`/`CdtrAcct`（transfer 收款方）与
`DbtrAgt`/`Dbtr`/`DbtrAcct`（transfer 付款方）。代理行标识复用
pacs009 惯例：`FinInstnId/Othr/Id` = 调用方提供的代理行 reference，
绝不编造 BIC；客户方以账户 ID 专有标识（`Id/PrvtId/Othr/Id`），
`Nm` 仅在调用方提供时出现。

Fail-closed：未知 transfer（404）、跨币种 transfer（422）、缺债务人
代理行 / 缺债权人代理行 / 缺 mandate ID / mandate 签名日期格式错误
（均为 400）——账本没有代理行注册表与 mandate 注册表可供推导，宁可
拒绝也不编造指令。导出只读（不 bump 版本、不写分录），
`ledger_pacs003_exports_total` 计数。

```bash
curl -s 'localhost:8080/exports/pacs003?transfer=tx-2026-1042&dbtr_agt=BANKDEBB&cdtr_agt=BANKCRED&mndt_id=MNDT-2026-001&mndt_dt=2026-01-15' -o drctdbt.xml
# 200 pacs.003.001.08: <FIToFICstmrDrctDbt>/.../<MsgId>tx-2026-1042/drctdbt</MsgId>/.../<MndtId>MNDT-2026-001</MndtId>
```

Go: `ledger.ExportPacs003(transferID, ledger.Pacs003Options{DebtorAgent, CreditorAgent, MandateID, MandateSignatureDate, DebtorName, CreditorName, CreditorSchemeID})`；入站解析与应用为 `ledger.ParsePacs003` / `ledger.ApplyPacs003`。

### `POST /exports/pacs003/apply` — ISO 20022 pacs.003 银行间客户直接扣款入站

上节是债权人银行侧的出站指令，本节是它的债务人银行侧镜像：收到
对方银行发来的 `pacs.003.001.08`（`FIToFICstmrDrctDbt`）直接扣款
指令后，核验 mandate 并记账。`ledger.ParsePacs003` 复用出站的 wire
struct 方向反读（`GrpHdr` + 一个 `DrctDbtTxInf`：`PmtId` /
`InstdAmt` / `DrctDbtTx/MndtRltdInf/MndtId` / `Cdtr` / `Dbtr` /
两 agent）；`ledger.ApplyPacs003` 把指令交给 `DebitWithMandate`
记账，分录取自 mandate 本身（借记 payee、贷记 payer），`EndToEndId`
同时是分录 ID 与幂等键。

集合日期：pacs.003.001.08 没有 `ReqdColltnDt` 元素（那是 pain.008
`PmtInf` 的）；对方银行要求结算的日子是 `GrpHdr/IntrBkSttlmDt`，
解析后作为记账时间戳——mandate 有效期窗口与频率窗口都在这一天
求值。不写 `IntrBkSttlmDt` 的指令按收到当日记账；写错格式的日期
是解析拒绝，不猜。

Fail-closed：解析拒绝（400：报文不合规、缺 `MsgId` /
`EndToEndId` / `MndtId`、金额非正、币种非法、签名日或结算日格
式错误）；未知 mandate（404，绝不自动建 mandate）；非 active
mandate、集合日越出 `[ValidFrom, ValidUntil)`、金额超
`MaxAmountCents`、币种与 mandate 不符、同一频率窗口已用（均为
422）。重复 `MsgId` 重发回原收据（`duplicate` 置位），不重复记
账、不补审计事件；成功记账发 `pacs003_debit_applied` 审计事件，
`ledger_pacs003_applies_total` 计数（含被拒的）。

```bash
curl -s -X POST localhost:8080/exports/pacs003/apply -H 'Content-Type: application/xml' --data-binary @drctdbt-in.xml
# 200 {"mandate_id":"m-sub","entry":{"id":"e2e-1","debit_account":"merchant","credit_account":"cust","amount_cents":1200,...},"duplicate":false}
```

Go: `ledger.ParsePacs003(xml)`，`ledger.ApplyPacs003(debit, actor)`。

### `GET /exports/pacs008` — ISO 20022 pacs.008 即时客户贷记出站报文导出

入站 pacs.008（LG-163）是银行转发的客户贷记通知，本节是它的出站
兄弟：payout 指令渲染为 ISO 20022 `pacs.008.001.08`
（`FIToFICstmrCdtTrf`）——FedNow 网络上的即时客户贷记转账。`GET
/exports/pacs008?payout=` 按 payout ID 定位指令，`EndToEndId` 复用
transfer 幂等键（为空时退回 payout ID），`UETR` 关联 gpi 追踪记录
（LG-165），`MsgId` 确定性 `<payout>/pacs008`。

语义：
- 金额/币种/收付方代理行映射复用 pacs009（LG-172）惯例：代理行走
  `FinInstnId/Othr/Id` = 账户 ID 专有标识，绝不编造 BIC；
  `IntrBkSttlmAmt` 币种属性 + 金额，`SttlmMtd=INDA`。
- 只读：读锁快照、不 bump version、不 append 链、不追加审计——与
  `ExportPacs009` 同契约。唯一副作用是计数器
  `ledger_pacs008_exports_total`（/metrics 镜像，ledger 是 source
  of truth）。
- fail-closed：未知 payout（`404`）、指令无 gpi 追踪记录（`422`——
  没有 UETR 的 pacs.008 不是完整的网络报文）、非 USD（`422`——FedNow
  只结算美元）、非正金额（`422`）、缺 `payout` 参数（`400`）。
- 与入站解析（`ParsePacs008`/`ProcessPacs008`，LG-163）正交（本项为
  出站生成）：导出的 XML 可被入站解析器原样读回（round-trip）。
- 业务用途码（LG-180）：payout 携带 ISO 20022 purpose code 时
  （`PayoutInstruction.PurposeCode`），`CdtTrfTxInf` 渲染
  `<Purp><Cd>SUPP</Cd></Purp>`；无码时 Purp 元素完全省略。

```bash
curl -s 'localhost:8080/exports/pacs008?payout=po-2026-1042' -o cstmr.xml
# 200 pacs.008.001.08: <FIToFICstmrCdtTrf>/.../<MsgId>po-2026-1042/pacs008</MsgId>/.../<UETR>...</UETR>/.../<EndToEndId>idem-po-2026-1042</EndToEndId>
```

Go: `ledger.ExportPacs008(payoutID)`。

### ISO 20022 purpose codes (业务用途码)

`POST /entries`、`POST /transfers`、`POST /payouts` 接受 ISO 20022
`ExternalPurpose1Code` 业务用途码（`purpose_code` 字段）：`SALA`（工资）、
`GDDS`（货款）、`SUPP`（供应商）、`PENS`（养老金）、`DIVI`（分红）、
`TAXS`（税款）、`RENT`（租金）、`LOAN`（贷款）等 23 个策展子集
（见 `ledger.AdmittedPurposeCodes()`）——全是 ISO 20022 真实条目，
闭集校验、绝不编造。

语义：
- 空码 = "未声明用途"：行为与从前完全一致（omitempty，无 Purp
  元素、无对账行）。
- 非法码 fail-closed：`422` + `ledger.ErrInvalidPurposeCode`——
  校验发生在记账之前（Post/PostTransfer/CreatePayout），大小写敏感、
  精确匹配；近似码（`sala`、`SALA `）一律拒绝。
- transfer 的码盖在主分录上（fee 腿不带；跨币种 transfer 盖在
  `/fx` 源币种腿上，mirror memo 惯例）；payout 的码盖在指令上。
- 审计链覆盖：purpose code 进链哈希（无码条目跳过该节，与
  purpose-code 引入前的链逐字节兼容）；快照携带；`GET /entries`
  回显。
- 日终对账披露：`POST /reconcile` 报告新增 `purpose_code_totals`
  ——按（用途码，币种）汇总借/贷方金额与分录数，合规侧直接看到
  "工资发了多少、货款付了多少"。
- 出线映射：`GET /exports/pacs009`（transfer 主分录）与
  `GET /exports/pacs008`（payout 指令）在 `CdtTrfTxInf` 渲染
  `<Purp><Cd>`。
- 指标：`GET /metrics` 的 `ledger_purpose_code_rejections_total`。

```bash
# 工资发放：transfer 声明 SALA。
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"payroll-oct","from_account":"corp","to_account":"alice","amount_cents":2500000,"currency":"USD","purpose_code":"SALA"}'
# 201；主分录 purpose_code=SALA；对账报告 purpose_code_totals 出现 SALA/USD 行。

# 非法码：422。
curl -s -X POST localhost:8080/transfers \
  -d '{"transfer_id":"x","from_account":"corp","to_account":"alice","amount_cents":1,"currency":"USD","purpose_code":"BOGUS"}' -w '\n%{http_code}\n'
# {"error":"ledger: invalid ISO 20022 purpose code: \"BOGUS\""} / 422
```

Go: `ledger.IsValidPurposeCode(code)`、`ledger.AdmittedPurposeCodes()`、
`ledger.LookupPurposeCode(code)`。

### Value dating / 起息日 (`POST /entries` 的 `value_date`)

每笔分录有两个日期：**记账日**（booking date，`created_at`，分录
何时落账）与**起息日**（value date，资金何时真正移动、利息从何日
起算）。`POST /entries` 与 `POST /entries/batch` 接受可选的
`value_date`（RFC 3339；缺省 = 记账日）与 `value_date_convention`
（营业日惯例）：

- 空 value date = 记账日：行为与从前完全一致（omitempty，不进链）。
- 营业日惯例（复用 LG-95 假日日历，日历只提供日期、落账语义在
  本项）：`following` 把落在周末/假日的起息日顺延到下一个营业日，
  `preceding` 回溯到上一个营业日；空 = `none`，不做调整。惯例不配
  value date 是调用方 bug，fail-closed（`422`）。
- 起息窗口：起息日相对记账日的前后偏移不得超过账本的起息窗口，
  默认前后各 30 天（`ledger.WithValueDateWindow` /
  `ledger.SetValueDateWindow` 可调；0 表示该侧钉死在记账日）。
  超窗 fail-closed：`422` + `ledger.ErrValueDateOutOfWindow`，
  记账前拒绝——无分录、无链节、无版本号推进。
- 审计链覆盖：起息日进链哈希，链节同时记录记账日与起息日双日期
  （booking/value 双日期可稽）；起息日等于记账日的分录跳过该节，
  与 value-date 引入前的链逐字节兼容。快照携带起息日与窗口配置；
  `GET /entries` 回显；dry-run 腿回显将要落账的起息日。
- 计息锚定：`AccruedTotal` 的窗口按起息日（`EffectiveValueDate`）
  而非记账日过滤——利息从起息日开始算。`AccrueInterestWithValueDate`
  / `AccrueFeeWithValueDate` 为计提分录携带显式起息日（窗口 +
  惯例同样 fail-closed）；分录的幂等 ID 仍锚定记账日，同日重跑是
  replay，不重复计提。
- 指标：`GET /metrics` 的 `ledger_value_date_rejections_total`。

```bash
# 起息日落在周六 + following：落账为下周一。
curl -s -X POST localhost:8080/entries \
  -d '{"debit_account":"cash","credit_account":"equity","amount_cents":1000,"currency":"USD","value_date":"2026-10-24T12:00:00Z","value_date_convention":"following"}'
# 201；entry.value_date = "2026-10-26T12:00:00Z"（周一）。

# 起息日超窗 60 天：422，fail-closed。
curl -s -X POST localhost:8080/entries \
  -d '{"debit_account":"cash","credit_account":"equity","amount_cents":1000,"currency":"USD","value_date":"2026-12-22T12:00:00Z"}' -w '\n%{http_code}\n'
# {"error":"ledger: value date outside the allowed window from the booking date: ..."} / 422
```

Go: `ledger.ValueDateConvention`（`ValueDateConventionNone` /
`Following` / `Preceding`）、`ledger.JournalEntry.EffectiveValueDate()`、
`ledger.SetValueDateWindow(ahead, back)`。

### `GET /exports/camt052` — ISO 20022 camt.052 日间账户报告导出

camt.053（LG-158）是日终对账单，camt.052（LG-170）是它的日间
兄弟：同一个账户在 intraday 切片 `[since, until)` 内的分录渲染为
`camt.052.001.02`（`BankToCustomerAccountReport`）——`Ntry` 行是
窗口内的 journal 分录（pending-review 行除外：它们从未触碰余额，
camt.053 同规则），外加每币种两条余额快照：`OPBD`（窗口开启前
一刻的 booked balance）和 `CLBD`（窗口关闭前一刻）。

语义：
- 与 camt.053 导入/导出（LG-103/LG-158）同款往返：camt.053 是日终
  statement 往返（导入解析 ↔ 导出渲染），camt.052 也是导入解析 ↔
  导出渲染（LG-408）——只不过它回答的是日间切片"现在账上多少钱"，
  而不是一整天的对账单。
- 恒等式：`CLBD == OPBD + 窗口内分录净额`（每币种），测试钉死；
  自转账净零、负余额渲染为 `DBIT` + 绝对金额。
- `RenderCAMT052Report` 直接渲染时接受全部七型余额（`OPBD`/
  `CLBD`/`ITBD`/`ITAV`/`FWAV`/`CLAV`/`PRCD`，LG-508）：`INFO`/
  `XPCD`/未知型拒绝，坏币种/缺日期拒绝；去重规则与导入一致
  （`OPBD`/`CLBD`/`PRCD`/`CLAV` 每币种一个，`ITBD`/`ITAV`/`FWAV`
  每币种每瞬时一个），故渲染出的文档总能经 `ParseCAMT052` 重解析。
  `ExportCAMT052` 仍只附 `OPBD`/`CLBD` 对。
- `account`/`rpt_id`/`since`/`until` 必填（RFC 3339），`currency`
  可选过滤单币种，`msg_id` 缺省回退 `rpt_id`；账户级外部映射
  （camt053 IBAN 映射）同样适用。未知账户导出合法空报告
  （银行也会发空的日间报告）。
- 只读：读锁快照、无 version bump、无记账、无审计链追加——与
  `ExportCAMT053` 同契约。计数器 `ledger_camt052_exports_total`。

```bash
curl -s 'localhost:8080/exports/camt052?account=ops&rpt_id=RPT-1&since=2026-10-22T09:00:00Z&until=2026-10-23T09:00:00Z' -o intraday.xml
# 200 camt.052.001.02: <BkToCstmrAcctRpt>/<Rpt>/.../<Cd>OPBD</Cd>/<Amt Ccy="USD">150.00</Amt>
```

Go: `ledger.ExportCAMT052` / `ledger.RenderCAMT052Report`。

### `POST /camt052/import` — ISO 20022 camt.052 日间账户报告导入勾对

导出的逆操作（LG-408）：银行发来的 `camt.052.001.02`
（`BankToCustomerAccountReport`）回盘解析为 `Ntry` 预发分录 +
`OPBD`/`CLBD` 余额快照（LG-499 起亦含 `ITBD`/`ITAV` 期中快照，LG-502 起亦含 `FWAV`/`CLAV` 可用快照），
逐笔与账本勾对后返回 pre-posting 报告。
`POST /camt052/import`（JSON body
`{"account": "<the report account>", "camt052": "<Document>...</Document>"}`）
以 `ledger.ParseCAMT052` 解析（`BkToCstmrAcctRpt` + `Rpt` + `Bal` +
`Ntry`，与 `RenderCAMT052Report` 互为逆操作；命名空间容忍）、
以 `ledger.ImportCAMT052` 勾对：

- **逐笔三态**：与 camt.053 导入共用 `matchStatementCandidatesLocked`
  匹配器——恰一候选为 `matched`、多候选为 `mismatched`、无候选为
  `unmatched`（默认 ±24h 窗口，`CAMT053ImportOptions.MatchWindow`
  可调）；每笔附 `DraftEntry`（`camt053/<rptID>/<seq>`），供复核后
  入账。
- **余额随报告返回**：`balances` 字段原样带回报告里的全部 `OPBD`/
  `CLBD` 快照（每币种一对），LG-499 起亦带回 `ITBD`/`ITAV` 期中快照
  （每币种可多条、各有自己的 `Bal` 时刻），LG-502 起亦带回 `FWAV`/
  `CLAV` 可用快照（`CLAV` 每币种一个、`FWAV` 每币种可多条、各有自己
  的 `Bal` 时刻）；每条 `OPBD`/`CLBD` 与账本在同一时刻折出的余额比对
  （LG-496：`OPBD` 期初也比对，`At` 为窗口起点 `Since`；`OPBD` 不符
  排在 `CLBD` 之前），`ITBD`/`ITAV` 各在自己的 `Bal` 时刻比对、排在
  `OPBD`/`CLBD` 之后、按文档顺序，`FWAV`/`CLAV` 各在自己的 `Bal` 时刻
  比对、排在 `ITBD`/`ITAV` 之后、按文档顺序，不一致只进
  `balance_mismatches` 报告、不 fail-closed——import 只做证据、不动账；
  可用与已登账余额在有冻结或授信时本就可能不同，`FWAV`/`CLAV` 的缺口
  是证据、不是定论。
- 报告账户与目标账户不匹配、零 `Ntry` 文档、畸形文档均为 `400`；
  同一文档重导返回原报告且 `duplicate=true`（SHA-256 登记，
  快照往返保留，去重登记与 camt.053 同制）。
- 只读：不记账、不动 journal、不 bump version——与 `ImportCAMT053`
  同契约。计数器 `ledger_camt052_imports_total`。

```bash
curl -s -X POST localhost:8080/camt052/import \
  -d '{"account":"ops","camt052":"<Document xmlns=\"urn:iso:std:iso:20022:tech:xsd:camt.052.001.02\">...</Document>"}'
# 200 {"matched":1,"unmatched":1,"balances":[{"Type":"OPBD",...},{"Type":"CLBD",...}],...}
```

Go: `ledger.ParseCAMT052` / `ledger.ImportCAMT052`。

### `POST /ofx/import` — OFX 2.x statement import to pre-posting drafts

The inverse of the export above: it parses an OFX 2.x bank statement
(SGML or XML body style, with or without the SGML header block) and
returns a **pre-posting report** — every statement line as a
`DraftEntry` the operator reviews, matched against the account's
journaled rows. Go: `ledger.ParseOFX` / `ledger.ImportOFX`.

```bash
curl -s -X POST localhost:8080/ofx/import \
  -H 'Content-Type: application/json' \
  -d '{"account":"cash","ofx":"<OFX>...</OFX>"}'
# 200 {"document_sha256":"…","account":"cash",
#      "items":[{"transaction":{...,"direction":"in","amount_cents":15000,...},
#                "draft":{"id":"ofx/stmt-1","debit_account":"cash","amount_cents":15000,...},
#                "status":"matched","matched_entry_id":"e1"}, ...],
#      "matched":1,"mismatched":0,"unmatched":2,"duplicate":false}
```

Semantics, stated so operators can trust them:

- **Nothing is posted.** The import writes no journal rows, enters no
  hash chain, and bumps no version — booking external money movement is
  an operator decision; the report only says what the statement claims
  and what the ledger already has.
- Direction mirrors the export: `CREDIT` (positive) means the account
  was the debit leg — money in (`"direction":"in"`); `DEBIT` (negative)
  means it was the credit leg — money out. Amounts parse as exact
  decimals to cents, no floats; `DTPOSTED` accepts `YYYYMMDDHHMMSS` and
  `YYYYMMDD`.
- **Matching** — a journaled row is a candidate for a statement line
  when it is effective (pending-review rows are excluded, like the
  exporter), carries the same currency, has equal `|amount|`, and its
  `CreatedAt` falls within the match window of `DTPOSTED` (default
  ±24h, revisable live in place via
  `ledger.SetStatementMatchWindow` — audited as
  `statement_match_window_revised` — so the HTTP import, which
  always imports with empty options, follows the revised default;
  an explicit per-import window still wins). Exactly one candidate is
  `matched`; several is `mismatched`; none is `unmatched`.
- **Closing balance** — every segment's `LEDGERBAL` is compared with
  the ledger folded at its `DTASOF`, in the segment's own currency
  (a multi-currency statement compares each segment separately), and
  a disagreement lands in `balance_mismatches` (`reported_cents` vs
  `ledger_cents`, `at` the `DTASOF`) — never fail-closed, and a row
  posted after `DTASOF` never counts toward the fold. Line-level
  matching only proves line-level agreement; the closing balance
  pins the break to the cumulative value. A segment without a
  `LEDGERBAL` imports exactly as before.
- **Idempotency** — the ledger keeps every import report keyed by the
  document's SHA-256. Re-importing the same document returns the
  original report with `duplicate:true`; a re-uploaded statement never
  double-counts. The registry survives disaster-recovery snapshots.
- A statement naming a different account than the import target, a
  malformed document, a missing account, or an empty document is a
  `400`. There is no special auth, like the export endpoint.
  `GET /metrics` counts imports as `ledger_ofx_imports_total`.

### `POST /camt053/import` — ISO 20022 camt.053 statement import

The camt.053 counterpart of the OFX import above: it parses an ISO
20022 `BankToCustomerStatement` document (any `camt.053.001.xx`
namespace version) and returns the same kind of **pre-posting
report** — every `Ntry` entry as a `DraftEntry` the operator reviews,
matched against the account's journaled rows with the same rule (one
matcher serves both formats). Go: `ledger.ParseCAMT053` /
`ledger.ImportCAMT053`.

```bash
curl -s -X POST localhost:8080/camt053/import \
  -H 'Content-Type: application/json' \
  -d '{"account":"DE89370400440532013000","camt053":"<Document>...</Document>"}'
# 200 {"document_sha256":"…","account":"DE89370400440532013000",
#      "items":[{"transaction":{...,"direction":"in","amount_cents":25000,...},
#                "draft":{"id":"camt053/STMT-2026-10/1","debit_account":"DE89370400440532013000",...},
#                "status":"matched","matched_entry_id":"e1"}, ...],
#      "matched":1,"mismatched":0,"unmatched":2,"duplicate":false}
```

Semantics:

- **Nothing is posted.** Same draft-only contract as the OFX import —
  no journal rows, no hash chain, no version bump.
- **Direction** comes from `CdtDbtInd`: `CRDT` means the account was the
  debit leg — money in (`"direction":"in"`); `DBIT` means it was the
  credit leg — money out. Amounts parse as exact decimals to cents, no
  floats; the booking date reads `BookgDt/Dt` (else `BookgDt/DtTm`,
  else the value date), normalized to UTC. Multi-currency statements
  match per entry currency — the matcher isolates currencies, it never
  converts.
- **Matching** — same rule as OFX: effective rows only, same currency,
  equal `|amount|`, `CreatedAt` within ±24h of the booking date.
- **Balances** — every `Bal` snapshot the statement carries (`OPBD`
  opening, `CLBD` closing; one pair per currency) is compared with
  the ledger balance folded at the same instant, and any disagreement
  lands in `balance_mismatches` (reported only, never fail-closed);
  a statement without `Bal` blocks imports exactly as before.
  Intraday snapshots ride along too (LG-498): `ITBD` (interim
  booked) and `ITAV` (interim available) are accepted — several per
  currency, one per instant — and each is compared with the ledger
  fold at its own `Dt`/`DtTm`, a gap landing in `balance_mismatches`
  stamped at that instant, after the `OPBD`/`CLBD` gaps. Available
  snapshots ride along too (LG-501): `FWAV` (forward available) and
  `CLAV` (closing available) are accepted — `CLAV` one per currency,
  `FWAV` several per currency, one per instant — and each is compared
  with the ledger fold at its own instant, after the `ITBD`/`ITAV`
  gaps; a gap is evidence, not a verdict, since available and booked
  balances may legitimately differ when holds or credit lines exist.
  The previously closed snapshot rides along too (LG-503): `PRCD`
  (previously closed booked) is accepted — one per currency, like
  `OPBD`/`CLBD` — and compared with the ledger fold at its own
  instant, right after the `OPBD`/`CLBD` gaps; it carries exactly the
  `OPBD` booked semantics, so a gap is the same kind of evidence. A
  bank that re-issues a statement or opens a new period stamps `PRCD`
  instead of `OPBD` as the opening anchor; a statement carrying both
  anchors both, in that order.
- **Idempotency** — the ledger keeps every import report keyed by the
  document's SHA-256; a re-upload returns the original report with
  `duplicate:true`. The registry survives disaster-recovery snapshots.
- A statement naming a different account than the import target, an
  entry missing its amount/currency/booking date, a malformed
  document, a missing account, or an empty document is a `400`. There
  is no special auth, like the export endpoint.
  `GET /metrics` counts imports as `ledger_camt053_imports_total`.

### `POST /camt054/import` — ISO 20022 camt.054 debit/credit notification import

The camt.053 import matches statements against journal rows; camt.054
matches *notifications* against outstanding **transfers and payouts**
— orthogonal by design. A `BkToCstmrDbtCdtNtfctn` document carries
individual `Ntry` debit/credit notifications (what the bank just
did), and this endpoint answers the operator's question: *which of my
outstanding items did this notification confirm?*

`POST /camt054/import` (JSON body
`{"account": "<the notification account>", "camt054": "<Document>...</Document>"}`)
parses with `ledger.ParseCAMT054` — namespace-tolerant across
`camt.054.001.xx` revisions, one notification per `Ntry`; a malformed
document, a missing account, or a document naming a different account
is a `400`. Each notification is then triple-matched with
`ledger.ImportCAMT054`:

- **Candidates** are named by the notification's `EndToEndId` via
  the shared idempotency-key convention (payout by ID, payout by
  idempotency key, transfer by idempotency key, transfer by ID — the
  same `EndToEndId` the pain.001 export stamps);
- a candidate **matches** when its amount equals the notification's
  (exact cents, no conversion), its currency equals, and its
  creation is within the match window (default ±24h, configurable
  per import — and revisable live in place via
  `ledger.SetStatementMatchWindow`, audited as
  `statement_match_window_revised`, which governs every import
  that leaves the window unset) of the notification's booking date;
- several outstanding items under one `EndToEndId` is
  `mismatched` with reason `amount_mismatch`, `currency_mismatch`,
  or `date_out_of_window`; no candidate is `unmatched`.

A matched notification advances its outstanding item's
reconciliation status from outstanding to reconciled (recorded in
the match registry and the hash-chained `camt054_reconciled` audit
event). Deliberately nothing else: no money moves and no payout
lifecycle transition happens — the operator settles via
`POST /payouts/{id}/settle`. The ledger keeps every import report
keyed by the document's SHA-256; a re-upload returns the original
report with `duplicate:true`.

```bash
curl -s -X POST localhost:8080/camt054/import \
  -H 'Content-Type: application/json' \
  -d '{"account":"acct-notify","camt054":"<Document>...</Document>"}'
# 200 {"document_sha256":"…","account":"acct-notify",
#      "items":[{"notification":{...,"direction":"in","amount_cents":50000,...},
#                "status":"matched","matched_kind":"transfer",
#                "matched_id":"xfer-1"}, ...],
#      "matched":1,"mismatched":0,"unmatched":0,"duplicate":false}
```

`GET /metrics` counts imports as `ledger_camt054_imports_total`.
Go: `ledger.ParseCAMT054` / `ledger.ImportCAMT054`.

### Nostro/vostro correspondent reconciliation (`GET /nostro-accounts/{account}/match`; Go: `ledger.MatchNostro`)

The camt.053/camt.054 imports above match **customer** statements
against the books; this matches **correspondent-bank** statements
against the books — orthogonal by design (same `StatementLine` type,
nothing else shared).

A nostro account is our money at a correspondent bank, a vostro
account their money with us:

```go
l.RegisterNostroAccount("nostro-usd", "CHASE", ledger.NostroKindNostro)
// 期望行：camt.053 入站行经 ledger.NewStatementLineFromCAMT053 归一化，
// 或手写 StatementLine（camt.052 行亦可经 POST /camt052/import 回盘勾对，LG-408）
l.RecordNostroExpectations("nostro-usd", lines)
rep, _ := l.MatchNostro("nostro-usd", time.Now().UTC(), ledger.NostroMatchOptions{})
```

Every expected (correspondent) line is claimed against an effective
journaled row on the nostro account, and every journaled row against
an expected line. Identity (external reference — the journal's
`ExternalRef` is unique per ledger) wins over fuzzy amount/date
candidates; direction is pinned account-centrically (`in` = the
account was the debit leg). The remainder is the break list:

| break | 含义 |
|---|---|
| `expected_unreached` | 对手方有这笔，账上没记（在途/漏记） |
| `actual_unreported` | 账上记了，对手方没报（对账单滞后/未释放） |
| `amount_mismatch` | 身份一致、金额超容差 |

每条 break 按发生时间做账龄（`age_days` + `age_bucket`：
`0-1d` / `2-7d` / `8-30d` / `>30d`）。`Reconcile` 报告聚合所有
nostro 账户的 breaks 为 `nostro_breaks`（无 nostro 账户时该节缺省，
报告形状不变）。One account's registration plus its full match
report (expected/actual/matched counts and the three break kinds
with aging) reads back over HTTP at
`GET /nostro-accounts/{account}/match` — optional
`?tolerance_cents=` (non-negative) and `?window=72h` tune the match,
invalid values are a 400, an unregistered account a 404; registration
and expectation recording stay on the Go API. 匹配是纯查询：不 bump
version、不记账、不写审计；
注册与期望录入各记一条哈希链审计事件（`nostro_account_registered`
/ `nostro_expectations_recorded`）。

### camt.053 statement export (Go: `ledger.ExportCAMT053`)

The inverse of the import above: it renders the account's effective
journal rows as an ISO 20022 `camt.053.001.02`
`BankToCustomerStatement` document — one `Stmt` block, one `Ntry` per
entry — for the bank, the auditor, or any camt.053 reader. HTTP
export: `GET /exports/camt053?account=…&stmt_id=…` (`msg_id`
optional, defaults to `stmt_id`; `currency` and `since`/`until`
optional, RFC 3339 half-open window). An unknown account exports a
valid empty statement (banks do send those); pending-review rows
never appear. Go-only builder underneath: `ledger.ExportCAMT053` /
`ledger.RenderCAMT053Statement`.

```go
doc, err := l.ExportCAMT053(ledger.CAMT053ExportOptions{
    Account: "DE89370400440532013000", StmtID: "STMT-2026-10",
    Since: start, Until: end, // half-open [Since, Until); Currency optional
})
// doc is a namespaced camt.053.001.02 XML document.
```

Semantics:

- **Round-trip** — the document carries exactly what
  `ledger.ParseCAMT053` reads back: `Stmt/Id`, `Acct/Id/Othr/Id`,
  `Amt`+`Ccy`, `CdtDbtInd`, the booking date as `BookgDt/DtTm` (UTC,
  full RFC 3339 so the instant survives), `Refs/EndToEndId`, and the
  remittance text. `ParseCAMT053(ExportCAMT053(...))` returns the same
  transactions.
- **Direction** — account-centric like the importer: the account as
  the debit leg reads `CRDT` (money in), as the credit leg `DBIT`
  (money out); amounts are absolute, the sign lives in the indicator.
- **Entry refs carry the idempotency key** — `Refs/EndToEndId` is the
  entry's idempotency key (the entry ID when the row has none), so the
  bank's references trace back to ledger rows.
- **Read-only** — same contract as `GenerateStatement`/`ExportOFX`:
  read lock held throughout, no journal rows, no hash chain, no
  version bump. Pending-review rows are excluded (they never touched
  balances); re-export after approval.
- **Account naming** — `Stmt/Acct` names the external identifier
  mapped under the `camt053` system when one exists (usually the IBAN
  the bank expects; see `SetExternalMapping`), else the internal
  account ID.
- An account with no rows in the window exports a valid empty
  statement. Asymmetry, documented: `ParseCAMT053` rejects documents
  with zero entries, so an empty export does not re-parse — the
  exporter is honest about the window, the parser is strict about
  importing only real statements.

### camt.060 account reporting request export (Go: `ledger.ExportCAMT060`)

The request side of the camt.052/053/054 family above (LG-400):
where those exports *render* the reports the ledger already holds,
this one *asks* the account servicing institution to send one — an
ISO 20022 `camt.060.001.03` `AccountReportingRequest` naming the
account by its registered IBAN and, when given, the reporting period
(`since`/`until`, RFC 3339 half-open window). The bank answers with a
camt.052, camt.053, or camt.054 according to the standing agreement;
the request itself names no report type, so it never invents a
preference the operator did not state. HTTP export: `GET
/exports/camt060?account=…` (`since`/`until` optional). `GrpHdr`
carries a deterministic `MsgId` (`camt060-<account>-<from>-<to>`,
zero bounds as `0`) and the `RptgReq/Id` repeats it; `RptgPrd/FrToDt`
appears only when a window is given.

Semantics:

- **Request vs report** — camt.053/052/054 are the reports
  themselves; camt.060 is the ask that brings one back. Inbound
  (LG-510): a customer-sent camt.060 lands through `POST
  /exports/camt060/apply` — parsed (`ledger.ParseCAMT060`),
  resolved to the account by its IBAN, and registered under its
  `GrpHdr` MsgId with a `camt060_request_received` audit event
  carrying the MsgId and the window. Registering is not answering:
  no report is generated here — the reply is `POST
  /exports/camt060/fulfill` (LG-512), which renders the requested
  window through `ExportCAMT052`. No automatic re-request
  scheduling is attached: the operator asks when they want a
  report.
- **Fulfillment** (LG-512) — `POST /exports/camt060/fulfill`
  answers a registered request with a camt.052 intraday report over
  the requested window (unbounded when the request named no window:
  the whole history the ledger holds; an open-ended window runs to
  now). The response is the fulfillment record — MsgId, RequestID,
  account, the report's SHA-256 digest, its length, and the
  fulfillment time — not the report text, which the ledger never
  stores. Re-fulfilling the same MsgId is idempotent (`duplicate:
  true`, the stored digest, nothing regenerated — the journal has
  moved since, so a fresh report would not be the report that was
  answered with). One `camt060_request_fulfilled` audit event
  carries the MsgId, RequestID, and digest; a MsgId never applied
  is `404`. `GET /metrics` counts fulfills as
  `ledger_camt060_fulfills_total`.
- **Queue view** (LG-513) — `GET /exports/camt060/requests`
  lists every registered request in receipt order (oldest first),
  so the operator can see what is still waiting and what is
  already answered: a fulfilled entry carries its fulfillment
  credential — `fulfilled_at`, the report's SHA-256 digest, and
  its length — an unfulfilled one leaves the digest and length
  absent and `fulfilled_at` at the zero time
  (`0001-01-01T00:00:00Z`; `omitempty` does not drop a zero
  `time.Time`, the same shape as `from_date`/`to_date` on a
  windowless request). The response
  is a `{"requests": [...], "total": N}` envelope (an empty array, never null,
  when nothing is registered), following `GET /compliance/sar`.
  (LG-524) `total` is the count after every filter and before
  `?limit=`/`?offset=` — the size of the filtered queue, not the
  page — so it is unaffected by paging, and an empty registry
  answers `total: 0` with `requests` still `[]`. The report text
  itself is never exposed — the record stores the
  digest only. The list lives under `/requests` because `GET
  /exports/camt060` is already the outbound camt.060 export
  (LG-400); the same path cannot serve both. `?limit=N` (LG-518)
  caps the rows to the first N in receipt order — applied after
  `?status=` when both are given, so `?status=pending&limit=1`
  is the first pending request; a missing or empty `?limit=`, or
  `?limit=0`, means no cap, a limit larger than the registry
  returns the whole list, and a non-integer or negative value is
  `400`. `?offset=N` (LG-520) skips the first N rows of the
  already-filtered list, so `?limit=10&offset=20` is the third
  page of ten — filter first, then skip, then truncate; a missing
  or empty `?offset=`, or `?offset=0`, means no skip, an offset
  at or past the list returns an empty `requests` array, and a
  non-integer or negative value is `400`. `?sort=asc|desc`
  (LG-522) orders the already-filtered list by `received_at` —
  `asc` (the default, and a missing or empty value) is receipt
  order, `desc` is newest first; the sort runs before
  `?limit=`/`?offset=`, so `?sort=desc&limit=1` is the newest
  request, and an unknown value is `400`. Read-only, no audit event.
  `?status=` (LG-516) narrows the queue to one state —
  `pending` (still waiting: neither fulfilled nor cancelled),
  `fulfilled` (answered, carrying its fulfillment credential), or
  `cancelled` (withdrawn, carrying `cancelled_at`) — in the same
  receipt order; a missing or empty `?status=` keeps the full
  list, and an unknown value is `400`.
  `?account=<iban>` (LG-519) narrows the list to the requests
  against one customer's IBAN — the only account identifier the
  operator side knows, never the internal account ID: the value
  is normalized the same way the registry stores it (spaces
  stripped, uppercased), so a lowercase or space-grouped IBAN
  still hits. It composes with `?status=` (a record must match
  both to be selected) and with `?limit=` (filter first, then
  truncate). An unknown IBAN answers `200` with an empty
  `requests` array, not `400` — a filter value is not an enum —
  and a missing or empty `?account=` keeps the full list.
  `?from=`/`?to=` (LG-521, RFC 3339) narrow the list to the
  requests received inside the half-open window `[from, to)` —
  `received_at`, the registration receipt time, never the
  request's inner report window (`from_date`/`to_date`, the
  period the customer asked to be reported on): a missing or
  empty bound means no bound on that side, so a lone `?from=`
  is "since then" and a lone `?to=` is "before then". A
  non-RFC 3339 value is `400` (the `handlePain001Export`
  wording), a `from` later than `to` is `400`, and an equal
  `from` and `to` is a valid empty window. The window composes
  with `?status=`/`?account=` (a record must match all of
  them) and with `?limit=`/`?offset=` (filter first, then skip,
  then truncate).
  `?report_from=`/`?report_to=` (LG-523, RFC 3339) narrow the
  list to the requests whose *requested reporting period*
  intersects the query window — the half-open interval
  `[from_date, to_date)` the customer asked to be reported on,
  not the receipt time (LG-521's dimension): a request ending
  where the query starts, or starting where it ends, does not
  match, and a request that asked for no period never matches,
  however wide the query. An open-ended request (`to_date`
  absent) runs to +infinity, so a lone `?report_from=` keeps
  every request still open past that instant; a lone
  `?report_to=` keeps every request that starts before it. A
  non-RFC 3339 value is `400` (the `handlePain001Export`
  wording), a `report_from` later than `report_to` is `400`,
  and an equal pair is a valid empty window (no intersection,
  even for a request spanning the instant). The report window
  composes with `?status=`/`?account=`/`?from=`/`?to=` (a
  record must match all of them) and with `?limit=`/`?offset=`
  (filter first, then skip, then truncate).
  `?has_window=true|false` (LG-525) narrows the list by whether
  the request asked for a reporting period at all — the
  record's `has_window` flag (`RptgPrd`/`FrToDt` given means
  true), not a re-derivation from `from_date`/`to_date`:
  `true` keeps only the windowed requests, `false` only the bare
  ones the report-window filter silently excludes. A missing or
  empty `?has_window=` keeps the full list, and anything but the
  literal `true` or `false` is `400` (case-sensitive, like
  `?sort=`). It composes with `?status=`/`?account=`/`?from=`/
  `?to=`/`?report_from=`/`?report_to=` (a record must match all
  of them) and with `?limit=`/`?offset=` (filter first, then
  skip, then truncate) — and with `?report_from=`/`?report_to=`
  it is mutually exclusive for `false`, so that combination is
  the empty set: `200` with an empty `requests` array and
  `total: 0`.
  `?request_id=<id>` (LG-527) narrows the list to the requests
  carrying one `RptgReq/Id` — the customer's own request
  identity, which an inbound document may set distinct from its
  `GrpHdr` MsgId, so a customer quoting only their own
  identifier can be located server-side. The value is trimmed,
  then compared exactly and case-sensitively (no prefix or
  substring matching); the registry is keyed by MsgId with no
  uniqueness constraint on the RequestID, so one `request_id`
  can return several rows — a list filter, not the MsgId single
  get (LG-514). An unknown `request_id` answers `200` with an
  empty `requests` array and `total: 0`, not `400`, and a
  missing, empty, or whitespace-only value keeps the full list.
  It composes with every other filter (a record must match all
  of them) and with `?limit=`/`?offset=` (filter first, then
  skip, then truncate; `total` counts the filtered set).
  Read-only, no audit event.
- **Single request** (LG-514) — `GET
  /exports/camt060/requests/{msg_id}` returns the one registered
  request named by its `GrpHdr` MsgId — the direct view of a queue
  entry the operator spotted in the list (LG-513) and wants to check
  without pulling the whole table: the window and account it was
  registered with, and its fulfillment state. The shape is the bare
  `CAMT060ApplyResult` (no envelope): a fulfilled entry carries its
  fulfillment credential — `fulfilled_at`, the report's SHA-256
  digest, and its length — an unfulfilled one leaves the digest and
  length absent and `fulfilled_at` at the zero time (the list's
  convention). The report text itself is never exposed — the record
  stores the digest only. A MsgId never applied is `404` (the
  fulfill mapping, `ErrUnknownCAMT060Request`); a blank MsgId is
  `400`. Read-only: no audit event, no metrics counter, no body to
  read (a GET takes no `MaxBytesReader` — the pin stays 81).
- **Cancellation** (LG-515) — `DELETE
  /exports/camt060/requests/{msg_id}` withdraws a registered
  request that is no longer wanted — the customer withdrew the
  ask, or the operator spotted a wrong window before answering.
  The response is the bare `CAMT060ApplyResult` (the LG-514
  single-get shape), stamped with `cancelled_at`; the record is
  retained, not deleted, so the single GET and the list keep
  showing it with its cancellation, and a cancelled request can
  no longer be fulfilled (`POST /exports/camt060/fulfill` on it
  is `409`). One `camt060_request_cancelled` audit event carries
  the MsgId and RequestID; re-cancelling is idempotent (the
  stored record, no second event). A request already fulfilled
  cannot be cancelled (`409`); a MsgId never applied is `404`;
  a blank MsgId is `400`.
- **Inbound error mapping** — a malformed request is `400`
  (including a lone `until` with no `since`, and a malformed
  IBAN); an IBAN no account registered is `404` (the export
  side's `ErrUnknownCAMT060Account`); a MsgId reused for a
  different request is `422`. Re-applying the same document is
  idempotent under its MsgId (`duplicate: true`, no second audit
  event). `GET /metrics` counts applies as
  `ledger_camt060_applies_total`.
- **Fail-closed identity** — the account is named by its registered
  IBAN, never by the internal account ID. An account the ledger has
  never seen (no journal entries, no IBAN registration) is a `404`;
  a known account with no registered IBAN is a `422`. Missing or
  invalid parameters are `400` — including a lone `until` with no
  `since`, which `FrToDt` cannot express (`FrDtTm` is mandatory in
  ISO `DatePeriodDetails`); the export refuses to invent a start
  date. `GET /metrics` counts exports as
  `ledger_camt060_exports_total`.
- **Read-only** — read lock throughout, no version bump, no journal
  rows, no audit event: a request is not an attestation. Repeat
  exports are byte-identical modulo the wall-clock `CreDtTm` line;
  the `MsgId` is the stable identifier.

```bash
curl -s 'localhost:8080/exports/camt060?account=alice&since=2026-10-22T09:00:00Z&until=2026-10-23T09:00:00Z' -o request.xml
# 200 camt.060.001.03: <AcctRptgReq>/<RptgReq>/<Acct>/<Id><IBAN>DE89370400440532013000</IBAN>
```

Go: `ledger.ExportCAMT060` / `ledger.RenderCAMT060Request`;
inbound: `ledger.ParseCAMT060` / `ledger.ApplyCAMT060Request` /
`ledger.GetCAMT060Request` / `ledger.FulfillCAMT060Request` /
`ledger.ListCAMT060Requests` / `ledger.ListCAMT060RequestsLimited` /
`ledger.ListCAMT060RequestsPaged` /
`ledger.ListCAMT060RequestsByReceivedWindow` /
`ledger.ListCAMT060RequestsByReportWindow` /
`ledger.ListCAMT060RequestsByHasWindow` /
`ledger.CancelCAMT060Request`.

### camt.054 debit/credit notification export (Go: `ledger.ExportCAMT054`)

The inverse of the camt.054 import (LG-164): it renders the account's
effective journal rows as an ISO 20022 `camt.054.001.08`
`BankToCustomerDebitCreditNotification` document — one `Ntfctn` block
per entry, one `Ntry` each — for the bank, the auditor, or any camt.054
reader. HTTP export: `GET /exports/camt054?account=…` (`msg_id`
optional, defaults to the notification batch identifier
`camt054-<account>`; `currency` and `since`/`until` optional, RFC 3339
half-open window). Each `Ntfctn/Id` is the entry's stable identity
(`camt054/<entryID>/1`, the import side's `camt054NotificationID`
shape); direction, amounts, `EndToEndId`, and remittance text follow
the camt.053 export's rules, and an unknown account exports a valid
empty notification. Read-only like the camt.053 export: no version
bump, no journal rows, no audit event; pending-review rows never
appear. Go-only builder underneath: `ledger.ExportCAMT054` /
`ledger.RenderCAMT054Notification`.

### NACHA ACH file generation (Go: `ledger.GenerateNACHAFile`)

From payout instructions (or any caller-built entry list) the ledger
renders a NACHA origination file — File Header (1), per-batch Batch
Header (5) / Entry Detail (6) / optional Addenda (7) / Batch Control
(8), File Control (9). Every record is exactly 94 characters; the file
is padded with `9` records to a 10-record block. Go-only (no HTTP
endpoint): the operator builds the file from reviewed payouts and
hands it to the bank's uploader.

```go
entry, _ := ledger.PayoutToNACHAEntry(payout, ledger.NACHAReceiver{
    Routing: "021000089", AccountNumber: "987654321",
    IndividualName: "ACME SUPPLIER", // payouts are outflows -> credit (22/32)
})
doc, err := ledger.GenerateNACHAFile(ledger.NACHAFileConfig{
    ImmediateDestination: "021000089", ImmediateOrigin: "121042882",
    DestinationName: "FEDERAL RESERVE", OriginName: "FIRST NATIONAL",
}, []ledger.NACHABatch{{Config: ledger.NACHABatchConfig{
    ServiceClassCode: "220", CompanyName: "ACME CORP", CompanyID: "1122334455",
    EntryClassCode: "CCD", CompanyEntryDescription: "VENDOR PAY",
    EffectiveEntryDate: time.Now(), OriginatingDFI: "12104288", BatchNumber: 1,
}, Entries: []ledger.NACHAEntry{entry}}})
```

Semantics:

- **Routing check digits** — every receiving DFI and both immediate
  destination/origin routings are 9-digit validated with the ABA 3-7-1
  checksum (`ledger.NACHACheckDigit`); a bad digit fails the whole
  file, never ships.
- **Direction checks** — transaction codes `22/32` (credit) and
  `27/37` (debit); a debit entry in a `220` credits-only batch (or a
  credit in `225`) is rejected, and batch/file control debit/credit
  totals are split by that same direction, so totals always reconcile
  with the entry list. Zero-dollar prenotes (`23/28/33/38`) are
  allowed only with a zero amount.
- **Fail-loud fields** — a text field that exceeds its fixed width or
  carries non-printable-ASCII is an error; the builder never silently
  truncates names or account numbers. Uppercase is recommended by
  NACHA but not forced.
- **Trace numbers** — ODFI transit (8) + per-batch 7-digit sequence
  from 1; entry hash sums the receiving DFIs (last 10 digits kept).
- Scope: CCD/PPD origination only — same-day windows and IAT are
  out of scope, documented not faked. Return (dishonored-entry)
  handling is covered by the ACH returns section above
  (`ledger.ParseNACHAReturn`, `POST /ach/returns`). Lines are
  joined with `\n` (no trailing newline); convert to CRLF for the
  bank if required.

### SWIFT MT940 statement export (Go: `ledger.ExportMT940`)

The tag block a bank's statement downloader would produce — `:20:`
(transaction reference), `:21:` (related reference, optional —
LG-500), `:25:` (account identification), `:28C:`
(statement/sequence number), `:60F:` (opening balance), one `:61:`
(+ optional `:86:` supplementary) per statement line, `:62F:`
(closing balance), `:64:` (available balance), `:65:` (forward
available balance) — from the account's
effective journal rows. The same document is available over HTTP:
`GET /exports/mt940?account=<id>&currency=USD&since=<RFC3339>&until=<RFC3339>&statement_id=2026-10&sequence_id=1`
renders it — `account` and `currency` are required,
`since`/`until` are optional half-open bounds, `statement_id` and
`sequence_id` default to `"1"`. The endpoint is read-only (no version
bump, nothing booked, no audit event) and an unknown account exports a
valid empty statement — zero balance, zero `:61:` lines — never a 404.

```go
doc, err := l.ExportMT940(ledger.MT940ExportOptions{
    Account: "DE89370400440532013000", StatementID: "2026-10",
    Since: start, Until: end, // half-open [Since, Until); Currency required
})
// doc is the MT940 customer statement message, lines joined with "\n".
```

Semantics:

- **Reconciliation is structural** — the closing balance is computed
  as opening + signed sum of the lines, and `ledger.RenderMT940Statement`
  re-derives it and fails loud if the two disagree: a statement that
  does not foot is never rendered.
- **Direction** — account-centric like camt.053/OFX: the account as
  the debit leg reads `C` (money in), as the credit leg `D` (money
  out); amounts are absolute (`1500,00` with a comma decimal
  separator), the sign lives in the `C`/`D` mark.
- **Fail-loud lines** — a statement line missing its value date,
  amount, or reference is an error, never a silently degraded tag.
  The `:61:` reference is the entry's idempotency key (the journal
  entry ID when the row carries none), truncated to the `16x` field
  width — stable across exports, so the bank dedupes on it.
- **Read-only** — same contract as `GenerateStatement`/`ExportOFX`/
  `ExportCAMT053`: the read lock is held throughout, no version bump,
  nothing booked, no audit-chain link. Pending-review rows are
  excluded (they never touched balances).
- **Account naming** — `:25:` names the external identifier mapped
  under the `mt940` system when one exists (usually the IBAN; see
  `SetExternalMapping`), else the internal account ID.
- `:64:` and `:65:` repeat `:62F:` exactly: the ledger has no
  intraday credit-line concept and no forward-dated items, so the
  available and forward available balances are the honest closing
  balance.
- `:21:` is the optional related reference (LG-500): the reference
  of the statement this one relates to — the bank's prior
  statement, or the request it answers. Pass it as
  `RelatedReference` in `MT940ExportOptions`; empty omits the tag,
  a value over `16x` or outside the `x` character set fails loud,
  like `:20:`.

### SWIFT MT940 statement import (Go: `ledger.ImportMT940`)

The inbound half of the MT940 lifecycle — the FIN customer
statement the bank sends back, reconciled against the journal
line by line: `POST /mt940/import` takes `{"account": "<id>",
"mt940": "<raw FIN text>"}` and returns a pre-posting
reconciliation report. Each `:61:` line is matched against the
journal by its reference (the entry's idempotency key, else the
journal entry ID, truncated to `16x`), with amount and direction
compared per line; a line whose reference names no journal row
but an outbound MT202 this ledger rendered is matched against
the export record instead — amount, currency and direction
compared, `entry_id` left empty and `export_reference` carrying
the `:20:`. The export registry is in-memory, so after a restart
a statement arriving before the MT202 is re-exported is still
unmatched, and re-exporting the same `:20:` with the same terms
restores the match (re-importing the same document still returns
the stored report). The `:62F:` comparison folds the journal,
less each line matched to an outbound MT202 (LG-491), so a fully
matched statement leaves `balance_mismatches` empty.
The `:62F:` closing balance is compared with the ledger balance folded at the end of the closing day. The
`:60F:` opening balance is compared with the ledger balance folded at the start of its value date (LG-493), so
a break before the window is pinned to the opening instant; the two mismatches are told apart by `at`. The
parser is the strict inverse of `RenderMT940Statement` — the
bare tag block `:20: [:21:] :25: :28C: :60F: (:61: [:86:])* :62F: :64:
[:65:]` in canonical order, CRLF tolerated (`:21:` is the
related reference, optional and validated like `:20:`, echoed in
the report as `related_reference`; `:65:` is the
forward available balance, optional and repeatable — the first
one is kept — and it is echoed in the report as
`forward_available_balance_cents`, never compared with the
ledger) — and a statement that does not foot
(closing != opening + signed lines) or whose `:64:` / `:65:` does not
restate `:62F:` is refused with a 400; a statement for an unknown
account is a 422. The import is a draft, not a posting: nothing is
booked, nothing is adjusted, the journal version does not move.
Line and balance disagreements are reported in the report
(`matched` / `mismatched` / `unmatched` per line,
`balance_mismatches` for `:60F:` / `:62F:`), never fail-closed. Re-importing
the same document returns the original report with
`duplicate: true` (SHA-256 dedup). A successful first import emits
one `mt940_import_received` audit event (actor `ImportMT940`) —
receipt only, no posting. MT941 reports balances only; MT940 is
the statement that reconciles line by line. The request side —
asking the bank for a statement now instead of waiting for the
timetable — is `POST /exports/mt920` (see the MT920 section).

### SWIFT MT941 balance report export (Go: `ledger.ExportMT941`)

The same accounting fact as MT940, reported as a balance snapshot
rather than a statement: MT940 is the end-of-day customer statement
(with `:61:` detail lines), MT942 is the intraday transaction
report (with `:61:` lines and no balance tags), and MT941 is the
intraday balance report a bank pulls several times a day for an
account's balance snapshot without pulling the full detail. The tag
block is `:20:` (transaction reference), `:25:` (account
identification), `:28C:` (statement/sequence number), `:13D:`
(report date/time, `YYMMDDHHMM` UTC — `Until` when given, else the
wall clock at export time), `:60F:` (opening balance, folded from
the pre-window rows and omitted when there are none), the `:90D:`/
`:90C:` number-and-sum trailers (count and total per side for the
window rows), `:62F:` (book balance), `:64:` (available balance)
and `:65:` (forward available balance) — both repeating `:62F:`
exactly, since the ledger has no intraday credit-line or forward
concept — with an optional trailing `:86:` (information to account
owner). There are deliberately no `:61:` lines: MT941 reports
balances and summaries, not transactions. The same document is
available over HTTP:
`GET /exports/mt941?account=<id>&currency=USD&since=<RFC3339>&until=<RFC3339>&statement_id=2026-10&sequence_id=1`
renders it — `account` and `currency` are required,
`since`/`until` are optional half-open bounds, `statement_id` and
`sequence_id` default to `"1"`. The endpoint is read-only (no version
bump, nothing booked, no audit event) and an unknown account exports a
valid empty report — zero balances, zero `:90D:`/`:90C:` trailers —
never a 404. `:25:` names the external identifier mapped under the
`mt941` system when one exists (usually the IBAN); mappings declared
under the `mt940` or `mt942` systems do not apply here, since the
three messages go to different recipients.

Semantics:

- **Reconciliation is structural** — the closing balance is computed
  as opening + credits − debits, and `ledger.RenderMT941Statement`
  re-derives it and fails loud if the two disagree: a report that
  does not foot is never rendered. `:64:` and `:65:` must repeat
  `:62F:` exactly, and the trailers must foot the window rows.
- **Direction** — account-centric like MT940/camt.053: the account
  as the debit leg reads `C` (money in), as the credit leg `D`
  (money out); amounts are absolute (`1500,00` with a comma decimal
  separator), the sign lives in the `C`/`D` mark.

### SWIFT MT941 balance report import (Go: `ledger.ImportMT941`)

The FIN version of the camt.052 import: where `POST
/camt052/import` consumes the MX intraday balance report, `POST
/mt941/import` consumes the FIN one — a bank's MT941 balance
report becomes a pre-posting reconciliation report, the
"bank says vs ledger computes" external reconciliation for an
account's balance snapshot. `ledger.ParseMT941` is the inverse
of `RenderMT941Statement` (same tag block, same canonical order,
same self-consistency: `:62F:` must equal `:60F:` + `:90C:` −
`:90D:`, `:64:`/`:65:` must restate `:62F:`, one currency
throughout), and `ledger.ImportMT941` compares the `:60F:` opening
balance with the balance the journal folds before its value date
and the `:62F:` book balance at the `:13D:` instant with the
balance the journal folds at the same instant. A disagreement is
recorded as a `MT941BalanceMismatch` (`reported_cents` vs
`ledger_cents`) and never fails the import — the opening mismatch,
when present, is listed first, and the two are told apart by `at`,
the opening value date versus the `:13D:` instant; the `:90D:`/`:90C:` summaries and the
`:86:` text ride along in the report verbatim. Draft-only: the
import writes no journal rows, enters no hash chain, bumps no
version, and never adjusts the ledger — a mismatch is evidence
for the operator, and any adjustment stays a human decision.
Re-importing the same document returns the original report with
`duplicate: true` (SHA-256 idempotency, in-memory registry). The
`:25:` account must name a known ledger account — the internal ID,
an `mt941`-system external identifier (usually the IBAN), or a
registered IBAN — an unknown account is refused fail-closed with
422, and a report naming a different account than the import
target is a 400. The same document is available over HTTP:

`POST /mt941/import` with `{"account": "<id>", "mt941": "<FIN text>"}`

There is deliberately no `:61:` matching (MT941 carries no detail
lines) and no new GET endpoint.

### SWIFT MT942 interim transaction report export (Go: `ledger.ExportMT942`)

The same accounting fact as MT940, reported in a different tense:
MT940 is the end-of-day customer statement, MT942 is the intraday
transaction report a bank pulls several times a day for the
transactions since the last statement, without waiting for the day
to close. The tag block mirrors MT940 — `:20:` (transaction
reference), `:25:` (account identification), `:28C:`
(statement/sequence number), one `:61:` (+ optional `:86:`
supplementary) per transaction line — with two deliberate
differences: there are no balance tags at all (`:60F:`/`:62F:`/`:64:`
are absent — an interim report carries transactions, not balances),
and the `:90D:`/`:90C:` number-and-sum trailers foot the `:61:`
lines (count and total per side) so the receiver can verify the
report without a balance to check against. An optional `:34F:`
(floor limit indicator: currency + `D`/`C` mark + amount) renders
when the export carries a floor limit; `:13D:` (report date/time,
`YYMMDDHHMM` UTC) is `Until` when given, else the wall clock at
export time. The same document is available over HTTP:
`GET /exports/mt942?account=<id>&currency=USD&since=<RFC3339>&until=<RFC3339>&statement_id=2026-10&sequence_id=1`
renders it — `account` and `currency` are required,
`since`/`until` are optional half-open bounds, `statement_id` and
`sequence_id` default to `"1"`. The endpoint is read-only (no version
bump, nothing booked, no audit event) and an unknown account exports a
valid empty report — zero `:61:` lines, zero `:90D:`/`:90C:`
trailers — never a 404. `:25:` names the external identifier mapped
under the `mt942` system when one exists (usually the IBAN); a
mapping declared under the `mt940` system does not apply here, since
the two messages go to different recipients.

Semantics:

- **Pre-window rows are dropped, never folded** — unlike MT940,
  which folds them into the `:60F:` opening balance: an interim
  report has no balance to foot, so a row before `Since` is simply
  outside the report and appears nowhere, neither in the lines nor
  in the trailers.
- **Reconciliation is structural** — the `:90D:`/`:90C:` trailers
  are computed from the `:61:` lines, and
  `ledger.RenderMT942Statement` re-derives them and fails loud if
  the two disagree: a report whose trailer does not foot its lines
  is never rendered.
- **Direction** — account-centric like MT940/camt.053: the account
  as the debit leg reads `C` (money in), as the credit leg `D`
  (money out); amounts are absolute (`1500,00` with a comma decimal
  separator), the sign lives in the `C`/`D` mark.

### SWIFT MT942 interim transaction report import (Go: `ledger.ImportMT942`)

The inbound half of the MT942 lifecycle — the FIN version of the
camt.052 import for the intraday side: where `POST /mt941/import`
consumes the FIN balance report, `POST /mt942/import` consumes the
FIN interim transaction report, and a bank's MT942 becomes a
pre-posting reconciliation report, the "bank says vs ledger
computes" external reconciliation for an account's intraday
transactions. `ledger.ParseMT942` is the inverse of
`RenderMT942Statement` (same tag block, same canonical order, same
self-consistency: the `:90D:`/`:90C:` trailers must foot the `:61:`
lines), and `ledger.ImportMT942` matches every `:61:` line against
the journal by its reference and — when the report names a currency
through `:34F:` — compares the `:90D:`/`:90C:` trailers with the
journal's debit/credit totals folded over the report window (from
the earliest `:61:` value date to the `:13D:` report instant). A
line whose reference names no journal row but an outbound MT202 this
ledger rendered is matched against the export record instead
(LG-489): amount, currency and direction are compared, `EntryID`
stays empty — the export posts no journal row — and
`ExportReference` carries the `:20:`; without `:34F:` the export
match is currency-agnostic, the export's own currency being the only
currency there is. A line that disagrees with its journal row (or
its export record) lands in the report as mismatched or unmatched,
and a trailer that disagrees with the journal fold lands as a
`MT942SummaryMismatch` (`reported_cents` vs `ledger_cents`, side
`D` or `C`); neither ever fails the import. A `:61:` D line matched to
an outbound MT202 counts into the debit fold by report membership
(LG-490) — the export posts no journal row, so the journal fold never
sees it, and the export record carries no value date, so no window
applies; only matched export lines count, and a C line citing an
outbound MT202 stays mismatched and never counts. The export registry is in-memory (LG-470): after a
restart, a report arriving before the outbound MT202 is re-exported
is unmatched; re-exporting the same `:20:` with the same terms
re-registers it (a `Duplicate`), and a fresh report document then
matches — re-importing the same document returns the stored report.
The `:34F:` floor limit and the per-line `:86:` text ride along in
the report verbatim. Draft-only: the import writes no journal rows,
enters no hash chain, bumps no version, and never adjusts the
ledger — a mismatch is evidence for the operator, and any
adjustment stays a human decision. Re-importing the same document
returns the original report with `duplicate: true` (SHA-256
idempotency, in-memory registry). The `:25:` account must name a
known ledger account — the internal ID, an `mt942`-system external
identifier (usually the IBAN), or a registered IBAN — an unknown
account is refused fail-closed with 422, and a report naming a
different account than the import target is a 400. A report
carries no currency except through `:34F:`; without it the lines
match currency-agnostically and no trailer fold is computed. The
same document is available over HTTP:

`POST /mt942/import` with `{"account": "<id>", "mt942": "<FIN text>"}`

### SWIFT MT950 interbank statement export (Go: `ledger.ExportMT950`)

The same accounting fact as MT940, addressed to a different
recipient: MT940 is the customer statement (bank → customer), MT950
is the interbank statement (bank → correspondent bank). The tag block
mirrors MT940 — `:20:` (transaction reference), `:25:` (account
identification), `:28C:` (statement/sequence number), `:60F:`
(opening balance), one `:61:` (+ optional `:86:` supplementary) per
statement line, `:62F:` (closing balance), `:64:` (available balance)
— with two deliberate differences: there is no `:21:` related
reference (MT950 has no such field), and the balances carry both
`:64:` and `:65:` (forward available balance, which repeats the
closing balance exactly — the ledger has no forward concept). A
trailing `:86:` (information to account owner) renders only when the
statement carries owner info; the ledger holds no account-owner
record, so `ExportMT950` omits it rather than fabricating one. The
same document is available over HTTP:
`GET /exports/mt950?account=<id>&currency=USD&since=<RFC3339>&until=<RFC3339>&statement_id=2026-10&sequence_id=1`
renders it — `account` and `currency` are required,
`since`/`until` are optional half-open bounds, `statement_id` and
`sequence_id` default to `"1"`. The endpoint is read-only (no version
bump, nothing booked, no audit event) and an unknown account exports a
valid empty statement — zero balance, zero `:61:` lines — never a 404.
`:25:` names the external identifier mapped under the `mt950` system
when one exists (usually the account number at the correspondent
bank); a mapping declared under the `mt940` system does not apply
here, since the two messages go to different recipients.

### SWIFT MT950 interbank statement import (Go: `ledger.ImportMT950`)

The inbound half of the MT950 lifecycle — the FIN version of the
camt.053 import for the interbank side: where `POST /mt940/import`
consumes the customer statement, `POST /mt950/import` consumes the
interbank statement, and a correspondent bank's MT950 becomes a
pre-posting reconciliation report, the "bank says vs ledger
computes" external reconciliation for an account's statement
window. `ledger.ParseMT950` is the inverse of
`RenderMT950Statement` (same tag block, same canonical order, same
self-consistency: the `:62F:` closing balance must equal opening +
signed lines, and both `:64:` and `:65:` must restate `:62F:` with
the same signed amount and the same currency), and
`ledger.ImportMT950` matches every `:61:` line against the journal
by its reference and compares the `:60F:` opening balance with the
journal balance folded at the start of the opening day and the
`:62F:` closing balance with the journal balance folded at the end
of the closing day. A line whose reference names no journal row
but an outbound MT202 this ledger rendered is matched against the
export record instead (LG-488): amount, currency and direction
are compared, `EntryID` stays empty — the export posts no journal
row — and `ExportReference` carries the `:20:`. A line that
disagrees with its journal row (or its export record) lands in
the report as mismatched or unmatched, and a balance that
disagrees with the journal fold lands as a `MT950BalanceMismatch`
(`reported_cents` vs `ledger_cents`); neither ever fails the
import. The `:62F:` fold reads the journal, less each line
matched to an outbound MT202 (LG-491), so a fully matched
statement leaves the `:62F:` comparison clean; the `:60F:` fold
still reads the journal only. The export registry is
in-memory (LG-470): after a restart, a statement arriving before
the outbound MT202 is re-exported is unmatched; re-exporting the
same `:20:` with the same terms re-registers it (a `Duplicate`),
and a fresh statement document then matches — re-importing the
same document returns the stored report. The per-line `:86:` text
and the trailing `:86:` owner info ride along in the report
verbatim. Draft-only: the import writes
no journal rows, enters no hash chain, bumps no version, and never
adjusts the ledger — a mismatch is evidence for the operator, and
any adjustment stays a human decision. Re-importing the same
document returns the original report with `duplicate: true`
(SHA-256 idempotency, in-memory registry). The `:25:` account must
name a known ledger account — the internal ID, an `mt950`-system
external identifier (usually the account number at the
correspondent bank), or a registered IBAN — an unknown account is
refused fail-closed with 422, and a statement naming a different
account than the import target is a 400. A statement carries no
currency except through its balance tags; all of them must name
one currency, and the lines match in that currency. The same
document is available over HTTP:

`POST /mt950/import` with `{"account": "<id>", "mt950": "<FIN text>"}`

### SWIFT FIN MT920 报表索要报文（HTTP 导出，LG-459）

类别 9（现金管理与客户状态）的报表索要请求用 SWIFT FIN `MT920`
渲染：账本已有 MT940/MT941/MT942/MT950 的导入（回执面），从未向
开户行索要过报表——MT920 正是索要面：向开户行说“现在发一份报表
来”，而不等约定的报送时刻。字段表经两源核对：Payments Signal
“MT920: asking the bank for a report now”与“MT920 — message
reference”（`:12:` 只能是 940/941/942/950 四种、`:25:` 为索要报表
的账户、`:20:` 为本次请求的自有引用、回执在 `:21:` 原样引回、942
序列必随同一序列的 `:34F:`）与 docs.rs swift-mt-message
`MT920Sequence`（`{field_12, field_25, floor_limit_debit:
Option<Field34F>, floor_limit_credit: Option<Field34F>}`，序列可重
复——一次请求可跨多账户索要多份报表）。
HTTP 导出：`POST /exports/mt920`，JSON 体含 `sender_lt` /
`receiver_lt` / `transaction_reference`（`:20:`）/ `sequences`
（数组，每项 `requested_type`（`:12:`，940/941/942/950）/ 可选
`account`（`:25:`，至多 35 字符）/ 可选 `floor_limit_debit` /
`floor_limit_credit`（`:34F:`，各 `{currency, amount_cents}`））。
响应 `text/plain`，200 直接写 FIN 文本（block 1/2/3/4，MUR 即
`:20:`，block 5 省略）。只记证据、不记账：无分录、无余额/状态改
动、无 version bump；导出落地一条 `:20:` 注册表记录与一个
`mt920_request_exported` 审计事件（details `msg_id` / `requested`
（各序列的 `:12:`，按序）/ `account`（各序列的 `:25:`，按序），
trace 即 `:20:`，无 accounts——`:25:` 命名的是开户行处的账户，不
是账本账户）。幂等沿 MT196/MT999 的 pain.014 惯例：同 `:20:` 同
terms（同序列：同 `:12:`、同 `:25:`、同 `:34F:`）复放返回已存报文
（`duplicate`），异 terms 拒 422（`MT920MsgIDConflictError`，包内
唯一哨兵 `ErrInvalidMT920Export` 的类型化包装——`errors.Is` 仍命
中哨兵，`ledger.IsMT920MsgIDConflict` 判 422），绝不静默覆盖；发
送/接收 LT 为信封非 terms，复放换 LT 仍回首次渲染。全部校验失败均
为 400；重复导出字节相同。

```json
{"sender_lt": "BANKUS33", "receiver_lt": "BANKDEFF",
 "transaction_reference": "REQ-920-001",
 "sequences": [{"requested_type": "940", "account": "DE89370400440532013000"},
               {"requested_type": "942", "account": "DE89370400440532013001",
                "floor_limit_debit": {"currency": "USD", "amount_cents": 100000}}]}
```

语义：
- 请求与回执的配对：回执（MT940/MT941/MT942）在 `:21:` 原样引回
  本次请求的 `:20:`，该配对是计划外报送与索要方之间的唯一结构化
  链接；MT950 没有 `:21:` 字段，950 请求的配对只活在
  `mt920_request_exported` 审计事件与操作员自己的记录里——账本绝
  不向 MT950 伪造一个 `:21:`。索要侧见本节，导入侧见 MT940/941/
  942/950 各节。
- 942 规则：`:12:` 为 942 的序列必随同一序列至少一个 `:34F:`（借
  或贷其一即满足，两者同在亦可）；非 942 序列可带可不带 `:34F:`。
  `:34F:` 为 3!a15d：币种（必填三位大写、无缺省可 fallback——MT920
  没有报表币种可兜底）+ 借/贷标记 + 金额（逗号小数点，零是限额、
  不是缺失，负数拒、超 15d 拒）。
- 与结构化报文正交：LG-400 的 camt.060 是 ISO 20022 的索要孪生
  （本项为 FIN 索要孪生）；LG-458 的 MT999 是自由格式（本项为结构
  化请求）；MT940/941/942/950 导入管回执本身（本项管其索要面）。
  不做报表自动索取调度；入站登记见下（LG-464）。
- 字段纪律（MT196/MT999 惯例）：`:20:` 1–16 `x` 字符；`:12:` 只能
  是 940/941/942/950；`:25:` 至多 35 `x` 字符（斜杠合法——账号里本
  来就有斜杠）；序列至少一个；block 3 只做形状校验、导出时 MUR 写
  `:20:`；block 5 省略（CHK 由 SWIFT 网络计算，不伪造）。

入站登记（LG-464）：对方银行发来的 MT920 索要请求走
`POST /exports/mt920/apply`，体为原始 FIN 文本（`text/plain`）。
`ledger.ParseMT920` 是 `ExportMT920` 的严格逆：块 1/2/3 信封校验
（`{108:}` 须与 `:20:` 一致）、序列严格顺序 `:12:`→`:25:`→
`:34F:`（未知/重复/乱序即框架错）、`:34F:` 经 MT942 的
`:34F:` 解析（零限额是限额、不是缺失），解析后经同一
`mt920Validate` 复核。`ledger.ApplyMT920` 只登记、不记账：无分
录、无余额/状态改动、无 version bump；`:25:` 具名时须解析为本账本
账户（内部 ID / mt940 系统外部映射 / 注册 IBAN 三档），未知账户
fail-closed 进 repair queue（`unknown_route`，422）；无 `:25:` 的
序列按原样登记；同 `:20:` 同 terms 重放返回已存登记
（`duplicate`），异 terms 拒 422
（`MT920MsgIDConflictError`）。登记落一条 `:20:` 注册表记录与一个
`mt920_request_received` 审计事件（details `msg_id` / `requested`
/ `account`，trace 即 `:20:`）。不自动回发报表：回发走既有的
`GET /exports/mt940/941/942/950`，操作员凭登记 `:20:` 勾对；请求
→报表的配对暂只活在登记注册表与审计事件里，账本绝不向报表伪造
一个 `:21:`。

### `GET /accounts/{id}/statement` — JSON account statement

A bank-style account statement for one account over the half-open
window `[from, to)` (Go: `ledger.GenerateStatement`): opening and
closing balances per currency, the period's journal rows in
`(CreatedAt, ID)` order, a per-currency rollup of the transfer fee legs
the account paid or received, and a structured event summary. Query
parameters: `from` / `to` (optional RFC 3339 timestamps; omitted `from`
defaults to the first day of the current UTC month at 00:00, omitted
`to` defaults to now). A malformed timestamp or an inverted window
(`from` after `to`) is a `400`, fail-fast. Unknown accounts return a
valid empty statement, not 404.

```bash
curl -s 'localhost:8080/accounts/cash/statement?from=2026-10-01T00:00:00Z&to=2026-11-01T00:00:00Z'
# {"account":"cash","period":{"from":"...","to":"..."},
#  "opening_balances":[{"currency":"USD","balance_cents":0}],
#  "closing_balances":[{"currency":"USD","balance_cents":300}],
#  "entries":[...],"fee_summary":[],
#  "event_summary":{"freeze_events":[],"transfer_reviews":[],
#   "review_counts":{},"overdraft_protected":false,"currently_frozen":false},
#  "generated_at":"...","version":3}
```

Semantics, stated so consumers can trust them:

- **Balances** — opening and closing balances fold the effective
  journal prefix with `CreatedAt` before `from` / `to` (the time-domain
  twin of `balance-at`'s version-prefix fold), per currency. Currencies
  are never summed together.
- **Entries** — effective journal rows touching the account in
  `[from, to)`, sorted by `(CreatedAt, ID)`. Pending-review rows are
  journaled but not effective (they never touched balances), so the
  statement excludes them, like the OFX export does; opening balance
  plus the period rows' net always equals closing balance.
- **Fee summary** — the period's transfer fee legs (journal rows with
  ID `<transfer ID>/fee`) that touched the account, rolled up per
  currency: `paid_cents` (the account as the fee leg's credit leg),
  `received_cents` (the account as the fee account), and `entry_count`.
- **Event summary** — drawn from the ledger's structured in-memory
  sources, never fabricated: `freeze_events` (the account's
  freeze/unfreeze/auto-release transitions in the window, in
  chronological order), `transfer_reviews` (dual-control reviews
  involving the account created in the window, with per-status
  `review_counts`), `overdraft_protected` and `currently_frozen`
  (current risk-control state). Overdraft rejections themselves are
  not listed: rejected posts record nothing by design, so there is no
  structured source to draw them from.
- **Read-only** — the statement is a pure query under the read lock:
  it bumps no version, books nothing, appends no audit-chain link, and
  triggers no rules or hooks. `version` is the ledger version read at,
  so consumers can detect whether anything changed between two reads.
  There is no special auth, like the other read-only account
  endpoints. `GET /metrics` counts requests as
  `ledger_statement_queries_total`.

### `GET /accounts/{id}/trial-balance`

The account's double-entry breakdown at the current ledger version:
every cent ever debited to it, every cent ever credited from it, and the
net balance. `net_balance_cents` always equals `total_debits_cents` minus
`total_credits_cents`; unknown accounts report zeros. The top-level totals
are the default-currency (USD) view; `by_currency` breaks the account
down per currency it holds.

```bash
curl -s localhost:8080/accounts/cash/trial-balance
# {"account":"cash","currency":"USD","total_debits_cents":1500,"total_credits_cents":500,"net_balance_cents":1000,
#  "by_currency":[{"currency":"EUR","total_debits_cents":2000,"total_credits_cents":0,"net_balance_cents":2000},
#                 {"currency":"USD","total_debits_cents":1500,"total_credits_cents":500,"net_balance_cents":1000}],
#  "version":3,"frozen":false}
```

The response also carries `frozen`, `closed`, `overdraft_protected`,
`daily_limit_cents`, and `low_balance_threshold_cents` for the default
currency (`0` means the corresponding control is not configured there;
per-currency levels live in the reconcile report). Like `/balance` and
`/snapshot`, `{id}` accepts an alias, and the response echoes the
account's alias as `alias` (omitted when the account has none).

### `POST /accounts/{id}/parent` and `GET /accounts/{id}/rollup`

The **sub-account hierarchy**: link accounts into a parent/child tree —
the classic shape is a merchant account with sub-merchant children, each
of which may have its own children — and roll up balances over the whole
subtree. Linking is structural, not bookkeeping: like freeze/unfreeze, it
does not bump the ledger version.

```bash
curl -s -X POST localhost:8080/accounts/sub-1/parent \
  -H 'Content-Type: application/json' -d '{"parent":"merchant"}'
# 200 {"account":"sub-1","parent":"merchant"}

curl -s localhost:8080/accounts/merchant/rollup
# {"account":"merchant","descendant_count":2,
#  "accounts":["merchant","sub-1","sub-2"],
#  "by_currency":[{"currency":"EUR","balance_cents":300},
#                 {"currency":"USD","balance_cents":1200}],
#  "version":5,"frozen":false}
```

- `POST /accounts/{id}/parent` with `{"parent":"..."}` assigns the
  parent; `{"parent":""}` clears the link. Accounts need no prior
  registration — a sub-merchant can be linked before its first posting.
- An account assigned as its own parent → `400`; an assignment that would
  close a cycle (the child is already an ancestor of the proposed parent)
  → `422`. The hierarchy stays a forest, so rollups always terminate.
- `GET /accounts/{id}/rollup` returns the account's own balances plus every
  descendant's, aggregated **per currency** (currencies are never summed
  together, mirroring the accounting equation). Unknown accounts roll up
  to just themselves with zero balances.

### Virtual accounts (`POST /virtual-accounts`, `GET /virtual-accounts`, `GET /virtual-accounts/{van}`, `DELETE /virtual-accounts/{van}`)

**Virtual account numbers (VANs)** for collection: map a customer-facing
account number to a real parent account, and every receipt naming the VAN
is booked to the parent instead — the VAN itself never holds a balance
(zero-balance pass-through). The classic shape is one VAN per customer
or invoice, all attributing to the merchant's operating account.

```bash
curl -s -X POST localhost:8080/virtual-accounts \
  -H 'Content-Type: application/json' -d '{"van":"van-cust-1","parent":"merchant"}'
# 200 {"van":"van-cust-1","parent":"merchant","version":1}
```

- Receipts crediting the VAN (the receiving leg) book to the parent:
  `POST /entries`, `POST /transfers` (principal and fee legs),
  split-transfer chunk principals, `POST /entries/batch`, and
  cross-currency transfers all attribute. The journal row carries a
  `van-attribution:<van>` memo marker (following the `rule:<id>` /
  `dividend:<bps>` marker conventions; fee-split legs keep their
  machine-readable memo and disclose via audit instead), and every
  attribution emits a `virtual_account_attribution` audit event with
  `van` / `parent` / `amount_cents` / `currency`.
- A posting that would **debit** the VAN (pay from it) is rejected with
  `422` (`ErrVANNoDebit`) — there is no balance to pay from.
- The idempotency replay check runs before VAN validation: replaying a
  key posted before the VAN was registered returns the original entry,
  not an attribution or a rejection. Every account risk gate (frozen,
  overdraft, daily-limit, period) sees the parent, so freezing the
  parent stops VAN receipts.
- Registration is structural, not bookkeeping: like freeze/unfreeze, it
  does not bump the ledger version. Every mapping change bumps the
  mapping's own version counter (`version` in the responses,
  `virtual_account_version` in `POST /reconcile`); re-registering an
  identical mapping and unregistering an unknown VAN are idempotent
  no-ops. Validation is fail-closed: empty VAN/parent, self-mapping, and
  chained mappings (a parent that is itself a VAN, or a VAN that already
  parents another VAN — attribution is exactly one hop) are rejected.
- The mapping table round-trips through snapshots, and `POST /reconcile`
  discloses the mappings plus the version. `GET /metrics` counts
  attributions as `ledger_van_attributions_total`.
- `GET /virtual-accounts?parent=merchant` narrows the list to the VANs
  attributing to one parent account (exact match, VAN order) — the
  per-merchant enumeration for collection operations. An empty value
  lists everything; an unknown parent returns an empty list, and the
  `version` in the response stays the global mapping counter.
- `GET /virtual-accounts/{van}` reads back one mapping as
  `{"virtual_account":{"van":...,"parent":...},"version":...}` (the
  version is the same global mapping counter) — the single-VAN check
  for which parent a customer/invoice number attributes to and
  whether it is still registered. The VAN matches exactly (case
  preserved); a blank VAN is `400` and an unknown one is `404`
  (`ledger: virtual account not found`), unlike the list filter above
  where an unknown parent returns an empty list. It is a pure read: it
  registers, unregisters, and attributes nothing.

### Account tags and the tag-dimension rollup (`PUT /accounts/{id}/tags`, `GET /rollup?tag=k:v`)

Tags are small `(key, value)` classification labels on accounts — a
merchant's business line (`line=retail`), a regulatory segment
(`segment=cross_border`), a cost center (`cost_center=ops`) — for
report-driven rollups that cut **across** the hierarchy tree instead of
following it. Tagging is structural, like the parent link: it does not
bump the ledger version, and tag sets round-trip through the
disaster-recovery snapshot. Tag changes are recorded in the structured
audit chain (`account_tags_set`, clears marked `tags_cleared=true`).

```bash
curl -s -X PUT localhost:8080/accounts/retail-1/tags \
  -H 'Content-Type: application/json' -d '{"tags":{"line":"retail"}}'
# 200 {"account":"retail-1","tags":{"line":"retail"}}

curl -s "localhost:8080/rollup?tag=line:retail"
# {"tag_key":"line","tag_value":"retail","accounts":["retail-1","retail-2"],
#  "by_currency":[{"currency":"USD","balance_cents":3000}],"version":5}
```

- Keys and values are 1–64 characters of `[A-Za-z0-9._-]`; anything
  else → `400`. `PUT` replaces the account's whole tag set atomically;
  an empty map clears it.
- `GET /rollup?tag=k:v` aggregates every account carrying that exact
  pair, per currency. A pair matching nothing returns an empty account
  list with zero balances (never a 404 — an operator's report shows an
  empty table). A missing or malformed `tag` parameter → `400`.
- Tags carry no hierarchy inheritance: only the tagged accounts
  contribute, so the classification is explicit and auditable.
- The trial balance of a tagged account carries its `tags`, and the
  `POST /reconcile` report lists every tagged account (`account_tags`),
  so downstream reporting can group the same rows by tag dimension.

### Account aliases (`PUT /accounts/{id}/alias`, `GET /accounts/{id}/alias`)

Aliases are human-readable, ledger-unique labels for accounts —
`ops_cash`, `stripe.payouts`, `acme-corp` — so operators, dashboards,
and payment ops tooling can address accounts without pasting opaque
account IDs. One alias names exactly one account, and one account
carries at most one alias. Aliasing is structural, like tags: it does
not bump the ledger version, bindings round-trip through the
disaster-recovery snapshot, and every change is recorded in the
structured audit log (`alias_set` / `alias_changed` / `alias_removed`,
with `account`, `old_alias`, and `new_alias` — aliases are
operator-chosen labels and carry no sensitive information).

```bash
curl -s -X PUT localhost:8080/accounts/cash/alias \
  -H 'Content-Type: application/json' -d '{"alias":"ops_cash"}'
# 200 {"account":"cash","alias":"ops_cash"}

curl -s localhost:8080/accounts/ops_cash/balance
# {"account":"cash","balance_cents":1000,"available_cents":1000,"frozen":false,"alias":"ops_cash"}
```

- Aliases are 1–64 characters of `[A-Za-z0-9._-]` (URL-safe by
  construction); anything else → `400`. An empty or missing alias in
  the `PUT` body clears the account's alias.
- Binding an alias that already names a *different* account → `409`
  (`ledger: alias already bound to another account`); the failed bind
  changes nothing. Rebinding an account's own alias unbinds the old one
  atomically. Setting the account's current alias again is a silent
  no-op (no audit event), so idempotent retries stay quiet in the
  compliance trail.
- Binding an alias identical to the account ID is allowed but a no-op
  in effect — it resolves exactly like the plain ID.
- `GET /accounts/{id}/alias` returns the account's current alias; an
  account with no alias → `404`.
- Resolution rule on the account-scope **read** endpoints (`balance`,
  `snapshot`, `trial-balance`, `balance-at`, `entries`, `statement`,
  `merkle-proof`, `rollup`, `ofx`, `balance-history?account=`, and the
  alias endpoints themselves): a registered alias wins over a literal
  account ID; anything else is used as the account ID verbatim, so
  unknown accounts keep their historical zero-balance behavior. The
  `balance`, `snapshot`, and `trial-balance` responses echo the
  account's alias as `alias` (omitted when the account has none), and
  `account` always carries the canonical account ID.
- Write endpoints (`parent`, `tags`, `close`, `freeze`, …) keep taking
  canonical account IDs: writes are audited against the canonical ID,
  and resolving aliases on the write path would let a rebound alias
  silently retarget in-flight automation.
- `GET /metrics` counts successful alias writes as
  `ledger_alias_sets_total` (bindings, rebinds, and clears).

### External account mappings (`POST` / `GET` / `DELETE /accounts/{id}/external-mappings`)

External account mappings are the explicit links between one internal
ledger account and the identifiers external systems know it by — a
core-banking account number, a PSP merchant number. One internal account
maps to **many** external identifiers: the mapping is keyed by the
(`account`, `system`, `external_id`) triple, so the same account can be
known to `bank` under a settlement account number and to `psp` under a
merchant number, and one system can hold several identifiers for it.
System names are 1–64 characters of `[A-Za-z0-9._-]` (the alias/tag
charset, URL-safe by construction). Well-known systems: `bank`
(core-banking / settlement account number), `psp` (PSP merchant number),
`ofx` (the identifier OFX statement exports name in `<ACCTID>`).

Mapping is structural, like aliases: it does not bump the ledger
version, rows round-trip through the disaster-recovery snapshot
(including the incremental config line), and every change is recorded in
the structured audit log (`external_mapping_set` /
`external_mapping_removed`, with `system`, `external_id`, and `note` —
mappings are operator-chosen routing data and carry no sensitive
information).

```bash
curl -s -X POST localhost:8080/accounts/cash/external-mappings \
  -H 'Content-Type: application/json' \
  -d '{"system":"bank","external_id":"DE89370400440532013000","note":"primary settlement"}'
# 200 {"account":"cash","system":"bank","external_id":"DE89370400440532013000","note":"primary settlement"}

curl -s localhost:8080/accounts/cash/external-mappings
# 200 {"account":"cash","mappings":[{"account":"cash","system":"bank","external_id":"...","note":"..."}]}

curl -s -X DELETE 'localhost:8080/accounts/cash/external-mappings?system=bank&external_id=DE89370400440532013000'
# 200 {"account":"cash","system":"bank","external_id":"...","removed":true}
```

- Declaring a row that already exists with the identical note is a silent
  no-op (no audit event), so idempotent retries stay quiet in the
  compliance trail; updating the note re-audits. Removing an undeclared
  row → `404`.
- An empty/invalid `system`, an empty or overlong `external_id`, or an
  overlong `note` → `400`. Unknown JSON fields → `400` (strict body, like
  every write endpoint). Like aliases, `{id}` is the canonical account ID
  on writes: no alias resolution, so a rebound alias cannot retarget an
  audited mapping.
- The `Reconcile` report discloses every mapping as `external_mappings`
  (sorted by account, system, external ID), and `GET /metrics` counts
  mapping changes as `ledger_external_mapping_changes_total` (sets plus
  removals; idempotent replays not counted).
- **File-export resolution**: an export that must name exactly one external
  identifier for an account in a system resolves the deterministic first
  row — the smallest `external_id` in that system — and falls back to the
  internal account ID when the account has no mapping in the system. OFX
  statements (`GET /accounts/{id}/ofx`) use the `ofx` system's mapping for
  `<ACCTID>`; the identifier is XML-escaped like the internal ID was.
- **pain.001 stays fail-closed on IBANs**: `GET /exports/pain001` keeps
  requiring registered, ISO-validated IBANs (`ledger.SetAccountIBAN`) for
  debtor and creditor and refuses the export without them. A generic
  external mapping is not an IBAN — substituting a PSP merchant number
  for a debtor account identifier would emit an invalid payment
  instruction — so the mapping registry deliberately does not feed the
  pain.001 export.

### `GET /entries`

Time-windowed, cursor-paginated export of the journal, sorted by
`(CreatedAt, ID)`.

```bash
curl -s 'localhost:8080/entries?since=2026-10-01T00:00:00Z&limit=100'
# {"entries":[...],"next_cursor":"..."}   # empty next_cursor = last page
```

- `since` / `until`: RFC3339 timestamps filtering `CreatedAt` in
  `[since, until)`. Omitted `since` means the beginning of time; omitted
  `until` means no upper bound.
- `limit`: page size, defaults to 100, capped at 1000.
- `cursor`: opaque cursor from the previous response's `next_cursor`.
  Resumption is keyed on entry ID, so entries posted between two pages are
  never duplicated or skipped.
- `memo`: optional keyword filter — only entries whose memo note contains
  it as a case-sensitive substring are returned. It composes with the
  time window and cursor pagination (a cursor from a filtered page resumes
  the same filtered sequence), so reconciliation tooling can page through
  every entry tagged with an order ID or invoice reference.
- `ref`: optional exact-match filter — only the entry whose `external_ref`
  equals it exactly is returned. It composes with the time window, the
  `memo` filter, and cursor pagination.
- `meta.<key>`: optional structured-metadata filters — one `meta.<key>=<value>`
  query parameter per pair; only entries carrying every given pair are
  returned (exact match per pair). It composes with the time window, the
  `memo` and `ref` filters, and cursor pagination, so reconciliation
  tooling can page through every entry of a payment channel.
- Malformed timestamps, cursors, or limits → `400` with an `{"error": ...}` body.

### `GET /entries/verify`

Recomputes the ledger's tamper-evident audit chain and reports whether it
is intact. The chain links every posted entry to the previous link's
SHA-256 hash (`SHA-256(prevHash || entry)`); idempotent replays add no link.

```bash
curl -s localhost:8080/entries/verify
# {"ok":true,"links":128,"head":"9f2c...","anchor":{"configured":true,...}}   # empty ledger: links=0, head=64 zeros
```

- `200 {"ok":true,"links":N,"head":"<hex>","anchor":{...}}` — the chain is
  intact; `head` moves if and only if a new entry was posted. The `anchor`
  section is the external-anchoring status (see below): `configured`,
  `key_id`, `checkpoints`, `latest`, `verified`, and `error` when the
  checkpoint history does not check out.
- `500 {"ok":false,"error":"..."}` — verification failed (rewritten entry,
  missing journal row, spliced/reordered chain). This is an
  operator-level integrity incident, not a client error.

### External audit-chain anchoring (`POST /entries/anchor`)

For compliance and third-party attestation, the audit-chain head can be
anchored externally: `POST /entries/anchor` signs the current head with a
configured Ed25519 key (standard library `crypto/ed25519`) and appends an
`AnchorCheckpoint{seq, head_hash, anchored_at, key_id, signature}` as one
JSON line to `checkpoints.jsonl` in the audit directory (fsync'd before
the call returns). The signature covers a domain-separated canonical
message (`"LEDGER-ANCHOR/v1:" || BE64(seq) || headHash || BE64(unixnano)`),
so it can never be transplanted into another protocol.

```bash
curl -s -X POST localhost:8080/entries/anchor
# {"seq":128,"head_hash":"9f2c...","anchored_at":"2026-10-10T...Z","key_id":"ab12...","signature":"..."}
```

- The key comes from `LEDGER_ANCHOR_KEY` (hex of a 32-byte seed or a
  64-byte private key; invalid values fail the startup fast). The key
  itself never leaves the process — snapshots, checkpoints, and the audit
  log only ever record the `key_id` (public-key prefix).
- The key can be rotated at runtime with `Ledger.SetAnchorKey` (or
  `SetAnchorKeyCtx` for per-call operator attribution): later `Anchor()`
  calls sign with the new key, and the same head is re-attested under
  the new `key_id`. The old key's *public* key is recorded in
  `anchor_retired_keys.jsonl` in the audit directory before the swap,
  so checkpoints signed before the rotation keep verifying — a
  checkpoint naming an unknown `key_id` still fails closed. Rotating
  to the live `key_id` is a no-op; an illegal key (wrong length, or a
  public half that does not match the seed half) is rejected and the
  old key stays live. The rotation is audited as `anchor_key_rotated`
  (previous and current `key_id` only — never key material), bumps
  neither the ledger version nor the audit chain, and has no HTTP
  endpoint. A restart recovers the retired public keys from the audit
  directory, so old checkpoints keep verifying.
- Anchoring is operator-driven (e.g. from the day-end reconcile job);
  `Anchor()` is idempotent for an unchanged head — re-anchoring without
  new posts returns the existing checkpoint instead of appending a
  duplicate.
- `GET /entries/verify` replays every checkpoint against the live chain:
  sequence numbers must strictly increase, each `head_hash` must equal the
  chain link at its `seq`, and each signature must verify. The Reconcile
  report's `audit_chain` section carries `anchor_checkpoints`, `anchor_ok`,
  and `anchor_error` — a rewritten journal, a reordered checkpoint file,
  or a forged signature surfaces there.
- `ledger_anchors_total` counts anchors in `/metrics`.

### RFC 3161 timestamp anchoring (`POST /entries/tsa-anchor`)

Self-signed checkpoints prove *what* was anchored, not *when*. For
external, independently verifiable time, the audit-chain head can be
countersigned by an RFC 3161 timestamp authority (TSA — e.g. FreeTSA or
your own `openssl ts` service): `POST /entries/tsa-anchor` sends the
SHA-256 head digest to the TSA, parses and validates the returned CMS
`TimeStampToken` (hand-rolled DER parser — no third-party dependency),
and appends a `TimestampAnchor{seq, head_hash, tsa_url, token_der,
trusted, anchored_at}` as one JSON line to `tsa_anchors.jsonl` in the
audit directory (fsync'd before the call returns).

```bash
curl -s -X POST localhost:8080/entries/tsa-anchor
# {"seq":128,"head_hash":"9f2c...","tsa_url":"https://tsa.example.com/tsa",
#  "token_der":"MIIN...","trusted":true,"anchored_at":"2026-10-14T...Z"}
```

- The endpoint comes from `LEDGER_TSA_URL`; `LEDGER_TSA_CERT_FILE`
  (PEM certificate) optionally pins the TSA trust anchor. Without a
  pinned cert, token signatures verify against the token's own embedded
  certificate and are honestly reported with `"trusted":false` — the
  timestamp is TSA-signed either way, but not anchored to *your* TSA.
- The trust anchor can be rotated at runtime without restarting:
  `Ledger.SetTSATrustCert(cert)` (or `SetTSATrustCertCtx` for operator
  attribution) installs a new trust certificate. The certificate it
  replaces is retired, not forgotten: it is recorded in
  `tsa_retired_certs.jsonl` in the audit directory (subject, serial,
  SHA-256 fingerprint, PEM, retirement time) before the live
  certificate swaps, so every anchor countersigned under the old
  certificate keeps verifying — `TimestampAnchorStatus` stays
  `trusted`/`verified` and the Reconcile anchor health stays green
  across the rotation, and a restart reloads the retired table from
  the audit directory. A token naming a signer that is neither the
  live certificate nor a retired one still fails closed. Installing a
  nil certificate, or one past its `NotAfter`, is rejected and leaves
  the current certificate untouched; re-installing the live
  certificate is a no-op. Each rotation lands one
  `tsa_trust_cert_rotated` audit event carrying previous/current
  subjects, serials, and fingerprints only — never the certificate
  PEM. `Ledger.TSATrustCertFingerprint()` reports the SHA-256 hex of
  the live certificate's DER. Rotation changes no ledger version,
  journal entry, or outbox event, and the TSA endpoint itself is a
  separate concern (changing where timestamps come from does not
  affect which signers are trusted).
- The endpoint itself can be re-sourced at runtime without restarting:
  `Ledger.SetTSAURL(url)` (or `SetTSAURLCtx` for operator attribution)
  swaps the endpoint atomically. The background worker resolves the
  live endpoint on every tick, so the next tick after a re-sourcing
  dials the new TSA — the worker never holds a frozen startup
  endpoint — and the manual `POST /entries/tsa-anchor` path reads the
  live endpoint on every request. An empty, unparsable, non-http(s),
  or hostless URL is rejected (`ErrInvalidTSAURL`) and the live
  endpoint is left untouched; re-sourcing to the current URL is a
  no-op. Each amendment lands one `tsa_url_amended` audit event
  carrying `previous_url`/`new_url` only, never token material. Old
  anchors keep their recorded URL and keep verifying (the URL never
  participates in verification), and the same head is re-anchored
  against the new TSA, which has not witnessed it yet. A restart
  restores the `LEDGER_TSA_URL` value; the amendment events stay in
  the audit trail.
- A background worker (`LEDGER_TSA_INTERVAL`, e.g. `"1h"`) re-anchors
  the head on a cadence; the first tick happens after one full interval.
  Anchoring is idempotent for an unchanged head. TSA outages never block
  posting — each failure is degraded, not fatal: a `tsa_anchor_failed`
  audit event is recorded, `ledger_tsa_anchor_failures_total` ticks up,
  and the worker retries on the next tick. While running, an operator
  can retune the live anchoring interval in place via
  `TimestampAnchorer.SetInterval` (LG-328, no restart; a non-positive
  revision is rejected, never a silent disable, and a same-value
  revision is a no-op) — each real revision is audited as
  `tsa_anchor_interval_retuned` with previous/current interval in
  milliseconds. A revision does not survive a restart: the env value
  governs the next start. Three knobs stay orthogonal: the interval
  only decides *how often* the head is anchored, the endpoint
  (`Ledger.SetTSAURL`, LG-303) decides *where* timestamps come from
  and is still resolved on every tick, so the next tick after a retune
  still dials the live URL, and the trust root (`Ledger.SetTSATrustCert`,
  LG-302) decides *who* is trusted.
- `GET /entries/verify` gains a `tsa` section (`configured`, `anchors`,
  `trusted`, `last_anchor`), and the Reconcile report's `audit_chain`
  section gains `tsa_anchors`, `tsa_anchor_ok`, `tsa_anchor_error`:
  every stored token is cryptographically re-verified and replayed
  against the live chain, so a journal rewritten after the TSA
  countersigned it — the wholesale-rewrite attack this feature exists to
  detect — surfaces there. An offline verifier is available for
  third-party audit: `ledger.VerifyTimestampAnchors(dir, trusted)`.
- `ledger_tsa_anchors_total` counts successful anchors in `/metrics`
- Every *new* anchoring also appends a `chain_anchored` op to the
  hash-chained audit log (`chain_seq`, `head_hash`, `tsa_url`, `gen_time`,
  `serial`, `tsa_token`), so deleting `tsa_anchors.jsonl` cannot erase all
  evidence that an anchor happened — the LG-32 chain still attests to it.
  Idempotent re-anchors of an unchanged head emit no new op.
  (manual requests and worker ticks alike).

### Audit chain archiving (`ledger.ExportChainSegment`)

For long-lived ledgers the audit chain grows one link per Post forever.
`Ledger.ExportChainSegment(fromSeq, toSeq, dir)` (Go API) writes a cold
segment to `dir` as a gzip JSONL archive (`chain-segment-<from>-<to>.jsonl.gz`,
one link per line: `seq`, `entry_id`, `prev_hash`, `hash`) plus a JSON
manifest (`chain-segment-<from>-<to>.manifest.json`). The snapshot is
taken under the read lock and the files are written after it is
released, so a concurrent Post is blocked only for the slice copy, not
for the compression. Both files are fsync'd: a segment archive is a
compliance artifact.

Manifest fields: `format` (`"chain-segment/1"`), `from_seq` / `to_seq`
(1-based chain seqs = ledger versions at Post time), `link_count`,
`segment_head_prev_hash` (the first link's `prev_hash` — the all-zero
genesis marker when `from_seq` is 1), `segment_tail_hash`, the
`export_chain_head_*` snapshot of the live head at export time (seq,
hash, hot-link count), and `exported_at`.

- `Ledger.VerifyChainWithArchives(archivePaths...)` re-verifies the chain
  when its cold prefix lives in archives: each archive's internal
  continuity (contiguous seqs, `prev_hash` links, every link's hash
  recomputed from the in-memory journal), archive-to-archive stitching
  (`segment_head_prev_hash` of each segment equals the previous
  segment's `segment_tail_hash`, the first segment anchored at the
  genesis), and the hot chain stitched onto the last archive's tail.
  With no archives it degrades to the ordinary `VerifyChain` genesis
  check.
- `Ledger.PruneChainPrefix(toSeq)` drops the in-memory links with
  `seq <= toSeq` — but only after re-verifying the archives that cover
  the prefix: a missing or corrupt archive refuses the prune instead of
  destroying the only verifiable copy. Journal entries are kept, so
  balances, statements, and reconciliation are unaffected. After
  pruning, `VerifyChain` fails honestly (the hot chain no longer starts
  at the genesis) and tells you to use `VerifyChainWithArchives`.
- `segment_tail_hash` is the value an external LG-44 anchor checkpoint
  can witness to attest a segment: anchor the segment tail exactly like
  anchoring a chain head. Note that pruning changes the hot chain's
  length, so pre-prune anchors (which record `len(chain)` as their seq)
  report "anchored data lost — chain was truncated" afterwards — the
  honest signal; re-anchor after pruning.

### `POST /reconcile`

The end-of-day reconciliation job. Runs a full read-only scan of the live
ledger under a single read lock — one consistent snapshot — and returns
the report as indented JSON in the response body, ready to archive. A
reconcile run is always `200` even when it finds problems: the findings
live inside the report, not the status code.

```bash
curl -s -X POST localhost:8080/reconcile | tee reconcile-$(date +%F).json
```

Report fields:

| field                  | meaning |
|------------------------|---------|
| `generated_at`         | scan time (the server passes `time.Now()`) |
| `version`              | ledger version at scan time |
| `accounting_equation_ok` | full-ledger equation scan passed (every account: net == debits − credits; globally: debits == credits) |
| `accounting_error`     | the first equation violation, if any (omitted when clean) |
| `trial_balances`       | per-account trial balances for every account ever touched, sorted by account |
| `discrepancies`        | accounts where net != debits − credits, each with `total_debits_cents`, `total_credits_cents`, `net_balance_cents`, `expected_net_cents`, `difference_cents` (`[]` on a healthy ledger) |
| `total_debits_cents` / `total_credits_cents` | ledger-wide sums for at-a-glance balancing |
| `overdraft_protected_accounts` | accounts currently guarded against overdrafts |
| `held_totals`          | per-currency rollup of active authorization holds (`currency`, `held_cents`, `active_holds`), sorted by currency — the cents currently reserved from available balances; expired holds count as inactive |
| `idempotency_keys`     | `ttl_configured`, `ttl`, `total_keys`, and `expired_eligible` (keys older than the TTL, i.e. the next sweep's eviction set) |
| `audit_chain`          | `verify_ok` / `verify_error`, `head`, `links`, plus `head_consistent` — the chain-length == ledger-version check with `consistency_error` when the counters desync |
| `merges`               | every committed account merge, sorted by merge ID: `merge_id`, `from_account`, `to_account`, the per-currency `legs`, and `created_at`. Merged sources stay frozen — cross-check `from_account` against `frozen_accounts` in the same report |
| `splits`               | every committed account split, sorted by split ID: `split_id`, `from_account`, `to_account`, the per-currency `legs`, and `created_at`. Unlike merges, split sources keep operating — nothing here is frozen by the split |
| `entry_links`          | every declared entry link (LG-123), in declaration order: `from_entry_id`, `to_entry_id`, `link_type` (`reversal_of` / `adjustment_of` / `fee_of` / `refund_of` / `mandate_of`), `declared_at`, and `declared_by` — the explicit directed associations between journal entries (for `mandate_of` the `to` endpoint is the mandate's reference record, not a journal entry) |
| `link_chains`          | the `reversal_of`/`adjustment_of` links expanded into per-root adjustment chains, sorted by `root_entry_id`: each chain's `root_entry_id` is the ultimate original entry and `links` lists every correction link reachable from it in declaration order, so the full correction history of an entry audits end to end (`fee_of`/`refund_of`/`mandate_of` links stay out of the chains — they are associations, not corrections — and are disclosed flat in `entry_links`) |
| `mandates`             | every direct-debit mandate (LG-125), sorted by ID: `payer`, `payee`, `max_amount_cents`, `currency`, `frequency`, validity window, effective `status`, plus `total_debits` and `window_debits` usage — the standing pull authorizations and how far each has been drawn |
| `fx_applied`           | `true` when the report carries the opt-in base-currency summary (see below); `false` on a plain scan |
| `base_currency_summary` | the base-currency rollup, present only when `fx_applied` is `true`: `base_currency`, base-currency `total_debits_cents`/`total_credits_cents`, per-currency `conversions`, converted `discrepancies`, the `fx_snapshot` of rates used, `missing_rates`, and `fx_incomplete` |
| `large_tx_reports` | the large-transaction (CTR) reports generated for the report's UTC day (LG-94), sorted by (account, currency, direction): `account`, `day`, `currency`, `direction` (`inflow`/`outflow`), `amount_cents`, `threshold_cents`, `report_currency`, `converted_cents` (+ `conversion_ok`, `rate_version`). Empty when nothing was generated — `POST /reconcile` discloses, it never generates |

#### Base-currency summary (opt-in)

Passing `{"base_currency":"USD"}` in the `POST /reconcile` body folds every
per-currency totals row and every discrepancy through the FX rate table into
one reporting-currency rollup — the number a settlement operator actually
wires. Each currency converts at the rate in effect at scan time
(`floor(amount * num / den)`, the same integer convention as FX transfers,
no float64 on money); the report discloses the exact rate it used per
currency (`fx_snapshot`: `currency`, `rate_num`/`rate_den`, and
`rate_asof_version` — the ledger version at which the rate took effect; the
base currency itself converts at identity `1/1` with version `0`).

Currencies with no `(currency -> base)` rate are never silently skipped:
they are listed in `missing_rates`, the converted figures cover only the
convertible currencies, and `fx_incomplete` is `true` to mark the partial
summary. An invalid `base_currency` is a `400`; an empty body keeps the
legacy report (`fx_applied: false`, no summary key) so existing cron jobs
are unaffected.

```bash
curl -s -X POST localhost:8080/reconcile \
  -d '{"base_currency":"USD"}' | tee reconcile-$(date +%F).json
```

Trimmed summary shape:

```json
"fx_applied": true,
"base_currency_summary": {
  "base_currency": "USD",
  "total_debits_cents": 972,
  "total_credits_cents": 972,
  "conversions": [{"currency": "EUR", "total_debits_cents": 972, "total_credits_cents": 972}],
  "discrepancies": [],
  "fx_snapshot": [{"currency": "EUR", "rate_num": 108, "rate_den": 100, "rate_asof_version": 1}],
  "missing_rates": [],
  "fx_incomplete": false
}
```

#### Signed reconcile export (offline-verifiable)

`POST /reconcile/export` runs the same scan as `POST /reconcile` and
returns a signed package for compliance archival: the deterministic
report plus the anchor key's Ed25519 signature over its canonical bytes,
`{"report": {...}, "signature": "<hex>", "key_id": "<hex>"}`. The request
body is the same optional `{"base_currency": "..."}` as `POST /reconcile`.
A third party holding the operator's public key re-verifies the package
offline — no trust in the ledger's storage, no callback to the server:

1. Take the `report` bytes exactly as received.
2. `message = "LEDGER-RECONCILE-EXPORT/v1:" || report bytes`.
3. Ed25519-verify `signature` against `message`; check `key_id` is the hex
   of the public key's first 8 bytes.

The domain prefix keeps export signatures untransplantable into the
LG-44 anchor protocol and vice versa. The export is read-only (no
version bump, no chain link) and emits a `reconcile_export` audit event
naming the signing key. Without a configured `LEDGER_ANCHOR_KEY` the
endpoint fails closed with `500` — signing is a deployment
precondition, not a request problem.

```bash
curl -s -X POST localhost:8080/reconcile/export | tee reconcile-$(date +%F).signed.json
```

`ledger_reconcile_export_runs_total` counts export requests in `/metrics`.

A clean run looks like (trimmed):

```json
{
  "generated_at": "2026-10-07T18:00:00Z",
  "version": 3,
  "total_debits_cents": 1650,
  "total_credits_cents": 1650,
  "accounting_equation_ok": true,
  "trial_balances": [
    {"account": "cash", "total_debits_cents": 1500, "total_credits_cents": 150, "net_balance_cents": 1350, "version": 3},
    {"account": "equity", "total_debits_cents": 0, "total_credits_cents": 1500, "net_balance_cents": -1500, "version": 3},
    {"account": "fees", "total_debits_cents": 150, "total_credits_cents": 0, "net_balance_cents": 150, "version": 3}
  ],
  "discrepancies": [],
  "idempotency_keys": {"ttl_configured": false, "ttl": "0s", "total_keys": 3, "expired_eligible": 0},
  "audit_chain": {"verify_ok": true, "head": "9f2c…", "links": 3, "head_consistent": true}
}
```

Daily cron example (midnight, keep 90 days of reports):

```cron
0 0 * * * curl -s -X POST localhost:8080/reconcile | tee /var/ledger-reconcile/reconcile-$(date +\%F).json && find /var/ledger-reconcile -name 'reconcile-*.json' -mtime +90 -delete
```

Reports from a healthy ledger are byte-identical when scanned at the same
`generated_at`, so plain `diff` works for day-over-day comparisons.

### Large-transaction reporting (CTR)

Currency Transaction Report generation for compliance (LG-94). The ledger
aggregates every account's UTC-day inflow (debit legs) and outflow (credit
legs) per currency; when one side reaches the configured per-currency
threshold, `POST /compliance/large-tx-reports` generates a report entry
into the structured audit chain (`op: "large_tx_report"`, hash-sealed like
every other audit event).

```bash
curl -s -X POST localhost:8080/compliance/large-tx-reports \
  -d '{"day":"2026-10-15"}'
```

- Thresholds are per currency in that currency's own cents — the CTR
  convention (a USD $10,000 line and a EUR €9,000 line are independent).
  Configure with `LEDGER_LARGE_TX_THRESHOLDS="USD:1000000,EUR:900000"`.
- Every report discloses the converted amount in the reporting currency
  (default USD, `LEDGER_LARGE_TX_REPORT_CURRENCY`), converted at the FX
  table's mid price effective at the end of the report day. A flow
  currency with no live rate is reported anyway with `conversion_ok:
  false` — never silently dropped.
- Generation is read-only (books nothing, never blocks postings) and
  idempotent: regenerating a day replays the stored reports (`duplicate:
  true`) instead of double-reporting. The first generation per
  (account, currency, day, direction) wins — run it as an end-of-day
  batch for complete daily totals. Rows pending dual-control review are
  excluded (no money moved).
- `ledger_large_tx_reports_total` counts newly generated reports (replays
  excluded); the reconcile report's `large_tx_reports` section discloses
  the report day's generated rows.
- `POST /compliance/large-tx-reports/file` moves a generated report to
  `filed` — the compliance officer's mark that the report was delivered
  to the regulator. Filed reports are immutable (refiling is `409`,
  unknown reports are `404`); filing seals the report with a SHA-256
  content hash over its canonical JSON (status `filed` + `filed_at`
  included, so the hash anchors the delivered content at the filing
  instant) and emits a `large_tx_filed` audit event carrying the
  (account, currency, day, direction) key and the hash.
  `ledger_large_tx_filed_total` counts completed filings. Filing is a
  lifecycle seal, not a submission format — like `POST
  /compliance/sar/{id}/file` for suspicious-activity reports, which it
  mirrors; the two filings are orthogonal.
- `GET /compliance/large-tx-reports` lists every stored report — the
  pending-delivery queue — as a `{"reports": [...], "total": N}`
  envelope sorted by (day, account, currency, direction), each row
  carrying its `status` (`generated`/`filed`), `filed_at`, and
  `content_hash` once filed. An empty queue is `[]` with `total: 0`,
  never `null`. The list is read-only (no audit event, no metrics) and
  never resurrects reports the retention sweep already pruned; it
  exists so the queue is visible without regenerating a day (which
  replays as `duplicate: true`) or probing the four-part key one
  report at a time, mirroring `GET /compliance/sar`.
  `?status=generated|filed` narrows the list to one lifecycle state
  (the pending-delivery queue or the delivered set), with `total`
  counting the filtered rows; a missing or empty value lists
  everything, and any other value is `400`. `?account=` narrows to
  one reported account across days, currencies, and both flow
  directions (exact, case-sensitive; surrounding whitespace is
  trimmed, a missing/empty/whitespace-only value lists everything,
  and an unknown account is `[]` with `total: 0`, never `400`) and
  composes with `?status=` as an intersection, `total` counting the
  intersection — the per-account back-trace a regulator inquiry
  asks for. `?currency=` narrows to one currency across accounts,
  days, and both flow directions (exact, case-sensitive, no
  currency normalization; surrounding whitespace is trimmed, a
  missing/empty/whitespace-only value lists everything, and an
  unknown currency is `[]` with `total: 0`, never `400`) and
  composes with `?status=`/`?account=` as the same intersection,
  `total` counting the intersection — the per-currency queue a
  regulator filing run pulls.
  `?direction=inflow|outflow` narrows to one flow side across
  accounts, days, and currencies (surrounding whitespace is
  trimmed, a missing/empty/whitespace-only value lists everything,
  and any other value is `400`) and composes with
  `?status=`/`?account=`/`?currency=` as the same intersection,
  `total` counting the intersection — the per-side review a
  compliance officer runs on inflow or outflow alone.
  `?day=YYYY-MM-DD` narrows to one UTC report day across
  accounts, currencies, and both flow directions (surrounding
  whitespace is trimmed, a missing/empty/whitespace-only value
  lists everything, a valid day with no reports is `[]` with
  `total: 0`, and a malformed or impossible day is `400`) and
  composes with `?status=`/`?account=`/`?currency=`/`?direction=`
  as the same intersection, `total` counting the intersection —
  the per-day retrieval a regulator inquiry asks for.
- `GET /compliance/large-tx-reports/{account}/{day}/{currency}/{direction}`
  reads back one stored report by its four-part key as a
  `{"large_tx_report": {...}}` envelope — status, amount, and, once
  filed, `filed_at` and `content_hash` — without scanning the list.
  It is read-only (no audit event, no version bump). A blank segment,
  a non-canonical or impossible `day`, a `currency` that is not three
  letters after upper-case normalization (a lowercase code reads the
  same report), or a `direction` other than `inflow`/`outflow` is
  `400`; a well-formed key with no stored report — never generated,
  or already pruned by the retention sweep — is `404`. An account
  containing `/` cannot be addressed through this path (the same
  limit as the other single-record reads); the list's `?account=`
  filter still reaches it.

### Suspicious-activity report drafts (SAR/STR)

Suspicious-activity report generation for compliance (LG-188). Where the
CTR machinery above is a pure amount trigger, SAR answers the
complementary question: does the *behavior* look suspicious? `POST
/compliance/sar/draft` assembles a GoAML-compatible draft from the
ledger's existing behavioral risk signals plus two journal-pattern
detectors:

- `VELOCITY_ANOMALY` — the account's rolling-window usage sits in the
  warning band (default 80%) of a configured velocity limit
  (`velocity.go`).
- `DENYLIST_MATCH` — the subject currently matches a denylist entry
  (`denylist.go`).
- `LARGE_TX_FLOW` — the account's UTC-day inflow/outflow reaches a
  configured large-transaction threshold (`ctr.go`); computed from the
  journal, without generating CTR reports as a side effect.
- `STRUCTURING` — a cluster (default ≥ 3) of sub-threshold amounts just
  below a large-tx threshold (default ≥ 75% of it) inside one UTC day —
  the classic placement pattern. The cluster's entries are cited as
  suspicious transactions.
- `RAPID_MOVEMENT` — funds arriving then leaving (default ≥ 80% of
  inflow within 4 hours) — the layering pattern.

```bash
curl -s -X POST localhost:8080/compliance/sar/draft \
  -d '{"account":"acct-1","since":"2026-10-01T00:00:00Z","until":"2026-10-08T00:00:00Z"}'
# → 201 {"id":"SAR-0001","status":"draft","reason_codes":["STRUCTURING",...], ...}
```

- The draft needs at least one sighting — a signal-free window is
  rejected with `422`. Drafting is read-only: it books nothing, bumps
  no version, and is not audited (drafts are working documents).
- `POST /compliance/sar/{id}/file` moves a draft to `filed`. Filed
  reports are immutable (refiling is `409`); filing seals the report
  with a SHA-256 content hash and emits a `sar_filed` audit event
  carrying that hash, sealing the filing into the audit log's hash
  chain (tamper-evident, verifiable with the audit-chain verifier).
- `GET /compliance/sar/{id}` fetches one report; `GET /compliance/sar`
  lists all reports, oldest first, as a `{"reports": [...],
  "total": N}` envelope. `?status=draft|filed` narrows the list to one
  lifecycle state (the pending-delivery draft queue or the filed set),
  with `total` counting the filtered rows so it reconciles against the
  draft/filed stats; a missing or empty value lists everything, any
  other value is `400`, and an empty result is `[]` with `total: 0`,
  never `null`. `?account=` narrows the list to one subject account
  (exact, case-sensitive; empty or whitespace-only lists everything,
  an unknown account is `[]` with `total: 0`) and composes with
  `?status=` as an intersection, `total` counting the intersection.
  `?reason=` narrows to reports carrying one GoAML reason code
  (exact, case-sensitive; empty or whitespace-only lists everything,
  an unknown code is `400`, a valid code no report carries is `[]`
  with `total: 0`) and composes with `?status=`/`?account=` as the
  same intersection. The list is read-only (no audit event, no
  metrics).
- The subject block carries the account's KYC status and risk tier when
  a KYC profile is on file (`kyc.go`); the reporting entity (goAML
  filing institution) is configured with `LEDGER_SAR_REPORTING_ENTITY`.
- Detector tuning is code-config: `WithSARStructuring(ratio, minCount)`,
  `WithSARVelocityWarnRatio(ratio)`, `WithSARRapidMovement(window,
  ratio)` — all fail fast on invalid values, like every other
  risk-control option. The structuring tuning (ratio in (0, 1),
  minCount ≥ 2) can also be revised live with
  `SetSARStructuring(ratio, minCount)` — it governs only subsequent
  drafts, never rewrites a filed report, and is audited as
  `sar_structuring_amended`; like other structural revisions it has
  no HTTP endpoint, and it does not ride snapshots, so a restored
  ledger comes back on the 0.75 / 3 defaults until re-set. The
  velocity warning band (ratio in (0, 1)) can likewise be revised
  live with `SetSARVelocityWarnRatio(ratio)` — it governs only
  subsequent drafts, never rewrites a filed report, and is audited
  as `sar_velocity_warn_ratio_amended`; it does not ride snapshots
  either, so a restored ledger comes back on the 0.8 default until
  re-set. The rapid-movement window and ratio (window > 0, ratio in
  (0, 1]) can likewise be revised live with
  `SetSARRapidMovement(window, ratio)` — it governs only
  subsequent drafts, never rewrites a filed report, and is audited
  as `sar_rapid_movement_amended`; it does not ride snapshots
  either, so a restored ledger comes back on the 4h / 0.8 defaults
  until re-set. The reporting entity can likewise be revised live
  with `SetSARReportingEntity(entity)` — it governs only subsequent
  drafts, never rewrites a filed report, and is audited as
  `sar_reporting_entity_amended`; an empty entity restores the
  default omission, and it does not ride snapshots either, so a
  restored ledger comes back with the field omitted until re-set.
- `ledger_sar_drafts_total` / `ledger_sar_filed_total` count drafts and
  filings.

### `GET /settlement`

The merchant settlement view (LG-43): the end-of-day question a payments
operator asks — for each merchant account, how much money moved today, in
which currency, and does the day's net match what the payment provider's
settlement file says it should be? Aggregation runs under a single read
lock like `POST /reconcile`, so the report describes one consistent point
in time.

- **Merchant dimension**: the account. Each `cells` row aggregates one
  `(account, UTC calendar day, currency)`: `debit_cents`, `credit_cents`,
  `net_cents` (debits − credits), and the `entry_ids` behind the row for
  drill-down, sorted by `(account, currency)`. There is no tag/metadata
  dimension on journal entries, so the channel dimension (e.g. `alipay`,
  `wechat-pay`) is structural config set in the `ledger` package:
  `SetSettlementChannel(account, channel)` (empty channel clears); it does
  not bump the ledger version and survives disaster-recovery snapshots.
  Journal entries marked `PendingReview` are excluded — they are booked
  but not effective, so including them would lie about moved money.
- **Reconciliation alerts**: pass the day's expected nets from the
  provider's settlement file (`?expected=merch-a:USD:2900`, repeatable) and
  opt-in tolerances (`?tolerance=merch-a:USD:100:50` — 100 cents absolute,
  50 bps relative, repeatable). Any `(account, currency)` whose actual
  day-net differs from the expected net beyond its tolerance lands in
  `mismatches` with `difference_cents` (actual − expected) and the
  tolerance that was exceeded. An expectation with no tolerance row uses
  zero tolerance: any nonzero difference alerts. Like `POST /reconcile`,
  alerts are always `200` — the findings live in the report, not the
  status code.
- **Exports**: `?format=csv` downloads the cells view (`day,account,
  channel,currency,debit_cents,credit_cents,net_cents,entry_count,
  entry_ids` with semicolon-joined entry IDs); `?format=sql` downloads a
  **SQL text dump** (`CREATE TABLE` + `INSERT` for `settlement_cells` and
  `settlement_mismatches`). The Go standard library has no SQLite driver,
  so this is deliberately a `.sql` text file, not a `.db` binary — import
  it with a real `sqlite3`:

```bash
curl -s 'localhost:8080/settlement?day=2026-10-10&format=sql' -o settlement.sql
sqlite3 settlement.db < settlement.sql
sqlite3 settlement.db 'SELECT account, currency, net_cents FROM settlement_cells ORDER BY 1,2;'
```

```bash
# JSON report for the day, with one expectation and a tolerance
curl -s 'localhost:8080/settlement?day=2026-10-10&expected=merch-a:USD:2900&tolerance=merch-a:USD:100:0' | head -40
```

Malformed `day` (`YYYY-MM-DD` required), `format`, `expected`, or
`tolerance` values are `400`; the currency codes and tolerance bounds in
`expected`/`tolerance` are validated by the ledger when the report runs
(`abs_cents >= 0`, `0 <= bps <= 10000`).

### `GET /cash-flow` — cash-flow statement (LG-144)

The treasury question at period end: how much cash moved in and out, in
which activity, and does the period's net cash movement reconcile with
the cash accounts' opening and closing balances?
`GET /cash-flow?from=2026-10-01&to=2026-10-31&currency=USD`.

- **Cash-class accounts**: opt-in via `MarkCashAccount(account,
  currency)` in the `ledger` package — an empty currency marks the
  account in every currency, a code scopes it (a multi-currency
  settlement account that is cash-class only in its settlement currency).
  Structural config like the chart-of-accounts registrations: marking or
  unmarking does not bump the journal version, changes are audited
  (`cash_account_marked` / `cash_account_unmarked`), and the marks
  survive disaster-recovery snapshots. A cash account that pays out
  typically stays unregistered from the chart — `chart.go`'s direction
  control rejects crediting an asset-class account — and the mark is
  independent of chart registration either way.
- **Aggregation**: every effective leg on a cash-class account in
  `[from, to]` (UTC calendar days, inclusive) is a cash movement — a
  debit leg is an inflow, a credit leg an outflow. Journal entries marked
  `PendingReview` are excluded (booked but not effective, the LG-43
  settlement convention). The activity comes from the counterparty — the
  other leg's account — and its chart-of-accounts type:
  `revenue`/`expense` → `operating`; `equity`/`liability` →
  `financing`; `asset` → `investing`; unregistered counterparty →
  `operating` (the opt-in chart's honest fallback). Documented
  approximations: a liability counterparty labels working-capital moves
  like trade payables as `financing` (keep payables unregistered to land
  them in `operating`), and under the strict chart direction control
  investing inflows via asset counterparties do not occur (crediting an
  asset is rejected) — the investing leg is typically capex-style
  outflows. A transfer between two cash accounts nets to zero at the
  pool level (gross operating inflow + outflow by the fallback rule).
- **Reconciliation**: the report independently accumulates each cash
  account's opening balance, its period net flow, and its closing
  balance. A cash account whose `closing != opening + net flow` lands in
  `discrepancies` — the same self-consistency role
  `TrialBalanceDiscrepancy` plays in `POST /reconcile`. Aggregation uses
  checked `int64` cents arithmetic: a pathological overflow fails the
  report instead of wrapping.
- **Semantics**: the report is read-only — no version bump, no audit
  event, no journal rows. A ledger with no cash-class marks returns
  `200` with an empty report (zero totals, no discrepancies), not `404`.
  Malformed `from`/`to` (`YYYY-MM-DD` required, `from <= to`), an empty
  or invalid `currency`, or a `format` other than `json`/`csv` are `400`.
  `?format=csv` downloads the per-`(account, activity)` breakdown
  (`from,to,currency,account,activity,inflow_cents,outflow_cents,net_cents,opening_cents,closing_cents`,
  sorted by account, activities in operating/investing/financing order).
  Every `GET /cash-flow` increments `ledger_cash_flow_runs_total` on
  `/metrics`.

```bash
curl -s 'localhost:8080/cash-flow?from=2026-10-01&to=2026-10-31&currency=USD' | head -30
curl -s 'localhost:8080/cash-flow?from=2026-10-01&to=2026-10-31&currency=USD&format=csv' -o cash-flow.csv
```

`GET /cash-accounts` (LG-580) lists the cash-class designations
themselves, sorted by `(account, currency)`, in a
`{"cash_accounts": [...]}` envelope — a row without a `currency`
field is marked in every currency, a row with one is scoped to
that currency. `?account=` narrows to one account exactly;
`?currency=` answers "which accounts are cash-class in this
currency", matching marks scoped to that currency plus
every-currency marks (the `IsCashAccount` semantics); filters
intersect and a no-match filter is an empty list, not a `404`. It
is a pure read: marking and unmarking stay on the Go API
(`MarkCashAccount` / `UnmarkCashAccount`) and no balances are
returned.

`GET /correspondent-fees` (LG-581) lists the configured
correspondent-banking corridor fees themselves, sorted by
`(from_currency, to_currency)`, in a
`{"correspondent_fees": [...]}` envelope — each row is the
flat `cents` charged in the source currency on that corridor.
`?from_currency=` and `?to_currency=` narrow to one side of
the corridor (case-insensitive); filters intersect and a
no-match filter is an empty list, not a `404`. It is a pure
read: setting or removing a fee stays on the Go API
(`SetCorrespondentFee`, where zero removes the corridor) and
no estimate is run.

`GET /fx-rate-breakers` (LG-582) lists the configured FX
rate-move circuit breakers themselves, sorted by
`(from_currency, to_currency)`, in a
`{"fx_rate_breakers": [...]}` envelope — each row carries the
pair's `max_deviation_bps` budget, its anchored mid
(`anchor_num`/`anchor_den`, `anchor_version`) and
`tripped`/`tripped_at` (zero time while untripped), with
`tripped_rate_num`/`den` and `tripped_deviation_bps` once a
breaker has tripped.
`?from_currency=` and `?to_currency=` narrow to one side of
the pair (case-insensitive; a malformed code is a `400`);
filters intersect and a no-match filter is an empty list, not
a `404`. It is a pure read: setting or resetting a breaker
stays on the Go API (`SetFXRateBreaker` /
`ResetFXRateBreaker`) and no live rate is evaluated, so
listing can never trip a breaker.
`GET /fx-rate-breakers/{from}/{to}` (LG-638) reads back the
one breaker for a directional pair in a
`{"fx_rate_breaker": {...}}` envelope, same row shape as the
list; an unconfigured pair (including the reverse direction)
is a `404` here where the list filter goes empty, and the
read is equally pure — it evaluates no live rate, so it can
never trip the breaker it reports.

`GET /settlement-cutoffs` (LG-583) lists the configured
per-currency settlement cutoffs themselves, sorted by
`currency`, in a `{"settlement_cutoffs": [...]}` envelope —
each row carries the currency's `cutoff` wall-clock time
(`"HH:MM"`) and its `timezone` (an IANA name; `"UTC"` when
configured without one), the table behind end-of-day
reconciliation and funds-arrival expectations.
`?currency=` narrows to one currency (case-insensitive; a
malformed code is a `400`), and a no-match filter is an
empty list, not a `404`. It is a pure read: setting or
clearing a cutoff stays on the Go API
(`SetSettlementCutoff` / `ClearSettlementCutoff`) and no
next window is derived.
`GET /settlement-cutoffs/{currency}` (LG-639) reads back the
one cutoff for a currency in a `{"settlement_cutoff": {...}}`
envelope, same row shape as the list; an unconfigured
currency is a `404` here where the list filter goes empty,
and the read is equally pure — it derives no next window.

`GET /anchor-checkpoints` (LG-584) lists the audit-chain
anchor checkpoints themselves, oldest first, in a
`{"anchor_checkpoints": [...]}` envelope — each row carries
the anchored `seq` and `head_hash`, `anchored_at`, the
signing `key_id` and the `signature`, so an external
auditor can check the anchored sequence and which key
attested each head without reading `checkpoints.jsonl` off
disk; a ledger with no anchor key configured is an empty
list, not an error. `?key_id=` narrows to one signing key
(case-insensitive; an unknown or malformed ID is an empty
list, not a `404`). It is a pure read: anchoring stays on
`POST /entries/anchor` and no signature is verified.

`GET /fx-rate-overrides` (LG-585) lists every manual FX
rate override ever proposed, sorted by
`(from_currency, to_currency)`, in a
`{"fx_rate_overrides": [...]}` envelope — pending, active,
rejected and expired alike, each row carrying the proposed
price (`num`/`den`), the market snapshot it deviated from
(`market_num`/`market_den`), `reason`, `proposer`,
`approver`, `status`, `ttl` and its active window
(`expires_at`/`approved_at`, zero time while pending), so the
maker-checker override book is auditable out of process.
`?from_currency=` and `?to_currency=` narrow to one side of
the pair and `?status=` to one lifecycle state
(`pending`/`active`/`rejected`/`expired`), all
case-insensitive; filters intersect, a malformed currency
code or unknown status is a `400`, and a no-match filter is
an empty list, not a `404`. It is a pure read: proposing,
approving or rejecting an override stays on the Go API
(`SetRateOverride` / `ApproveRateOverride` /
`RejectRateOverride`) and no expiry sweep is run.
`GET /fx-rate-overrides/{from}/{to}` (LG-637) reads back the
one override ever proposed for a directional pair in a
`{"fx_rate_override": {...}}` envelope, the same row shape as
the list; both segments are case-insensitive three-letter
codes (malformed is a `400`), and a pair never proposed —
including the reverse direction — is a `404`, where the list
filter goes empty. It is likewise a pure read with no expiry
sweep: an active override past its `expires_at` that no sweep
has marked yet reads back its stored `active` status.

`GET /liquidity-alert-thresholds` (LG-586) lists every
configured low-liquidity alert floor, sorted by
`(account, currency)`, in a
`{"liquidity_alert_thresholds": [...]}` envelope — each
row carrying `account`, `currency` and `threshold_cents`,
so the intraday-liquidity alert configuration is auditable
out of process. `?account=` narrows to one account and
`?currency=` to one currency (case-insensitive); filters
intersect, a malformed currency code is a `400`, and a
no-match filter is an empty list, not a `404`. It is a
pure read: setting or clearing a threshold stays on the
Go API (`SetLiquidityAlertThreshold` /
`ClearLiquidityAlertThreshold`), no alert is evaluated,
and no live net position or breach verdict is returned.


`GET /review-delegations` (LG-587) lists every
non-revoked approver vote delegation, sorted by
`(scope, review, principal, delegatee)`, in a
`{"review_delegations": [...]}` envelope — each row
carrying `scope`, `review_id` (when review-scoped),
`principal`, `delegatee`, `granted_at` and `expires_at`
(when set), so who may vote in whose place on the
review/quorum/chain paths is auditable out of process.
`?scope=` narrows to one voting path (case-insensitive;
anything but `review`/`quorum`/`chain` is a `400`) and
`?principal=` / `?delegatee=` narrow by exact name;
filters intersect and a no-match filter is an empty list,
not a `404`. Expiry is lazy: a lapsed delegation stays
listed until revoked, though it can no longer back a
vote; revoked delegations never appear. It is a pure
read: granting or revoking stays on the Go API
(`DelegateVote` / `RevokeDelegation`) and no vote is
cast.

`GET /interest-tiers` (LG-588) lists the installed
tiered deposit-rate ladder in ascending `min_cents` order
(first band at zero), in a `{"interest_tiers": [...]}`
envelope — each row carrying `min_cents` and `rate_bps`,
so the deposit pricing bands are auditable out of process
instead of being inferred from `interest_tiers_set` audit
events. With no ladder configured the list is empty
(`[]`, never `null`), not a `404`. It is a pure read:
setting or clearing the ladder stays on the Go API
(`SetInterestTiers`), no tiered accrual is triggered, and
no per-account accrued-interest estimate is returned.

`GET /rebate-tiers` (LG-589) lists the installed
maker-rebate ladder in ascending `min_volume_cents` order
(first band at zero), in a `{"rebate_tiers": [...]}`
envelope — each row carrying `min_volume_cents` and
`rebate_bps`, so a maker can check which band a monthly
volume lands in against the whole table instead of only a
per-account quote. With no ladder configured the list is
empty (`[]`, never `null`), not a `404`. It is a pure
read: setting or clearing the ladder stays on the Go API
(`SetRebateTiers`), no quote or settlement is triggered,
and no per-maker volume, wash-trade or settled-month data
is returned.

`GET /posting-rules` (LG-590) lists the installed
automatic posting rules in registration order (evaluation
order, deliberately not re-sorted), in a
`{"posting_rules": [...]}` envelope — each row carrying
`name`, `event_kind`, `legs`, and `min_amount_cents` /
`currency` / `account_prefix` when set, so which derived
legs a transfer, capture or sweep event may book is
auditable out of process. `?event_kind=` narrows to one
event kind (`transfer`/`capture`/`sweep`, case-insensitive;
anything else is a `400`) and `?currency=` narrows by
currency (case-insensitive; a malformed code is a `400`);
filters intersect, a no-match filter is an empty list, and
a rule with no currency set matches any currency filter,
since it fires on events in every currency. With no rules
installed the list is empty (`[]`, never `null`), not a
`404`. It is a pure read: replacing the rule set stays on
the Go API (`SetPostingRules`), no rule is evaluated, no
derived entry is booked, and no trigger history or
per-rule stats are returned.


`GET /timestamp-anchors` (LG-591) lists the loaded TSA
timestamp anchors oldest first, in a
`{"timestamp_anchors": [...]}` envelope — each row
carrying `seq`, `head_hash`, `anchored_at`, `tsa_url`,
`gen_time` and `serial`, so an external auditor can check
sequence continuity and issuing authorities across the
whole anchoring history instead of only the latest anchor
in `GET /entries/verify`. The `token` field is omitted
(the base64 DER stays in `tsa_anchors.jsonl` for offline
verification). `?tsa_url=` narrows to one issuing
authority (exact match) and `?min_seq=` narrows to anchors
at or after that chain length (a non-numeric or negative
value is a `400`); filters intersect and a no-match filter
is an empty list. With no anchors loaded the list is empty
(`[]`, never `null`), not a `404`. It is a pure read: no
new anchoring is triggered, no token is verified, and no
TSA endpoint or trust certificate is configured over HTTP.

`GET /closed-periods` (LG-592) lists the currently locked
accounting periods (`YYYY-MM`) sorted ascending, in a
`{"closed_periods": [...]}` envelope, so an operator can
verify out of process exactly which months are locked
after a close instead of probing postings one by one or
reading the auto-close plan list. With nothing locked the
list is empty (`[]`, never `null`), not a `404`. It is a
pure read: it closes and reopens nothing, triggers no
auto-close plan, and returns no per-period entry
statistics; closing and reopening stay on
`POST /periods/{id}/close` and `/reopen`.

`GET /gift-card-movements?card_no=` (LG-593) lists one
card's movement log (issue, redeem, and breakage rows with
`kind`/`card_no`/`amount_cents`/`balance_cents`/`at`) in
append order, in a `{"gift_card_movements": [...]}` envelope,
so support can verify a single card's balance history out of
process instead of trusting the current balance alone.
`card_no` is required: a missing or blank value is a `400`,
never an unfiltered dump of every card's movements; an
unknown card number is an empty list (`[]`, never `null`),
not a `404`. It is a pure read: it issues and redeems
nothing, triggers no breakage sweep, and returns no
cardholder identity; issuing and redeeming stay on the
Go API.

`GET /gift-cards/{card_no}` (LG-614) reads back one card's
current record (`card_no`/`currency`/`face_cents`/
`balance_cents`/`breakage_cents`/`status`/`issued_at`/
`last_activity_at`) in a `{"gift_card": {...}}` envelope, so
support can tell an exhausted card from an expired one and
verify the confirmed breakage and residual balance out of
process instead of inferring state from the movement log
alone. An unknown card number is a `404` — unlike the
movements list above, which answers an unknown card with an
empty list. Terminal exhausted and expired cards stay
readable. It is a pure read: it issues and redeems nothing,
triggers no breakage sweep, and returns no cardholder
identity; issuing, redeeming, and breakage stay on the
Go API.

`GET /deferred-revenue-movements?contract_id=` (LG-594)
lists one contract's movement log (receive, recognize, and
terminate rows with
`kind`/`contract_id`/`amount_cents`/`status`/`actor`/`at`)
in append order, in a
`{"deferred_revenue_movements": [...]}` envelope, so finance
can verify how a single contract's `recognized_cents`
accumulated out of process instead of reconstructing it from
the audit log. `contract_id` is required: a missing or blank
value is a `400`, never an unfiltered dump of every
contract's movements; an unknown contract is an empty list
(`[]`, never `null`), not a `404`. It is a pure read: it
receives, recognizes, and terminates nothing, and returns no
customer identity beyond the movement rows' own fields;
receiving and recognizing stay on the Go API.

`GET /expense-movements?expense_id=` (LG-595) lists one
claim's movement log (submit, approve, reject, and reimburse
rows with `kind`/`expense_id`/`amount_cents`/`status`/
`actor`/`at`) in append order, in a
`{"expense_movements": [...]}` envelope, so finance can
verify who approved a single reimbursement and when it was
paid out of process instead of reconstructing it from the
audit log. `expense_id` is required: a missing or blank
value is a `400`, never an unfiltered dump of every claim's
movements; an unknown claim is an empty list (`[]`, never
`null`), not a `404`. It is a pure read: it submits,
approves, rejects, and reimburses nothing, and returns no
employee identity beyond the movement rows' own `actor`
field; submitting and deciding stay on the Go API.
`GET /expenses/{id}` (LG-633) reads back one claim itself
in an `{"expense": {...}}` envelope — `amount_cents`,
`currency`, `category`, `status`, `approver`, and the
reimbursement `entry_id` — so a claim number can be checked
without reconstructing it from the movement rows; unlike
the movement list, an unknown number is a `404`
(`ledger: expense not found`), not an empty list, so a
mistyped number is distinguishable. It is likewise a pure
read.

`GET /loyalty-movements?account=&program=` (LG-596) lists
one (account, program) pair's points movement log (issue,
redeem, and expire rows with
`kind`/`account`/`program`/`points`/`cash_cents`/
`cash_account`/`at`) in append order, in a
`{"loyalty_movements": [...]}` envelope, so support can
verify how a single account's points balance changed and
what expired into breakage out of process instead of
reconstructing it from the audit log. Both `account` and
`program` are required: a missing or blank value for either
is a `400`, never an unfiltered dump of every account's
movements; an unknown (account, program) pair is an empty
list (`[]`, never `null`), not a `404`. It is a pure read:
it registers no program, issues and redeems no points,
triggers no expiry sweep, and returns no cardholder
identity beyond the movement rows' own fields; issuing,
redeeming, and expiring stay on the Go API.

`GET /payout-charge-requests?payout_id=` (LG-597) lists one
payout's recorded MT191 charge requests
(`msg_id`/`payout_id`/`currency`/`amount_cents`/`details`/
`status`/`actor`/`applied_at`) in apply order, in a
`{"payout_charge_requests": [...]}` envelope, so the operator
can see the pending decision queue for a payout out of
process instead of only learning of a request when it was
applied. `payout_id` is required: a missing or blank value is
a `400`, never an unfiltered dump of every payout's requests;
an unknown payout (or one with no requests recorded) is an
empty list (`[]`, never `null`), not a `404`. It is a pure
read: it decides nothing, debits no charge, and posts no
entry; applying a request stays on `POST /exports/mt191/apply`
and any approval or refusal is a separate operator action.

`GET /payout-charges?payout_id=` (LG-598) lists one payout's
recorded MT190 charge advices
(`msg_id`/`payout_id`/`currency`/`amount_cents`/`value_date`/
`details`/`actor`/`applied_at`) in apply order, in a
`{"payout_charges": [...]}` envelope, so finance can
reconcile a correspondent bank's fee advices against a
payout out of process instead of only learning of an advice
when it was applied. `payout_id` is required: a missing or
blank value is a `400`, never an unfiltered dump of every
payout's advices; an unknown payout (or one with no advices
recorded) is an empty list (`[]`, never `null`), not a
`404`. It is a pure read: an advice is evidence, not a debit
instruction, so it posts no entry and debits no charge;
applying an advice stays on `POST /exports/mt190/apply`.

`GET /mt202-charges?mt202_ref=` (LG-599) lists one MT202
instruction's recorded MT290 charge advices
(`msg_id`/`mt202_ref`/`currency`/`amount_cents`/`details`/
`actor`/`applied_at`) in apply order, in a
`{"mt202_charges": [...]}` envelope, so finance can reconcile
a correspondent bank's fee advices against an MT202 out of
process instead of only learning of an advice when it was
applied -- the MT202-side counterpart of
`GET /payout-charges`. `mt202_ref` is required: a missing or
blank value is a `400`, never an unfiltered dump of every
MT202's advices; an unknown MT202 (or one with no advices
recorded) is an empty list (`[]`, never `null`), not a
`404`. It is a pure read: an advice is evidence, not a debit
instruction, so it posts no entry and debits no charge;
applying an advice stays on `POST /exports/mt290/apply`.

`GET /rebate-settlement?month=` (LG-600) lists one month's
stored maker-rebate accrual schedule
(`account`/`month`/`volume_cents`/`tier_index`/`rebate_bps`/
`rebate_cents`/`wash_excluded_cents`/`wash_excluded_trades`)
in account order, in a `{"rebate_settlement": [...],
"settled": bool}` envelope, so finance can reconcile what
each maker accrued -- and what wash volume was excluded --
out of process instead of only seeing the schedule when the
month was settled. `month` is required: a missing or blank
value is a `400`, never an unfiltered dump, and a malformed
month (not `YYYY-MM`) is a `400`. The `settled` flag
distinguishes an unsettled month (`200` `[]`,
`settled=false`, not a `404`) from a settled zero-activity
month (`200` `[]`, `settled=true`). It is a pure read: it
settles nothing, closes no month, and prices no quote;
settling stays on the Go API (`SettleMakerRebates`).

`GET /report-runs?schedule_id=&limit=` (LG-601) lists one
report subscription's bounded run history
(`schedule_id`/`run_seq`/`kind`/`due_at`/`fired_at`/
`status`/`error`/`report_bytes`/`skipped_runs`), newest
first, in a `{"report_runs": [...]}` envelope, so
compliance can check out of process whether a recurring
report actually ran, why a run failed, and how many nominal
runs were skipped. `schedule_id` is required: a missing or
blank value is a `400`, never an unfiltered dump. `limit`
is optional: absent or `0` lists the whole retained
history, a non-integer or negative value is a `400`. An
unknown schedule is a `404`, while a known schedule with no
runs yet is `200` `[]`, never `null`. It is a pure read: it
triggers no sweep, generation, or delivery, and returns run
metadata only -- never the report body or the sink
credential; creating/pausing/cancelling subscriptions stays
on the Go API.

`GET /report-schedules/{id}` (LG-615) reads back one report
subscription itself (`kind`/`params`/`interval` as a duration
string/`next_run_at`/`ends_at`/`sink`/`status`/`run_seq`/
`created_at`) in a `{"report_schedule": {...}}` envelope, so
operations can tell whether a missing report means the
subscription is paused, cancelled, completed, or pointed at
the wrong sink. An unknown id is a `404`; paused, cancelled,
and completed subscriptions stay readable. The sink returns
only its `url` or `dir` -- the signing secret never
serializes. It is a pure read: it triggers no sweep,
generation, or delivery and returns no report body;
creating/pausing/resuming/cancelling subscriptions stays on
the Go API.

### `GET /tax-report` — tax/VAT report export

The finance team's filing query: `GET
/tax-report?from=2026-10-01T00:00:00Z&to=2026-11-01T00:00:00Z&rule=vat-output:output&rule=vat-input:input`
aggregates derived tax legs (automatic posting rules whose derived
entries carry memo `"rule:<name>"`) per tax rule and currency over the
period — input/output tax totals, per-rule line items, and each rule's
rate snapshot (the bps amount expression, frozen at generation time so
an auditor can reproduce the filing). `exempt_prefix` excludes
tax-exempt counterparties; `currency` filters to one ISO code; `format`
selects `json` (default) or `csv` (deterministic row order).
`sign=true` attaches the LG-44 anchor key's Ed25519 signature over the
report (distinct domain — a report signature never verifies as an
anchor checkpoint); without a configured anchor key a signed request
is `400`, never silently downgraded. The report is read-only: it books
nothing, bumps no version, and appends no audit link. Go API:
`Ledger.TaxReport` with `TaxReportOptions`; `VerifyTaxReportSignature`
checks a report against a public key.

### Settlement cutoff windows

Per-currency settlement cutoff windows (LG-101): the payment-rail reality
behind the settlement view — a currency settles on windows, not
continuously. Configure a wall-clock cutoff per currency (`HH:MM` plus an
IANA timezone, default UTC); a transfer submitted after its currency's
cutoff misses the day's settlement run and is automatically booked for the
next window. The booking is never blocked — the journal commits exactly as
before — only the settlement flag is decided after the commit.

- **Configuration** (Go): `ledger.WithSettlementCutoff("USD", "17:00",
  "America/New_York")` at construction, or
  `SetSettlementCutoff("USD", "17:00", "America/New_York")` at runtime.
  `HH:MM` is strict (`9:05` and `24:00` are rejected) and the timezone
  must load (`time.LoadLocation`) — construction panics on invalid input,
  the setter returns an error, and both paths fail fast like the fee
  schedule. `ClearSettlementCutoff("USD")` removes a currency's window;
  currencies with no cutoff behave exactly as before (zero behavior
  change). Cutoffs are structural config: audited, no journal version
  bump, and they survive disaster-recovery snapshots.
- **Deferral**: a transfer posted strictly after the cutoff is recorded
  with `settlement_status: "scheduled"` on its receipt (before the
  cutoff: `"settled"`), the window it waits for in `settlement_window`,
  and a `transfer_settlement_deferred` audit event (`reason:
  settlement_cutoff`, the cutoff, the window). The cutoff instant itself
  still belongs to the current window.
- **Business-day windows**: windows only land on business days — the LG-95
  holiday calendar (weekend + custom holiday table) is consulted on the
  cutoff date, so a Friday-evening transfer waits for Monday's window and
  a configured holiday pushes it past the holiday. The cutoff clock is
  per-currency wall time; the holiday table is UTC-based by design.
- **Operator flow**: `GET /settlement/next-window?currency=USD` answers
  "when does this currency settle next" (the window in RFC3339, the
  timezone, and `is_today` — whether it is today's still-open cutoff;
  `404` when the currency has no cutoff). `GET /settlement/deferred`
  lists deferred transfers (`?status=scheduled|pending|settled`,
  `?currency=USD` narrows to one currency's cutoff queue and
  intersects with `?status=`);
  `POST /settlement/advance` is the window-open tick (moves every
  scheduled deferral whose window opened to `pending`; idempotent);
  `POST /settlement/deferred/{id}/settle` confirms the run processed the
  transfer (`pending` → `settled`; `409` on a bad transition). The
  lifecycle is strict: `scheduled → pending → settled`, mirroring the
  dual-control review transitions, and every step is a hash-chained audit
  event.
- **Observability**: `ledger_settlement_deferred_total` counts deferred
  transfers; the reconcile report discloses the cutoff config
  (`settlement_cutoffs`) and every deferral (`settlement_deferrals`).

```bash
# When does USD settle next?
curl -s 'localhost:8080/settlement/next-window?currency=USD'
# {"currency":"USD","next_window":"2026-10-19T17:00:00-04:00","timezone":"America/New_York","cutoff":"17:00","is_today":false}

# Window-open tick, then confirm one transfer settled
curl -s -X POST localhost:8080/settlement/advance
curl -s -X POST -H 'x-ledger-actor: ops-chen' localhost:8080/settlement/deferred/tx-cut-1/settle
```

### `GET /aging`

The AR aging view (LG-50): the collections question a payments operator
asks — for each account that owes us money, how old is the outstanding
balance, in which currency, and who is sitting on overdue receivables.
The structural complement to the settlement view: settlement aggregates
one day's *movement*, aging decomposes the outstanding *stock* by age.

- **Unsettled = current balance**: the report attributes each
  `(account, currency)` balance to age buckets — `0-30`, `31-60`,
  `61-90`, `90+` days — measured from each entry's business timestamp
  (`CreatedAt`) to the report's as-of time, so backdated entries age by
  their business date. Only positive balances appear (negative-balance
  accounts are not receivables); `?account=` forces one account's row to
  appear regardless.
- **FIFO attribution**: the outstanding balance is attributed to the
  oldest entries first, and payments retire the oldest lots before newer
  ones — a 90-day-old invoice paid last week does not read as overdue.
  Bucket sums always add up to the current balance. Over-applied credit
  parks at the payment's own age and is consumed by later debits.
  Entries marked `PendingReview` are excluded: they are booked but not
  effective, so including them would break the bucket/balance invariant.
- **Overdue alerts**: overdue is the `61-90` + `90+` buckets.
  `?alert_overdue_cents=1000` flags every reported `(account, currency)`
  whose overdue cents exceed it — one `aging_alert` structured audit
  event per breaching account and one row in the report's `alerts` list;
  `ledger_aging_alerts_total` counts the hits. The threshold is per-call,
  not stored config (like settlement tolerances), and re-fires on every
  scan while in breach — aging is a point-in-time scan, not a crossing
  event. Zero or negative disables alerting. Like `/settlement`, alerts
  are always `200`.

```bash
# Who is overdue, as of a business date, alerting past 1000 cents
curl -s 'localhost:8080/aging?asof=2026-10-10T00:00:00Z&alert_overdue_cents=1000'
# One account's full decomposition
curl -s 'localhost:8080/aging?account=cust-123'
```

Malformed `asof` (RFC3339 required) or `alert_overdue_cents` (integer
required) are `400`.

### Dunning / collections escalation (LG-118)

The aging view reports; dunning acts. On top of the same FIFO
attribution, an opt-in per-`(account, currency)` policy escalates an
overdue receivable through collections levels `L1`/`L2`/`L3` as the
**oldest outstanding lot's age** crosses configurable day thresholds —
so a payment retiring the oldest lot drops the age, exactly like the
aging buckets.

- **Opt-in policy** (Go API: `SetDunningConfig` /
  `ClearDunningConfig`): `{account, currency, level1_days, level2_days,
  level3_days}` with `0 < L1 <= L2 <= L3`. No policy, no escalation —
  the scan iterates only configured pairs.
- **One-way transitions**: `EscalateDunning(now)` derives each pair's
  level from the books and escalates only when the derived level is
  strictly higher than the stored one. A level never moves down — not
  even when the balance hits zero. The operator closes the file with the
  explicit `ResetDunning(account, currency)` after the money comes back.
- **Audit trail**: every escalation emits a `dunning_escalated`
  structured audit event (`account`, `currency`, `level`, `level_label`,
  `previous_level`, `days_past_due`, `overdue_cents`); every reset emits
  `dunning_reset` (with the cleared level); policy changes emit
  `dunning_config_set` / `dunning_config_cleared`.
  `ledger_dunning_escalations_total` counts the escalations. The scan
  itself never bumps the version or writes journal rows.
- **Disclosure**: the reconcile report lists every escalated position
  (`dunning_statuses`), and policies + states survive
  disaster-recovery snapshots like the other structural config.
- **Single-account readback** (`GET /accounts/{id}/dunning`, LG-620):
  one customer's collections position without the full reconcile
  scan, as `{account, currency, active, config, dunning}`. The three
  states stay distinct — no policy for the `(account, currency)` is
  a 404, a configured policy with no escalation is `active: false`
  with `dunning: null` and the thresholds echoed, and an escalated
  position is `active: true` with the full state (level,
  days past due, overdue cents). A paid-off account that was never
  reset still reads `active: true` (one-way, above), and the GET
  never runs the escalation scan — an overdue account nobody has
  scanned yet reads `active: false`. `?currency=` defaults to USD;
  setting/clearing the policy and `ResetDunning` stay on the Go API.

```go
l.SetDunningConfig(ledger.DunningConfig{Account: "cust-123", Currency: "USD",
    Level1Days: 30, Level2Days: 60, Level3Days: 90})
escalated := l.EscalateDunning(time.Now()) // []DunningEscalation, edge-triggered
l.ResetDunning("cust-123", "USD")          // after the money comes back
```

### Receivable invoices (`POST /invoices`, 开票/应收)

Invoices are off-journal receivables: the operator's claim that a payer
account owes a fixed amount in a currency by a due date. They never
appear in entries, the audit chain, or the version counter — but they
drive the collections workflow that dunning escalates on.

- **Lifecycle** (Go API: `IssueInvoice` / `ApplyPayment` / `VoidInvoice` /
  `SweepOverdueInvoices` / `AmendInvoiceDueDate` / `AmendInvoiceMemo` / `AmendInvoiceCurrency` / `AmendInvoiceAmount` / `AmendInvoiceAccount`, or the `POST /invoices*` endpoints): an invoice
  opens as `issued`; `ApplyPayment` retires open invoices **FIFO** — the
  oldest invoice is paid first, a partially covered invoice becomes
  `partial`, a fully covered one becomes `paid`, and any amount beyond
  the open balance is returned as a remainder (an overpayment), never
  silently kept; `SweepOverdueInvoices` moves `issued`/`partial` invoices
  past their due date to `overdue` (the operator's "到期复核"); `VoidInvoice`
  cancels an invoice that never received a payment — a paid invoice
  cannot be voided (`422`), the record must stay for the audit trail.
  `AmendInvoiceDueDate` (`POST /invoices/{id}/due-date`, LG-271) moves an
  open invoice's due date — a paid invoice is rejected (`422`, same
  rejection as voiding one), a voided invoice is rejected (`422`, not
  open); the new date must not precede the issue date, and the sweep,
  the receivables aging, and the dunning escalation all read the new
  date from their next evaluation, so extending an overdue invoice's
  due date ages it as current again (its `overdue` label stays until
  a payment retires it). Amending to the current due date is a no-op;
  the change is audited as `invoice_due_date_amended` and does not
  bump the ledger version. `AmendInvoiceMemo` (`POST /invoices/{id}/memo`, LG-272) revises an
  open invoice's memo — a paid invoice is rejected (`422`, same
  rejection as voiding one), a voided invoice is rejected (`422`, not
  open); a memo over 255 UTF-8 characters is rejected (`400`, the same
  cap as at issue), and an empty memo clears the annotation; amending
  to the current memo is a no-op; the change is audited as
  `invoice_memo_amended` and does not bump the ledger version.
  `AmendInvoiceCurrency` (`POST /invoices/{id}/currency`, LG-276)
  re-denominates an open invoice's currency — a paid invoice is
  rejected (`422`, same rejection as voiding one), a voided invoice
  is rejected (`422`, not open); the new currency must be three
  ASCII uppercase letters (ISO 4217, `400` otherwise — an empty
  currency does not fall back to the default here, an amendment
  names it explicitly); the amount in cents is untouched (no FX
  re-pricing, the payment converts, not the invoice), and the new
  currency governs the next `ListInvoices` filter, `ApplyPayment`,
  and receivables-aging evaluation, so a payment in the old
  currency no longer sees the invoice. Amending to the current
  currency is a no-op; the change is audited as
  `invoice_currency_amended` and does not bump the ledger version.
  `AmendInvoiceAmount` (`POST /invoices/{id}/amount`, LG-282)
  re-prices an open invoice's amount — only an invoice that has
  received no payment can be amended: a paid or partially paid
  invoice is rejected (`422`, the amount locks the moment money
  lands, since the settled cents were priced against the old
  amount), a voided invoice is rejected (`422`, not open); the new
  amount must be positive (`422` otherwise, the same gate as at
  issue); only the amount moves (paid amount, currency, due date,
  memo, account, and status are untouched), and the new amount
  governs the next `ApplyPayment` and receivables-aging evaluation,
  so a payment now retires the invoice against the new face value.
  Amending to the current amount is a no-op; the change is audited
  as `invoice_amount_amended` and does not bump the ledger version.
  `AmendInvoiceAccount` (`POST /invoices/{id}/account`, LG-283)
  re-points an open invoice's payer account — only an invoice that
  has received no payment can be amended: a paid or partially paid
  invoice is rejected (`422`, the settled cents belong to the old
  payer, and moving the invoice would hang them on the new
  account's name), a voided invoice is rejected (`422`, not open);
  the new account must be non-empty (`422` otherwise, the same gate
  as at issue — existence is not checked, at issue or on amendment);
  only the account moves (amount, paid amount, currency, due date,
  memo, and status are untouched), the per-account invoice index
  moves with it, and the new account governs the next
  `ApplyPayment`, `ListInvoices` filter, and dunning evaluation, so
  a payment from the old account no longer sees the invoice.
  Amending to the current account is a no-op; the change is audited
  as `invoice_account_amended` (both accounts in the event) and does
  not bump the ledger version.
- **List filter**: `GET /invoices?status=overdue` (LG-539, Go API
  `ListInvoicesByStatus`) narrows the register to one lifecycle state
  (`issued` / `partial` / `paid` / `overdue` / `voided`) in the same
  `(issued_at, id)` order, composing with `?account=` / `?currency=`
  as an intersection — so collections can pull just the overdue queue
  and finance just the paid set. A missing or empty `status` lists
  everything the other filters select; an unknown value is `400`
  invalid status, never an empty list.
- **Dunning 衔接**: open invoices past due feed the collections
  escalation directly — an overdue invoice is a FIFO lot aged from its
  due date, so a `(account, currency)` with a dunning policy escalates
  on an overdue invoice even when the journal shows no outstanding
  receivable. Not-yet-due invoices never escalate.
- **Disclosure**: the reconcile report carries per-currency
  `receivables_aging` (current / 1-30 / 31-60 / 61-90 / 90+ days past
  due, outstanding cents of open invoices), and the invoice register
  round-trips through disaster-recovery snapshots.

```bash
curl -s -X POST localhost:8080/invoices \
  -d '{"id":"inv-2026-001","account":"cust-123","amount_cents":500000,"due_date":"2026-11-30T00:00:00Z"}'
curl -s -X POST localhost:8080/invoices/apply \
  -d '{"account":"cust-123","currency":"USD","amount_cents":200000}'
# {"applied":[{"invoice_id":"inv-2026-001","applied_cents":200000,"status_after":"partial"}],"remainder_cents":0}
curl -s -X POST localhost:8080/invoices/sweep-overdue   # {"overdue":[...]}
```

### Multilateral netting (`ledger/netting.go`)

The clearinghouse view (LG-56): at cut-off time, given a set of
participant accounts with bilateral obligations already on the books,
what is the smallest set of transfers that settles everybody? A
participant's net position in a currency is its current net balance —
positive means net creditor (to receive), negative means net debtor (to
pay) — and netting runs per currency, isolated like the accounting
equation. The greedy plan repeatedly matches the largest creditor
against the largest debtor for `min(claim, debt)`; each leg zeroes at
least one participant, so the transfer count is always ≤ N−1 (N =
account count), with any leftover residual owed to or from parties
outside the set.

`NetPositions(accounts)` computes the positions (read-only);
`PlanNetting(sessionID, accounts)` builds the read-only plan;
`PostNetting(sessionID, accounts)` books every leg in one atomic batch
through the full Post gate order (validation → idempotency replay →
chart direction → frozen → overdraft → daily-limit → period), so any
failing leg rejects the whole session with zero bookings. The session
key is deterministic (`netting:<sessionID>`): reposting returns the
original `NettingReport` — before/after positions plus the per-leg
detail (from/to/amount/currency/entry ID) — with `duplicate: true` and
books nothing new.

```go
report, err := l.PostNetting("cutoff-2026-10-11", []ledger.AccountID{"merch-a", "merch-b", "merch-c"})
// report.Transfers: [{from_account:"merch-a", to_account:"merch-b", amount_cents:..., currency:"USD", entry_id:"cutoff-2026-10-11/net/USD/0"}, ...]
// report.Before / report.After: per-(account, currency) net positions around the settlement
```

Over HTTP, `GET /netting/plan?session_id=&accounts=` previews
the plan read-only before cut-off (LG-608): `session_id` is
required, `accounts` is a required comma-separated participant
list (items trimmed; an empty list, an empty item, or a
duplicate is 400 with the accessor's error passed through),
and the `{"netting_plan": {...}}` envelope carries
`{session_id, accounts, before, transfers, after}` with empty
slices as `[]`, never null. Unknown accounts are not 404 — a
zero position is simply omitted, as the accessor reports it.
The preview books nothing, registers no session idempotency
key, emits no audit event, and moves no version: the same
`session_id` can be previewed repeatedly and still be settled
for real under that ID afterwards. Booking a settlement over
HTTP is not offered on this route.

### RTGS liquidity-saving queue (`ledger/gridlock.go`)

The RTGS view (LG-202): a payment arrives, the payer's account is
short, and the payment cannot settle — yet. It is not dropped and not
partially settled; it waits in full in a queue, and the queue
periodically looks for a set of waiting payments that can settle
together. `NewGridlockQueue()` creates the queue; `Enqueue(payment)`
admits one instruction (ID, payer, payee, positive amount, currency —
empty means USD), validating shape only: admission is the operator's
routing decision, and a payment ID is single-use for the queue's life,
so a settled payment can never re-enter and double-book.
`Resolve(l, currency)` settles the maximal feasible set in that
currency as one atomic batch through `PostBatch`, and leaves the rest
queued. Feasibility uses the RTGS zero floor, independent of the
ledger's opt-in overdraft protection: a payer may pay only out of a
non-negative simulated balance, and the greedy fixpoint — repeatedly
apply any payment whose payer can currently pay, in queue order, until
no progress — finds a maximal feasible set (any feasible ordering can
start with any currently payable payment, so the fixpoint loses
nothing). A zero-balance cycle stays queued for a funding decision:
netting obligations down is the netting session's job (LG-56), not
this queue's, which settles instructions at full value. Payments
touching frozen or closed accounts are skipped for that run so one
blocked account cannot stall the queue; any other gate failure fails
the whole run closed with the queue untouched. Currency isolation is
absolute: a resolution only ever looks at, simulates, and settles
payments in its own currency. The queue is in-memory operational state
(like the auto-sweep rules) and does not round-trip through snapshots;
settled batches survive as journal rows carrying their batch ID.

```go
q := ledger.NewGridlockQueue()
q.Enqueue(ledger.QueuedPayment{ID: "rtgs-1", From: "bank-a", To: "bank-b", AmountCents: 10000, Currency: "USD"})
res, err := q.Resolve(l, "USD")
// res.Settled: payments settled in settlement order; res.Remaining: still queued, in queue order
// res.BatchID / res.EntryIDs ("gridlock:<payment ID>"): the atomic batch that settled them
```

### Group cash pooling (`ledger/cash_pooling.go`)

The treasury view (LG-203): at cut-off, every participant's positive
balance concentrates into a header account in one atomic batch,
leaving each participant at zero and the header holding the net
amount. `NewCashPool(id, header, participants, currency)` validates
the group (non-empty ID and header, at least one participant, distinct
participants, header not a participant); `Run(l)` sweeps every
positive balance to the header through `PostBatch`, so any failing leg
— a frozen participant, a closed account, any other gate — rejects the
entire run with zero bookings: either every participant lands at zero
or nobody moves. A participant in debit fails the run closed rather
than being skipped or funded: funding a deficit is a lending
decision, not a concentration run, and this module never makes it
silently. Participants already at zero are listed in the report, not
swept (a zero leg would be rejected by the journal). The report
carries the header position re-read from the books — balance before,
total swept, balance after — plus per-leg entry IDs
(`cashpool:<pool>:<run>:<participant>`), so a later run that sweeps
the same participant again never collides with an earlier run's rows.
Unlike the auto-sweep rules (LG-178, one source under one trigger)
pooling sweeps many participants at once to zero, and unlike the
hierarchy rollup (LG-19, a read-only sum) it moves money. The pool
definition is in-memory operational state and does not round-trip
through snapshots; the journal rows of a run do.

```go
pool, _ := ledger.NewCashPool("group-1", "treasury", []ledger.AccountID{"sub-a", "sub-b"}, "USD")
rep, err := pool.Run(l)
// rep.TotalCents: net amount concentrated; rep.Legs: per-participant sweeps
// rep.HeaderBalanceBefore / rep.HeaderBalanceAfter: the header position, re-read from the books
```

### Net settlement batches (`ledger/clearing.go`)

The workflow container around netting (LG-135): where multilateral
netting nets on-book positions at cut-off, a clearing batch collects
off-book transfer intents over time — payouts queued through the day,
marketplace seller settlements, payroll legs — and settles them later in
one atomic batch. `OpenClearingBatch(id, legs, key)` validates and stores
the intents without touching the journal, so the operator sees exactly
what will move before anything moves.

`SettleClearingBatch(id, now)` aggregates the legs per (account,
currency), then books the minimal greedy transfer set (largest debtor
against largest creditor per currency, deterministic by account ID) in
one atomic batch through the full Post gate order — any failing leg
rejects the whole batch before the first mutation, the batch stays
`open`, and zero partial rows land, so a retry after fixing the cause is
safe. Settlement legs follow the transfer convention on the netted
amounts: the net payee is debited, the net payer credited. Net entry
IDs are deterministic (`clearing/<batch-id>/<n>`) and carry
`BatchID: "clearing/<batch-id>"`, so a retried settle replays through
the shared entry idempotency namespace instead of double-booking.

Lifecycle: `open → settled | cancelled`. `CancelClearingBatch` discards
an open batch's intents (nothing was ever journaled); cancelling a
settled batch is rejected. Every transition is audited
(`clearing_batch_open`, `clearing_batch_settled`,
`clearing_batch_cancelled`). Re-settling a settled batch returns it
unchanged. `Reconcile` lists every batch (`id`, `status`, `legs`,
`currencies`, `settled_at`) on the report, so the operator can always
see which batches produced the rows on the books. `GET /clearing-batches`
lists every batch in full (legs, status, settled `entry_ids`),
sorted by ID, with `?status=` (`open`/`settled`/`cancelled`) and
`?currency=` (any leg in that currency) filters intersecting;
it is a pure read — opening, settling, and cancelling stay on
the Go API. `GET /clearing-batches/{id}` reads back one batch
(full legs, status, settled `entry_ids`) in a
`{"clearing_batch": {...}}` envelope for an operator holding a
batch ID from an audit event or the reconciliation summary;
unknown IDs are 404 and the read is pure (no settle, no cancel,
no audit event). Like netting
sessions, batches are in-memory only and do not round-trip through
disaster-recovery snapshots — the journaled net rows do.

```go
batch, err := l.OpenClearingBatch("payouts-2026-10-19", []ledger.ClearingLeg{
    {ID: "l1", From: "marketplace", To: "seller-a", AmountCents: 10000, Currency: "USD"},
    {ID: "l2", From: "marketplace", To: "seller-b", AmountCents: 5000, Currency: "USD"},
}, "")
// batch.Status == "open", nothing journaled yet
settled, err := l.SettleClearingBatch("payouts-2026-10-19", time.Now())
// settled.Status == "settled", settled.EntryIDs == ["clearing/payouts-2026-10-19/1", ...]
```

### Disaster-recovery snapshots (`ledger/snapshot.go`)

The ledger can be exported to a JSONL disaster-recovery snapshot and
rebuilt from it. The export is a library-level API (no HTTP endpoint —
backups are an operator concern, taken from the process embedding the
ledger):

```go
var buf bytes.Buffer
if err := l.ExportSnapshot(&buf); err != nil { /* ... */ }
// buf now holds one JSON object per line:
//   {"record":"meta",...}                 exactly one, always first (carries merkle_root)
//   {"record":"entry",...}                journal entries, in Post (chain) order
//   {"record":"link",...}                 audit-chain links, seq 1..N
//   {"record":"hold",...}                 authorization holds
//   {"record":"idempotency","namespace":"entry|transfer|hold|capture|sweep",...}
//   {"record":"config",...}               frozen/overdraft/hierarchy/fee-policy/TTL
```

The export holds the read lock for its whole duration (one consistent
point in time) and is byte-deterministic for identical state, so
`sha256sum` fingerprints work for backup verification.

`ImportSnapshot` rebuilds a fully working ledger from a snapshot:
balances, totals, and indexes are refolded from the journal in chain
order, holds and all five idempotency-key namespaces are restored with
referential checks, and operational config (frozen accounts, overdraft
guards, sub-account hierarchy, transfer fee policy, idempotency TTL,
settlement channel mappings) comes
back intact. The import finishes with a full audit-chain verification —
a rewritten amount, spliced link, reordered journal, or dangling registry
reference rejects the whole import (`ErrSnapshotInvalid`); no
half-restored ledger is ever returned.

The operator's pre-promotion check is to rerun reconciliation against the
restored copy:

```go
restored, err := ImportSnapshot(bytes.NewReader(snapshotBytes))
if err != nil {
    log.Fatalf("backup failed verification: %v", err) // do NOT promote
}
report := restored.Reconcile(time.Now())
// report.AccountingEquationOK && report.AuditChain.VerifyOK => safe to promote
```

#### Balance Merkle inclusion proofs (`ledger/merkle.go`, `GET /accounts/{id}/merkle-proof`)

Snapshots anchor the balance sheet, not just the journal. At export
time the ledger builds a deterministic Merkle tree over every
`(account, currency) -> balance` leaf and writes the root into the
snapshot header (`meta.merkle_root`):

- **Leaves** are sorted by `(account, currency)`; each leaf encodes
  `u64be(len(account)) || account || u64be(len(currency)) || currency || i64be(balance_cents)`
  (length-prefixed so `"a"+"bc"` cannot alias `"ab"+"c"`).
- **Leaf hash**: `SHA-256(0x00 || leaf encoding)`; **inner nodes**:
  `SHA-256(0x01 || left || right)` — the `0x00`/`0x01` domain
  separators are second-preimage protection, so a leaf hash can never
  be mistaken for an inner hash.
- An odd level's last node pairs with itself (documented, not
  folklore); an empty ledger commits to the all-zero "genesis" root.
- Pure standard library (`crypto/sha256`) — no third-party crypto.

`GET /accounts/cash/merkle-proof[?currency=EUR]` returns the account's
inclusion proof: the committed balance, its leaf index, the sibling
hash path, and the root — everything an offline verifier needs:

```bash
curl -s localhost:8080/accounts/cash/merkle-proof
# {"account":"cash","currency":"USD","balance_cents":1000,"version":42,
#  "merkle_root":"9f2c...","leaf_index":3,"leaf":"...","leaf_encoding":"...",
#  "siblings":["ab12...","34cd...",...]}
```

The proof is verified with `ledger.VerifyMerkleProof(root, proof)`,
a pure function — no ledger, no network. A rewritten balance, a
spliced sibling, a swapped leaf index, or a wrong root all fail
verification, so a tampered snapshot is caught even by an auditor who
never sees the live ledger. Unknown accounts 404 (no committed
balance to prove); `?currency=` defaults to USD; proofs are counted
in `ledger_merkle_proof_queries_total`.

The root also travels with the snapshot version into the sealed
audit trail: the periodic backup worker's `snapshot_backup` audit
event carries `merkle_root` alongside `version_after`, so
`GET /audit/verify` proves exactly which root was committed for which
snapshot version. This rides the audit log's own hash chain — the
per-post journal chain (`VerifyChain`) is untouched: no new journal
link type, no changed link semantics.

On import, `ImportSnapshot` recomputes the root from the refolded
balances and rejects the snapshot (`ErrSnapshotInvalid`) when the
header's `merkle_root` does not match — a header rewritten after
export cannot be promoted. Snapshots written before this feature
carry no `merkle_root` and import unchanged (the check is skipped).

#### Incremental snapshots (`ledger/incremental.go`)

For bandwidth-efficient backup and replica sync, the ledger can export
only what changed since a base version:

```go
var delta bytes.Buffer
if err := l.ExportIncrementalSnapshot(&delta, baseVersion); err != nil { /* ... */ }
// delta holds:
//   {"record":"meta","base_version":N,...}   exactly one, always first
//   {"record":"entry",...}                   journal entries with seq > N, in chain order
//   {"record":"link",...}                    their audit-chain links
//   {"record":"hold",...}                    full holds section
//   {"record":"idempotency",...}             full idempotency registries (all five namespaces)
//   {"record":"config",...}                 current operational config (incl. FX rates)
```

The journal is the volume — that is what stays incremental. Holds,
registries, and config are compact state, always carried whole, which
keeps the merge rules simple: the replica applies the delta with
`ImportIncrementalSnapshot`:

```go
if err := replica.ImportIncrementalSnapshot(bytes.NewReader(deltaBytes)); err != nil {
    log.Fatalf("delta rejected: %v", err) // replica untouched — re-sync from its actual version
}
```

Continuity is the core invariant: the delta's `base_version` must equal
the replica's current version. A delta from an older version (overlap) or
a newer version (gap) is rejected with `ErrSnapshotInvalid` — a replica
that missed a delta re-syncs from the base it actually has, never skips.
New entries must be absent from the replica; the staged links are proven
to hash onto the replica's chain head before anything is committed (a
splice, reorder, or tampered entry fails there); holds and idempotency
rows merge (identical rows merge cleanly, conflicting rows reject the
import); and the config section carries the latest operational config.
The import finishes with a full audit-chain verification over old and new
links. Every section is validated before the first mutation, so a
rejected delta leaves the replica untouched. An empty delta
(`baseVersion == current version`) is legal and syncs config/registry
state with no new journal rows.

A full `ImportSnapshot` explicitly refuses a meta carrying `base_version`,
so the two snapshot kinds can never be confused.

#### Snapshot version diff (`ledger/snapshot_diff.go`, `GET /snapshots/diff`)

Two backup versions of the same ledger can be compared without
restoring either: `GET /snapshots/diff?from=<v1>&to=<v2>` loads both
versions from the backup directory (`LEDGER_SNAPSHOT_BACKUP_DIR`) and
returns the difference in three dimensions — per-(account, currency)
**balances**, journal **entries** by ID, and **frozen** risk-control
state (including timed-freeze deadlines) — each as added / deleted /
changed rows:

```bash
curl -s 'localhost:8080/snapshots/diff?from=120&to=168'
# {"from_version":120,"to_version":168,
#  "balances":{"added":[...],"deleted":[...],"changed":[{"account":"cash","currency":"USD","from_cents":1500,"to_cents":1800,"delta_cents":300}]},
#  "entries":{"added":[...],"deleted":[],"changed":[]},
#  "frozen":{"added":[],"deleted":[{"account":"acct-f"}],"changed":[]}}
```

Version resolution reuses the backup files directly: a full snapshot at
exactly the requested version is imported, otherwise the newest full
snapshot at or below the version is loaded and incremental deltas are
applied in continuity order until the version is reached — the same
`ImportIncrementalSnapshot` gap/overlap rules apply, so a version no
backup chain can construct is a `404` (`ErrSnapshotVersionNotFound`),
never a guessed state. The diff is purely read-side: both versions are
loaded into fresh in-memory ledgers, so nothing is written to the live
ledger, the audit log, or the backup directory. Served diffs are
counted in `ledger_snapshot_diffs_total`. Unconfigured backup directory
→ `404` fail-closed; missing or non-numeric `from`/`to` → `400`.

### Multi-tenant isolation (`ledger/tenant.go`)

One process can serve many isolated tenants (merchants, business units):
every tenant gets its own ledger — accounts, journal entries, idempotency
keys, the audit hash chain, freezes, limits, holds, and all other state
are namespaced by construction, so a reference that exists only in
another tenant (an account ID, an entry ID, an idempotency key) simply
does not exist in this tenant's ledger. Cross-tenant references behave
as not-found, never as a leak.

HTTP routing selects the tenant two ways (the path prefix wins when both
are given); a request that names no tenant hits the default tenant,
which keeps single-tenant deployments working exactly as before:

```bash
# path prefix …
curl -s -X POST localhost:8080/tenants/acme/entries -d '{"debit_account":"cash",...}'
# … or header
curl -s -H 'X-Tenant: acme' localhost:8080/accounts/cash/balance
# list provisioned tenants (the default tenant reports as "")
curl -s localhost:8080/tenants
# {"tenants":["","acme","globex"]}
```

Tenants are provisioned lazily on first use, built with the same options
the default ledger started with (TTLs, fee policies, review thresholds).
The structured audit log and the domain-event outbox stay process-wide
compliance streams — every event they carry is stamped with its `tenant`
(the default tenant's events carry no tenant field, exactly as before).
Snapshots round-trip per tenant (`TenantStore.Snapshot` /
`TenantStore.Restore`, independent per tenant), `POST /reconcile` reports
per tenant, and `GET /metrics` aggregates ledger counters across tenants
plus `ledger_tenants_total`. Background workers (sweepers, snapshot
backups) keep operating on the default tenant.

Tenant IDs are 1–64 chars of `[A-Za-z0-9._-]`; anything else is a 400
before any ledger is touched.

### Structured audit log (`ledger/audit.go`)

Every mutating operation (`POST`, `POST /transfers`, `POST /sweeps`,
`POST /merges`, holds, freeze/unfreeze) and every `POST /reconcile` run
appends one JSONL event to a configured directory — the compliance trail
of who did what, when, and what changed. Disabled by default; set
`LEDGER_AUDIT_DIR` to enable.

```json
{"ts":"2026-10-09T04:36:23.592704067Z","op":"merge","actor":"PostMerge",
 "trace_id":"merge-2026-10-09","version_before":1,"version_after":2,
 "entry_ids":["merge-2026-10-09/USD"],"accounts":["old-corp","new-corp"],
 "details":{"legs":1},
 "prev_hash":"0000000000000000000000000000000000000000000000000000000000000000",
 "hash":"9f2c…"}
```

- `prev_hash` / `hash` — the tamper-evident hash chain (LG-32): every
  event is sealed at enqueue time with the previous event's hex SHA-256
  (`prev_hash`) and its own seal
  `hash = SHA-256(canonical(entry) || prev_hash)` (standard library
  only; the first entry links the all-zero genesis marker). The link is
  assigned under a mutex at the single ordered enqueue point, so the
  async writer's flush order can never break the chain; a new file's
  first entry points at the previous file's last seal, so rotation and
  gzip archiving carry the chain across files unchanged, and a restart
  recovers the head from the newest sealed entry on disk. Any rewrite,
  deletion, or reorder breaks recomputation — verify with
  `GET /audit/verify`.
- `op` — the operation (`post`, `transfer`, `sweep`, `merge`, `hold`,
  `hold_capture`, `hold_release`, `hold_expire`, `freeze`, `unfreeze`,
  `frozen_auto_released`, `reconcile`).
- `actor` — the in-process ledger entrypoint that performed it
  (`Post`, `PostTransfer`, …). HTTP handlers call through these
  entrypoints; correlate with the HTTP access log by timestamp for
  client attribution.
- `trace_id` — correlates related records: the entry ID for a post, the
  transfer/sweep/merge ID for a compound operation (all of its legs share
  it), the hold ID for hold operations, the account for a freeze, the
  reconciled version for a reconcile run.
- `version_before` / `version_after` — the ledger version bracket around
  the operation. Read-only operations (freeze, reconcile) report a flat
  bracket — the event still proves the log line was written against a
  known ledger state.
- `entry_ids` — the journal entries the operation committed, in commit
  order; empty for operations that book nothing.

Writes are asynchronous and never block the ledger: operations enqueue
into a bounded channel (default 4096, `WithAuditLogQueueSize`), a
background goroutine appends JSONL — one `Write` syscall per line, so
lines are never torn. When the queue is full the event is dropped and
counted (`ledger_audit_dropped_total` — alert on it); a dead disk can
never stall posting. Reads never touch the log, so the read path is
unaffected.

Files rotate daily (UTC, `audit-2006-01-02.jsonl`) and on the size cap
(default 100 MiB, `LEDGER_AUDIT_MAX_BYTES`); rotated files are gzipped in
the background (`audit-2006-01-02.jsonl.gz`). The cap is revisable at
runtime via `ledger.Ledger.SetAuditLogMaxBytes` (LG-301): the new cap
takes effect on the next written event — a current file that already
exceeds a tightened cap is not force-rotated, the next write rotates
it — and the revision is recorded as an `audit_log_max_bytes_amended`
event. The queue capacity is likewise revisable at runtime via
`ledger.Ledger.SetAuditLogQueueSize` (LG-309): a larger capacity takes
effect immediately for the next burst, while a smaller one never drops
buffered events — they are drained and flushed in order — and new
events are dropped by plain channel semantics only while the
(smaller) new channel is full, until the writer works the backlog
down; the revision is recorded as an `audit_log_queue_size_amended`
event (`previous_queue_size` / `queue_size`). The fsync cadence is
likewise revisable at runtime via
`ledger.Ledger.SetAuditLogFlushInterval` (LG-342): the writer syncs
once at the old cadence boundary, then rebuilds its ticker at the new
interval — a revision never swallows a due sync — and the
every-128-events sync is untouched, so a long interval never delays
the write path; the revision is recorded as an
`audit_log_flush_interval_amended` event
(`previous_flush_interval_ms` / `flush_interval_ms`, whole
milliseconds), and the setters return the previous interval. A longer
interval widens the crash-loss window; a shorter one costs more
fsyncs. Filenames are never reused,
so a `.jsonl` and its `.gz` twin always carry identical events.
`ledger.ReadAuditLog(dir, "2006-01-02")` reads a day's files (plain and
gzipped, in order) and skips malformed lines — a damaged audit file never
fails the read; corrupt lines are counted and reported.

**Per-line HMAC signatures (LG-65).** The hash chain proves ordering and
continuity; per-line HMAC-SHA256 proves each line was written by someone
holding the operator key (standard library only). Set
`LEDGER_AUDIT_SIGNING_KEYS` to enable:

```
LEDGER_AUDIT_SIGNING_KEYS="k1:001122…ff,k2:aabb…cc@2026-10-01T00:00:00Z"
```

— comma-separated `id:hexkey` entries with an optional `@<retiredAt
RFC3339>` suffix for rotated-out keys. The first non-retired key signs
new lines; every sealed line carries `{"kid":"k1","mac":"…"}`, the MAC
covering the line's canonical bytes (the key id is domain-separated into
the MAC input, so a signature cannot be transplanted by swapping the kid
header). A retired key still verifies lines written inside
`LEDGER_AUDIT_SIGNING_GRACE` after its retirement (a Go duration string,
default 24h). An invalid value fails startup fast — a misconfigured
signing key never silently runs.

`ledger.VerifyAuditSignatures(dir, keys, grace)` is the offline
verification tool: it replays every audit file (all days, oldest first,
plain and `.gz`) with no ledger instance running, and reports
`{ok, files_checked, lines_checked, signed_lines, unsigned_lines,
bad_lines}` — every bad line pinpointed by file, line number, trace id,
and reason (`corrupt` / `unknown_key` / `key_retired` /
`bad_signature`). Unsigned lines are counted, not failed: without
`LEDGER_AUDIT_SIGNING_KEYS` the log runs in degraded unsigned mode and
records an `audit_signing_disabled` alert as its first trail entry, so a
later verification can tell "never signed" from "signatures stripped".

**Runtime grace revision (LG-348).** `Ledger.SetAuditSigningGrace(d)` (and
the `Ctx` variant, which attributes the operator) revises the retired-key
verification window in place and returns the pre-revision grace. The live
signer is rebuilt immediately from the same key set with the new grace, so
the next verification judges against it; an unsigned ledger only stores
the grace, and the next rotation installs a signer built with it. A
non-positive grace is rejected with `ErrInvalidAuditSigningGrace` — 0 is
not a legal "off" state, it would void all history verification for
retired keys the instant they retire — and the live grace is left
untouched; revising to the current grace is a no-op with no audit event.
The revision is audited as `audit_signing_grace_retuned` carrying
`previous_grace` / `current_grace` (duration strings). A restart restores
the env/default value (24h). Two honest boundaries: offline
`VerifyAuditSignatures` takes an explicit grace argument, so a live
revision changes no offline call; and export manifest signatures still
use the 24h constant, not the revised grace.

**Runtime key rotation (LG-305).** `Ledger.RotateAuditSigningKeys(keys)`
(and the `Ctx` variant, which attributes the operator) installs a new
signing rotation set with no downtime — no restart, no gap in which the
old keys govern. The first non-retired key of the new set signs
subsequent lines; old keys absent from the new set are automatically
carried as retired keys, so offline verification with the full set
(new + retired) still verifies all history rows. The rotation is
audited as `audit_signing_keys_rotated` carrying `previous_key_ids` /
`new_key_ids` / `retired_key_ids` — key ids only, never key material —
and the rotation event itself is signed by the new primary. Invalid
sets are rejected with `ErrInvalidAuditSigningKeys` and leave the old
set untouched: empty sets, all-retired sets, duplicate or empty ids,
empty key material, and a key id that already exists with different
key bytes. Rotating to the current set is a no-op with no audit event.
An unsigned ledger rotates into signing (`Signed()` flips true; old
unsigned rows stay counted, not failed). Key material never lands on
disk — retired keys live only in the in-memory signer — and a restart
restores the env values, so the operator must sync
`LEDGER_AUDIT_SIGNING_KEYS` for a rotation to persist. Two honest
boundaries: offline verification takes an explicit key set, so the
operator must assemble the full set from the rotation event's three id
groups (passing only the new keys makes old rows report
`unknown_key`); and `GET /audit/export`'s manifest signature still
reads the env keys, not the rotated set.

### Domain event outbox (`ledger/outbox.go`) — `GET /events`

The audit log answers "who did what, when". The outbox answers "what
domain facts changed" — an append-only JSONL stream of the ledger's state
changes, for downstream consumers (indexers, notification fan-out,
warehouse loaders). Disabled by default; set `LEDGER_OUTBOX_DIR` to
enable. The two are deliberately decoupled: the audit log records every
operation (including config changes and dry runs that commit nothing);
the outbox records only committed domain facts.

Event envelope — `{seq,type,at,account?,entry_id?,amount_cents?,currency?,details?}`:

```json
{"seq":7,"type":"transfer_posted","at":"2026-10-11T05:56:34Z",
 "account":"alice","entry_id":"tx-2026-001","amount_cents":10000,
 "currency":"USD",
 "details":{"transfer_id":"tx-2026-001","to":"bob","fee_cents":25}}
```

- `seq` — process-global monotonic sequence, assigned inside the commit
  critical section, so seq order is commit order. It is the pagination
  cursor for `GET /events`.
- `type` — the domain fact: `entry_posted` (every committed journal row:
  posts, batches, transfer/fee/FX legs, rule-derived legs, sweep/merge
  legs, reversals, closing and revaluation entries), `transfer_posted`
  (the business envelope — legs first, envelope last, in seq order),
  `hold_created`, `hold_captured`, `hold_released`, `hold_expired`,
  `account_frozen`, `account_unfrozen`, `review_approved`,
  `review_rejected`, `review_expired`, `entry_reversed`.
- `account` — the event's primary account (debit account for
  `entry_posted`, payer for transfers, hold account for holds). The
  `?account=` query filter also matches either leg of an `entry_posted`
  event.
- `details` — event-specific facts (the second leg, memos, batch IDs,
  hold IDs, reviewer names, FX rate provenance). The envelope stays
  stable; details may grow.

Crash semantics — at-least-once, stated honestly: emission is
synchronous inside the commit critical section and each event is
fsync'd before the operation returns success, so a crash can never lose
a committed event (verified by a crash-simulation test that abandons the
outbox handle without closing it). Duplicates are possible on
caller retry across a crash or idempotency-key expiry — consumers must
dedupe on `(type, entry_id)` or tolerate replays. A disk failure at emit
time is counted (`ledger_outbox_dropped_total` — alert on growth) but
never fails the posting; seq gaps on read are the visible symptom.
Unlike the audit log, the outbox carries no hash chain: it is a consumer
stream, not tamper evidence.

Emission points mirror the operation's commit: idempotent replays emit
nothing (the original commit already emitted), pending-review transfers
emit at approval, dry runs emit nothing, and snapshot imports emit
nothing (a restore is not a domain event). Files are one per UTC day
(`outbox-2006-01-02.jsonl`), no size rotation; a restart continues the
seq from the highest value on disk. Corrupt lines are skipped and
counted on read. The fsync-per-event cost applies only when the outbox
is attached; the [Benchmarks](#benchmarks) numbers were measured without
it.

```bash
curl -s "localhost:8080/events?type=transfer_posted&limit=100"
# {"events":[{...}],"next_cursor":"…","corrupt_lines":0}
# 404 {"error":"domain event outbox disabled (LEDGER_OUTBOX_DIR unset)"}
#   — no LEDGER_OUTBOX_DIR configured; fail-closed.
```

`GET /events` query parameters: `since`/`until` (RFC3339, `until`
exclusive), `type` (comma-separated event types), `account`, `limit`
(1–1000, default 100), `cursor` (opaque; the response's `next_cursor`
resumes after it, empty on the last page). Invalid cursors/limits are
`400`.

#### Outbox live tail (`GET /events/stream`)

The pull API above is for catch-up; downstream indexers and
notification fan-out want low-latency push. `GET /events/stream` is
the outbox as **Server-Sent Events**: it first replays every event
after the cursor from the outbox directory (the same store
`GET /events` reads), then switches to live push — every newly
committed event arrives in `seq` order, no polling.

```bash
curl -N localhost:8080/events/stream '?cursor=<opaque>&account=cash'
# : connected
#
# id: 41
# event: entry_posted
# data: {"seq":41,"type":"entry_posted",...}
#
# : ping          <- every 15s, keeps idle connections alive
#                   (default 15s, revisable at runtime, LG-345)
```

Semantics:

- **Resume.** `?cursor=` takes the opaque page cursor; the standard
  `Last-Event-ID` header (the raw `seq` the stream sends as the SSE
  `id`) is accepted too, so `EventSource` clients reconnect with zero
  client code. The subscription is taken before the replay scan, and
  events committed mid-replay are deduped by `seq` — nothing lost,
  nothing duplicated.
- **Filters.** `account` and `type` filter the replay and the live
  push alike (same `account` semantics as `GET /events`: the event's
  account or either leg of an `entry_posted`).
- **Backpressure.** The live subscription is a bounded queue (512
  events by default, revisable at runtime — see below). A consumer
  that falls behind past that is dropped — the
  commit path never blocks on a slow consumer — the stream ends with
  `: slow-consumer-disconnected`, and the consumer reconnects with
  its last id. (This is the Go equivalent of a writableLength guard.)
  Slow-consumer drops are counted by the outbox and readable at
  `GET /events/stream/slow-drops` (`{"slow_drops": N}`, tenant-scoped
  like the stream, 404 fail-closed when the outbox is disabled —
  never a misleading zero; LG-610); open streams are the
  `ledger_outbox_stream_connections` gauge and kicked consumers the
  `ledger_outbox_stream_slow_drops_total` counter on `GET /metrics`
  (distinct from `ledger_outbox_dropped_total`, which counts outbox
  write-queue drops).
- **Heartbeat.** The `: ping` interval is 15s by default and revisable at
  runtime via `SetOutboxStreamHeartbeatInterval` (LG-345, no restart;
  non-positive rejected, same-value a no-op, each real revision recorded
  in the process log with previous/current/actor — not an audit-chain
  event, along LG-334: the audit chain only records ledger-domain events
  and package main has no exported seam to append arbitrary events to
  it); a revision does not survive a restart. The new interval governs
  streams opened after the revision; a stream already open keeps the
  ticker it started with. The heartbeat only sets the keep-alive rhythm:
  events are still pushed the moment they commit, and resume, filters,
  backpressure, and auth are untouched.
- **Buffer capacity.** The slow-consumer queue depth is 512 events by
  default and revisable at runtime via
  `Ledger.SetOutboxStreamBufferSize` (LG-346, no restart; non-positive
  rejected with the live capacity untouched, same-value a no-op, each
  real revision recorded as an `outbox_stream_buffer_size_retuned`
  audit event with previous/current capacities); the new capacity
  governs subscriptions opened after the revision — a stream already
  open keeps the capacity its channel was built with — and a restart
  restores 512. The heartbeat, resume, filters, disconnect policy,
  and auth are untouched.
- **Auth.** Like every `GET` route it needs the `read:ledger` API key
  scope when key enforcement is on; with zero keys configured it is
  fail-open, exactly like `GET /events`. Without
  `LEDGER_OUTBOX_DIR` it 404s fail-closed.
- **At-least-once**, like the outbox itself: consumers dedupe on
  `(type, seq)`.

#### Audit-sink webhook forwarder (`ledger/audit_sink.go`)

An opt-in forwarder that streams the outbox's domain events to an
external endpoint as signed JSON webhooks — for SIEM ingestion,
compliance mirrors, or cross-region replication. Disabled by default;
set `LEDGER_AUDIT_SINK_URL` (and the required `LEDGER_AUDIT_SINK_SECRET`,
see [Environment](#running)) to enable. Like the other background
workers it stays on the default tenant's ledger.

```bash
LEDGER_OUTBOX_DIR=/var/lib/ledger/outbox \
LEDGER_AUDIT_SINK_URL=https://siem.example.com/ledger-hook \
LEDGER_AUDIT_SINK_SECRET='<shared secret>' \
  ./ledger-api-go
```

Delivery contract, stated honestly:

- Every event POSTs as JSON with `Content-Type: application/json`,
  `X-Ledger-Signature: sha256=<hex>` (`HMAC-SHA256(secret, body)`),
  `X-Ledger-Event-Type`, and `X-Ledger-Event-Seq`. A `2xx` advances
  the cursor.
- The sink never touches the posting path: it tails the outbox files
  on its own goroutine, so a slow or dead webhook delays the cursor,
  never a `POST`.
- **At-least-once**: a crash between delivery and the cursor write
  replays the event after restart — downstream must dedupe on
  `(type, seq)`. The cursor persists atomically after each event
  (`<outboxdir>/audit-sink.cursor` by default).
- **First start begins at the current outbox head — history is not
  replayed.** The sink forwards new domain facts; it is not a backfill
  tool.
- **Gaps are possible by design**: an event that exhausts its 10
  retries (1s backoff doubling to 60s) is dead-lettered — recorded as
  an `audit_sink_dead_letter` audit event (with seq, type, attempts,
  last status), counted, and skipped; the cursor moves past it. Alert
  on `ledger_audit_sink_dead_letter_total`.
- A URL without a secret fails startup fast: unsigned webhooks can be
  forged, so the sink refuses to run unsigned. No outbox attached, an
  unavailable outbox directory, or a corrupt cursor file likewise fails
  startup fast rather than silently losing the stream.
- **Runtime retuning.** The four delivery knobs — attempts, initial
  backoff, max backoff, per-attempt HTTP timeout — are revisable in
  place via `(*AuditSink).SetDeliveryPolicy` /
  `SetDeliveryPolicyCtx` (LG-306), without stopping the forwarder:
  the cursor, the queue order, the counters, and the signing secret
  all stay put, a delivery already in flight keeps the policy it
  started with, and only the next delivery reads the new values.
  Each knob is optional (`nil` keeps the live value); an illegal
  merged policy is rejected with `ErrInvalidSinkDeliveryPolicy` and
  the live policy is untouched, and an all-nil or identical revision
  is a no-op that writes no audit event. A real revision lands one
  `audit_sink_delivery_policy_retuned` audit event (per changed
  field, `previous_*`/`current_*` — attempts as integers, durations
  as millisecond integers); the `Ctx` variant attributes the
  operator. A restart restores the startup env values
  (`LEDGER_AUDIT_SINK_MAX_ATTEMPTS`, `LEDGER_AUDIT_SINK_INITIAL_BACKOFF`,
  `LEDGER_AUDIT_SINK_MAX_BACKOFF`, `LEDGER_AUDIT_SINK_HTTP_TIMEOUT`,
  LG-351), so a revision that must survive a restart has to be set
  through those env vars. There is no HTTP endpoint for the revision.
- **Runtime poll-interval retuning.** The idle wait between outbox
  polls (1s by default) is revisable in place via
  `(*AuditSink).SetSinkPollInterval` / `SetSinkPollIntervalCtx`
  (LG-314), without stopping the forwarder: the cursor, the queue
  order, the counters, the signing secret, and the four delivery
  knobs all stay put. The revision is future-only — a sleep already
  in progress keeps running out its old duration (the timer was
  built when the sleep started) and only the next poll cycle uses
  the new value, so tightening the interval never hurries an event
  past the remainder of the sleep the sink is already in. The call
  returns the pre-revision interval; a non-positive interval is
  rejected with `ErrInvalidSinkPollInterval` and the live value is
  untouched (zero is rejected too — a runtime revision never
  silently normalizes to the default), and a same-value revision is
  a no-op that writes no audit event. A real revision lands one
  `sink_poll_interval_retuned` audit event
  (`previous_poll_interval_ms`/`current_poll_interval_ms`, integer
  milliseconds); the `Ctx` variant attributes the operator. A
  restart restores the `LEDGER_AUDIT_SINK_POLL_INTERVAL` env value
  (LG-351), so a revision that must survive a restart has to be set
  through that env var. There is no HTTP endpoint for the revision.
- **Runtime poll-page-limit retuning.** How many events one outbox
  poll pulls (100 by default) is revisable in place via
  `(*AuditSink).SetSinkPollLimit` / `SetSinkPollLimitCtx` (LG-350),
  without stopping the forwarder: the cursor, the queue order, the
  counters, the signing secret, the four delivery knobs, and the
  poll interval all stay put. The revision is future-only — a page
  already fetched delivers in full under the old limit and only the
  next poll uses the new value, so shrinking the page never strands
  an event the sink already holds. The call returns the pre-revision
  limit; a limit below 1 is rejected with `ErrInvalidSinkPollLimit`
  and the live value is untouched (zero is rejected too — a runtime
  revision never silently normalizes to the default), and a
  same-value revision is a no-op that writes no audit event. A real
  revision lands one `sink_poll_limit_retuned` audit event
  (`previous_poll_limit`/`current_poll_limit`, plain integers); the
  `Ctx` variant attributes the operator. A restart restores the
  100-event default — there is no `LEDGER_AUDIT_SINK_POLL_LIMIT` env
  var, so a revision that must survive a restart has to be
  re-applied. There is no HTTP endpoint for the revision.
- **Runtime key rotation.** The signing secret itself is rotatable
  in place via `(*AuditSink).RotateSinkSecret` /
  `RotateSinkSecretCtx` (LG-313), without stopping the forwarder:
  the cursor, the queue order, the counters, and the delivery policy
  all stay put, a delivery already in flight keeps the signature it
  computed at entry (including all its retries), and only the next
  delivery is signed with the new key. The sink is the signer, not
  the verifier, so rotation is an atomic value swap — there is no
  retired-key table and no dual signing. An empty or nil secret is
  rejected with `ErrInvalidSinkSecret` and the live secret is
  untouched; a byte-identical secret is a no-op that writes no audit
  event. A real rotation lands one `sink_secret_rotated` audit event
  carrying only the previous and current SHA-256 hex prefixes (first
  12 characters) — never key material. **Order matters: pre-provision
  the new secret at the downstream (SIEM) before rotating** —
  deliveries after the rotation are signed with the new key
  immediately, and a downstream that has not pre-provisioned it
  fails verification, so those events exhaust their retries into the
  dead letter. A restart restores the `LEDGER_AUDIT_SINK_SECRET` env
  value, so update the env var / secret store alongside the rotation
  for it to persist. There is no HTTP endpoint for the rotation.
- **Runtime target retargeting.** The delivery target URL itself is
  revisable in place via `(*AuditSink).SetSinkURL` /
  `SetSinkURLCtx` (LG-352), without stopping the forwarder: the
  cursor, the queue order, the counters, the delivery policy, and the
  signing secret all stay put, a delivery already in flight keeps the
  target it started with (including all its retries), and only the
  next delivery reads the new URL. The call returns the pre-revision
  URL; an illegal URL (empty, non-http(s), or hostless) is rejected
  with `ErrInvalidSinkURL` and the live URL is untouched, and a
  same-value revision is a no-op that writes no audit event. A real
  revision lands one `sink_url_revised` audit event
  (`previous_url`/`current_url`); the `Ctx` variant attributes the
  operator. The HTTP client is not rebuilt — the URL is not client
  state. A restart restores the `LEDGER_AUDIT_SINK_URL` env value, so
  update the env var alongside the revision for it to persist. There
  is no HTTP endpoint for the revision.

`GET /metrics` exposes `ledger_audit_sink_sent_total`,
`ledger_audit_sink_failed_attempts_total` (network errors and non-2xx
responses, including dead letters' final attempts), and
`ledger_audit_sink_dead_letter_total`.

#### Outbound signed webhooks (`ledger/webhook.go`) — `GET /webhooks/deliveries`

An opt-in subscriber of the domain-event outbox that POSTs selected
domain facts — `transfer_posted` (settled), `review_rejected`,
`pain001_status_changed` (instruction and per-transfer bank-side moves),
or any other outbox event type — to a registry of external endpoints
as HMAC-SHA256-signed JSON webhooks. Where the audit sink above is a
single compliance pipe that tails the outbox files, the dispatcher is a
live notification fan-out: each durably emitted event is pushed to
every enabled endpoint whose event filter matches, on per-endpoint
background workers. Disabled by default; set `LEDGER_WEBHOOKS` (and
`LEDGER_OUTBOX_DIR`, which webhooks require) to enable — see
[Environment](#running).

```bash
LEDGER_OUTBOX_DIR=/var/lib/ledger/outbox \
LEDGER_WEBHOOKS='[{"name":"risk","url":"https://risk.example.com/hooks/ledger",
  "events":["transfer_posted","review_rejected","pain001_status_changed"],
  "secret":"<redacted>"}]' \
  ./ledger-api-go
```

Endpoint object fields: `name` (required, unique), `url` (required,
absolute http(s)), `events` (event-type filter; empty means all),
`secret` (single-key shorthand; `key_id` names it, default `primary`)
or `keys` (a list of `{id, secret, retired_at?}` — the first is the
primary, the rest are retired keys still inside their grace period),
`enabled` (default true), `max_attempts` (default 8),
`initial_backoff`/`max_backoff` (defaults `500ms`/`30s`, Go duration
strings), `http_timeout` (default `10s`), `queue_size` (default 1024),
`key_grace_period` (default `24h`). An invalid value fails startup
fast; an endpoint without key material refuses to register — unsigned
webhooks can be forged.

The per-endpoint queue capacity is revisable at runtime without
re-registering the endpoint (LG-343, `ledger.SetWebhookQueueSize` /
`SetWebhookQueueSizeCtx`, with `ledger.WebhookQueueSize` reporting
the live value): widening takes effect from the next event — a burst
that filled the old queue stops dropping once the wider channel is
installed — and tightening never drops an already-buffered event
(survivors drain in outbox seq order); while the backlog drains, new
events drop by plain channel semantics whenever the smaller channel
is full. A capacity below 1 is rejected with the live capacity
untouched, a same-value revision is a no-op with no audit event, and
every real revision is audited as `webhook_queue_size_retuned`
(endpoint plus `previous_queue_size`/`current_queue_size`). The
revision is future-only — a delivery already in flight keeps the
policy it started with — bumps neither the version nor the audit
chain, and writes no journal entry or outbox event. A restart
restores the construction-time capacity. This is distinct from the
LG-304 delivery knobs (retry/backoff/timeout), the LG-335
signing-key grace window, and the LG-336 delivery-record ring (how
deep the history reads back) — this knob is how deep the live
fan-out buffers. (Payments fintech / backend engineering: outbound
payment-callback fan-out admission buffer.)

Delivery contract, stated honestly:

- Every delivery POSTs the outbox event JSON with
  `Content-Type: application/json`,
  `X-Ledger-Signature: sha256=<hex>` (`HMAC-SHA256(key, body)`),
  `X-Ledger-Key-Id` (which signing key), `X-Ledger-Event-Type`, and
  `X-Ledger-Event-Seq`.
- The posting path never blocks: fan-out uses non-blocking sends into
  per-endpoint bounded queues, so a slow or dead endpoint cannot stall
  `POST /entries` / `POST /transfers`. A full queue drops the event
  (counted) — the outbox stream stays the durable record; webhooks are
  a live fan-out, and a crash loses whatever sat in the in-memory
  queues.
- Retries use exponential backoff (doubling, plus up to +25% jitter)
  up to `max_attempts`. Network errors, `429`s and `5xx` retry; other
  `4xx` are terminal (the receiver rejects the payload — retrying the
  same bytes will not help).
- A delivery that exhausts its retries is recorded as `failed` and
  counted by `ledger_webhook_failures_total` — alert on growth.
- Signing keys rotate without downtime: `RotatingKey` keeps exactly
  one primary (which signs) while retired keys keep verifying for the
  grace period, so in-flight payloads signed with the old key stay
  verifiable. Rotate at runtime via the Go API
  (`dispatcher.RotateKey(endpoint, newID, newSecret)`).
- The four delivery knobs are revisable at runtime without
  re-registering the endpoint (LG-304, `ledger.SetWebhookDeliveryPolicy`
  / `SetWebhookDeliveryPolicyCtx`): pass a partial
  `WebhookDeliveryPolicy` (`MaxAttempts`, `InitialBackoff`,
  `MaxBackoff`, `HTTPTimeout` — nil fields keep the live value) and
  only the knobs you name move. The revision is future-only — a
  delivery already in flight keeps the policy it started with — and
  is validated merged (a bad merged value is rejected with the live
  policy untouched, never silently normalized); an all-nil or
  same-value revision is a no-op with no audit event. Every real
  revision is audited as `webhook_delivery_policy_retuned` (endpoint
  plus `previous_*`/`current_*` per changed field, durations in
  nanoseconds), bumps neither the version nor the audit chain, and
  writes no journal entry or outbox event. There is no HTTP endpoint
  for it. The keys and the enabled gate are not revisable here
  (`RotateKey` owns keys, `SetEnabled` owns the gate; the queue
  capacity is revisable separately, see above) — but the URL and the
  event filter are, see the next bullet. A revision affects every
  tenant sharing the dispatcher. (Payments fintech / backend
  engineering: outbound webhook delivery governance.)
- The delivery target URL and the event subscription are revisable at
  runtime without re-registering the endpoint (LG-353,
  `ledger.ReviseWebhookEndpoint` / `ReviseWebhookEndpointCtx`, with
  `ledger.WebhookEndpoint` reporting the live config): pass a partial
  `WebhookEndpointRevision` (`URL`, `Events` — nil fields keep the
  live value) and only the fields you name move. The revision is
  future-only — a delivery already in flight keeps the target it
  started with (including all its retries), an event already queued
  was matched at fan-out under the old filter and still delivers, and
  only the next delivery and the next fan-out read the new values —
  so the queue, the delivery order, and the delivery records all
  survive it. An empty `Events` list means all types, the same as a
  nil list. The merged endpoint is validated (an illegal URL is
  rejected with `ErrInvalidWebhookEndpointRevision` and the live
  endpoint is untouched, never silently normalized); an all-nil or
  same-value revision is a no-op with no audit event. Every real
  revision is audited as `webhook_endpoint_revised` (endpoint plus
  `previous_url`/`current_url` and `previous_events`/`current_events`
  per changed field — URLs and event-type lists only, never key
  material), bumps neither the version nor the audit chain, and writes
  no journal entry or outbox event. There is no HTTP endpoint for it.
  A restart restores the `LEDGER_WEBHOOKS` values. (Payments fintech
  / backend engineering: outbound webhook receiver migration and
  subscription tuning without dropping queued callbacks.)
- The signing-key grace period is revisable at runtime without
  re-registering the endpoint (LG-335, `ledger.SetWebhookKeyGracePeriod`
  / `SetWebhookKeyGracePeriodCtx`, with `ledger.WebhookKeyGracePeriod`
  reporting the live value): tightening it stops a retired key verifying
  immediately, widening it keeps an un-purged retired key verifiable
  longer — but a key already purged is never revived. A revision is
  future-only for later verifications and purge timing; signatures
  already taken and deliveries already in flight are unaffected, and the
  endpoint worker is not restarted, so no event is lost. Unregister +
  Register still works for a grace change but drops every event fanned
  out while the endpoint is unregistered. A negative grace is rejected
  with the live grace untouched; 0 is a legal strict value (retired keys
  stop verifying at once); a same-value revision is a no-op with no audit
  event. Every real revision is audited as
  `webhook_key_grace_period_retuned` (endpoint plus
  `previous_grace_period_ns`/`current_grace_period_ns`), bumps neither
  the version nor the audit chain, and writes no journal entry or outbox
  event. Restarting restores the grace the endpoint was registered with.
  (This revises the verification window only — `RotateKey` still owns
  the key material, LG-304's four delivery knobs are a separate
  mechanism, and LG-305's audit-log signing-key rotation is a different
  key system.)
- `GET /webhooks/deliveries` queries recent delivery records
  (`event_seq`, `endpoint`, `attempts`, `status`, `last_error`, `at`),
  latest first, with `?endpoint=`, `?status=pending|delivered|failed`,
  and `?limit=` (1–100, default 50). Without `LEDGER_WEBHOOKS` it 404s
  fail-closed.

```bash
curl -s "localhost:8080/webhooks/deliveries?status=failed&limit=20"
# {"deliveries":[{"event_seq":42,"endpoint":"risk","attempts":8,
#   "status":"failed","last_error":"http 500","at":"2026-10-16T09:30:00Z"}]}
```

- The delivery-record ring capacity is revisable at runtime without
  restarting the dispatcher (LG-336, `ledger.SetWebhookMaxRecords` /
  `SetWebhookMaxRecordsCtx`, with `ledger.WebhookMaxRecords` reporting
  the live value): the default is 1024 records — tightening trims the
  oldest records immediately, so the next query already sees the new
  capacity, and widening deepens the look-back window from the next
  delivery on (a record already rolled off stays gone). A capacity
  below 1 is rejected with the live capacity untouched, a same-value
  revision is a no-op with no audit event, and every real revision is
  audited as `webhook_max_records_retuned` (`previous_max_records` /
  `current_max_records`); a restart restores the default 1024. This is
  distinct from the LG-304 delivery knobs (retry/backoff/timeout) and
  the LG-335 signing-key grace window (how long a retired key
  verifies) — this knob is how deep the delivery history reads back.
  (Payments fintech / backend engineering: outbound webhook delivery
  history retention.)

### `GET /audit/verify`

Replays the audit log's hash chain over every audit file — all days,
oldest first, current file plus history including `.gz` archives — and
reports whether it is intact. Each entry's `prev_hash` must equal the
previous entry's `hash`, and each `hash` must recompute from the entry's
canonical serialization; the first entry must link the all-zero genesis
marker. Verification stops at the first break (everything after a broken
link would cascade), and rotation boundaries verify like any other link
because the chain spans files by design.

```bash
curl -s localhost:8080/audit/verify
# {"ok":true,"checked_entries":128,"skipped_lines":0,"files_checked":3,
#  "head":"9f2c…","first_break":null}
# {"ok":false,...,"first_break":{"file":"audit-2026-10-09.jsonl","line":42,
#  "entry_id":"tr-7","expected_prev":"ab…","actual_prev":"cd…",
#  "reason":"prev_mismatch"},...}
```

- `200 {"ok":true,…}` — the chain is intact; `head` is the last seal.
- `200 {"ok":false,"first_break":{…}}` — the chain is broken; `reason`
  is `hash_mismatch` (entry edited in place), `prev_mismatch` (entry
  deleted / files reordered), or `missing_hash` (seal stripped). Like
  `POST /reconcile`, an unhealthy finding is still a 200 — the findings
  live in the body. `skipped_lines` discloses corrupt lines, which are
  skipped, never breaks.
- `404 {"error":"audit log disabled"}` — no `LEDGER_AUDIT_DIR`
  configured; fail-closed.
- Counted by `ledger_audit_verify_total` /
  `ledger_audit_verify_breaks_total` — alert on any nonzero breaks.

### `GET /audit/export`

Builds a read-only snapshot of the sealed audit chain (LG-128): the
audit files for the `?from=&to=` UTC-day range (inclusive,
`YYYY-MM-DD`; omitted means all) are copied byte-for-byte into a temp
dir as `0444` files, and the snapshot's `manifest.json` is streamed
back as the response body. The temp dir is removed after the response —
the endpoint is stateless; operators who need a persistent snapshot
call `ledger.ExportAuditChain` from a small Go program (the ledger
package function is the CLI-usable entry point: pass the audit dir, an
`AuditChainExportOptions{FromDay, ToDay, ExportDir, SigningKeys}`, and
it writes the snapshot plus `manifest.json`).

```bash
curl -s 'localhost:8080/audit/export?from=2026-10-01&to=2026-10-15'
# {"format":"audit-chain-export/1","exported_at":"2026-10-18T08:00:00.1Z",
#  "from_day":"2026-10-01","to_day":"2026-10-15",
#  "files":[{"name":"audit-2026-10-09.jsonl","day":"2026-10-09",
#             "sha256":"9f2c…","size":1234}],
#  "report":{"ok":true,"checked_entries":128,"skipped_lines":0,
#            "files_checked":3,"head":"9f2c…"},
#  "signed":true,"signature":{"kid":"k1","mac":"…"}}
```

Manifest fields:

- `format` — `"audit-chain-export/1"`.
- `exported_at` — export time, UTC RFC3339Nano (informational; excluded
  from the signed bytes).
- `from_day` / `to_day` — the requested range, echoed back.
- `files[]` — one entry per copied file: `name`, `day`, `sha256` (hex
  SHA-256 of the copied bytes, so the snapshot verifies byte-for-byte),
  `size`.
- `report` — `VerifyAuditLog` replayed over the exported copies:
  `ok`, `checked_entries`, `skipped_lines`, `files_checked`, and
  `head` (the seal-chain head hash of the snapshot).
- `signed` / `signature` — the manifest is HMAC-signed with
  `LEDGER_AUDIT_SIGNING_KEYS` when configured (`kid` + `mac` over the
  canonical manifest JSON with `signature` absent and `exported_at`
  blanked — the same convention as per-line audit signing, LG-65); with
  no keys it is honestly recorded as `signed:false` with no signature,
  never a failure.

Semantics worth knowing:

- The export never touches the source audit files — it only reads them.
  A tampered source exports faithfully and the manifest's report shows
  `ok:false`; the export still completes.
- A day range that starts after the log's first day cannot link the
  genesis marker, so `report.ok` is honestly `false` with the break on
  the earliest copied entry (`prev_mismatch`). For a fully verifiable
  export, start the range at the log's first day.
- `200` with `report.ok:false` is still a `200` — like
  `GET /audit/verify`, unhealthy findings live in the body. A bad day
  format is `400`. `404 {"error":"audit log disabled"}` — no
  `LEDGER_AUDIT_DIR` configured; fail-closed.
- Counted by `ledger_audit_export_total` /
  `ledger_audit_export_breaks_total` — alert on any nonzero breaks.

### Audit log retention (`LEDGER_AUDIT_RETENTION_DAYS`)

Compliance regimes require audit trails to be kept for a defined period
— and privacy regimes require them not to be kept forever.
`LEDGER_AUDIT_RETENTION_DAYS` sets the retention window in whole days
(integer; unset or `0` means unlimited retention). A negative or
non-integer value fails startup fast.

At startup the server runs one retention sweep
(`ledger.AuditLog.ApplyAuditRetention`, also callable periodically —
it is idempotent): whole audit files whose UTC day is strictly older
than `(today - retentionDays)` are deleted, plain `.jsonl` and `.gz`
copies alike. The window is revisable at runtime via
`ledger.Ledger.SetAuditLogRetentionDays` (LG-301): the setter runs a
sweep synchronously under the new window, so the revision takes effect
immediately instead of waiting for the next restart, and the revision
is recorded as an `audit_log_retention_days_amended` event (a sweep
failure returns an error while the new window stays installed).
Inside the retention window files are append-only (WORM)
— the sweep never modifies a file, only deletes whole ones past the
cutoff. Files whose day cannot be parsed from the filename are never
deleted, and today's active file is never a candidate.

- Before deleting anything, the sweep records an
  `audit_retention_deleted` event in the trail (`deleted_files`,
  `cutoff_day`, `retention_days`, plus each deleted file's last sealed
  hash so the cut is auditable). The event lands in today's active file,
  which is never deleted. If the event cannot be enqueued the sweep
  aborts and deletes nothing — an unaudited deletion must not happen —
  and startup fails fast.
- Deleting old files truncates the verifiable hash chain: the oldest
  retained file's first entry still links the deleted history's last
  seal, so `GET /audit/verify` reports a `prev_mismatch` at that
  boundary. That break is the expected, documented signal of a
  retention cut — not tampering — and the `last_seals` in the deletion
  event show exactly where the chain was cut.
- `ledger_audit_retention_deletions_total` counts deleted files in
  `/metrics` (synced from the ledgers on every scrape, like the other
  ledger-owned counters).
- A retention of 2+ days keeps the sweep a full day away from the
  background gzip rotation window; at 1 day a file can race the
  midnight gzip and survive one sweep to be caught by the next —
  benign, but use ≥ 2 days for a quiet boundary.

### API key management (`POST /api-keys`, LG-130)

Machine-to-machine authentication for the HTTP API. The ledger
historically had no auth at all (operator endpoints relied on network
posture plus the `x-ledger-actor` header, which is attribution, not
authentication); API keys close that gap for automation
(reconciliation jobs, payout workers) without disturbing the
anonymous-operator flow:

- `ledger.WithAPIKeyAuth()` enables enforcement; the middleware is a
  pure pass-through until then, so existing deployments and tests are
  unaffected.
- `POST /api-keys` mints a key (`{"name","scopes","expires_at?",
  "rate_limit_per_min?"}` → `201 {"key","secret"}`). The secret
  (`lak_` + 64 hex chars) is shown **exactly once** — the ledger stores
  only its SHA-256 hash, so a snapshot/database leak never yields a
  usable credential.
- Scopes are coarse and explicit: `read:ledger`, `write:entries`,
  `write:transfer`, `admin:audit`, `admin:keys` (`admin:keys` implies
  everything). Reads need `read:ledger`; `POST /entries*` needs
  `write:entries`; `POST /transfers` needs `write:transfer`; review
  decisions and every other mutating operator path need `admin:audit`.
- `POST /api-keys/{id}/rotate` (`{"grace_seconds"}`) issues a fresh
  secret for the same identity; the old secret dual-runs through the
  grace window so rolling deployments never drop in flight. `POST
  /api-keys/{id}/revoke` retires immediately (idempotent).
- `GET /api-keys` lists every key's public record (never secret
  material); the optional `?status=active|revoked|expired` narrows
  it to one effective lifecycle state (LG-547) — the still usable
  keys for a security audit, or the revoked/expired cleanup queue —
  matched on the server's lazy predicate, so a key past its expiry
  reads as expired, never active, and a key both revoked and expired
  reads as revoked only. The optional `?scope=` narrows it to the
  keys that effectively grant one scope (LG-549) — matched on
  `HasScope`, so `admin:keys` holders appear under every scope even
  though only `admin:keys` is stored on them (filtering the stored
  scopes array would hide exactly the most dangerous keys), while
  `?scope=admin:keys` matches admin holders only; the two filters
  intersect, with status validated first. For either filter a
  missing or empty value lists everything, any other unknown value
  is `400`, and a valid filter with no match is `{"keys": []}`.
- `ledger.ReviseAPIKey(id, patch)` revises a live key's attributes in
  place — name, scopes, expiry, per-minute rate limit — without
  revoke-and-recreate: the key keeps its identity and its secret (a
  revision never re-issues one), so callers never swap credentials
  and quota history and the audit chain stay intact. A non-nil zero
  `expires_at` clears the expiry (never expires); nil fields leave
  the value untouched. The merged key is re-validated with the same
  gates as creation, a same-value revision is a no-op that writes no
  audit event, and every real revision emits one `api_key_revised`
  event with `key_id` and `previous_*`/`current_*` per changed field
  (operator-attributed via `ReviseAPIKeyCtx`). Tightening the rate
  limit clamps the token bucket to the new cap at once; raising it
  grants no free top-up. No HTTP endpoint — key tuning is in-process
  structural config, like the other runtime revisions.
- Per-key per-minute rate quotas (opt-in) bound a compromised key's
  blast radius; over-quota requests get `429`.
- Every lifecycle change emits a structured audit event
  (`api_key_created` / `api_key_rotated` / `api_key_revoked`) with
  who/what/when — key management itself is tamper-evident. When
  `x-ledger-actor` is absent, requests are attributed as
  `apikey:<name>`.
- Bootstrap: with zero keys issued, `POST /api-keys` is open so the
  first operator key can be minted; everything else is `401` until a
  key exists.
- Keys round-trip through disaster-recovery snapshots (hashes only —
  existing keys keep authenticating after a restore; rotate for fresh
  secrets).
- Metrics: `ledger_api_key_auth_failures_total`,
  `ledger_api_key_creations_total`.

### PII erasure — the right to be forgotten (`POST /pii/erase`, LG-131)

A ledger is append-only by design: journal rows are sealed into a
tamper-evident hash chain, so "deleting" a journaled business note
would destroy the audit property the system is built on. Erasure
therefore works in two layers:

- **Account holder names** (`ledger.SetAccountHolderName`) live in a
  mutable PII registry. Erasing one overwrites the stored bytes with
  cryptographic randomness and drops the record — true deletion, with
  a tombstone left behind.
- **Entry memos** live on sealed journal rows whose bytes the chain
  hash covers. Erasing a memo does **not** rewrite the row (that
  would break `VerifyChain`); instead the erasure is recorded in an
  erasure registry, and every read/export path (`GET /entries`, `GET
  /accounts/{id}/entries`, OFX export) redacts the memo to
  `"[erased]"`. The books stay verifiable, the PII stops being
  disclosed.

Erasure is maker-checker: `POST /pii/erase` (`{"account","fields"}`,
→ `202`) files a pending request; a **different** reviewer must
approve it via `POST /pii/erase/{id}/approve` — self-approval is
rejected with `403` (the LG-126 dual-control convention). `POST
/pii/erase/{id}/reject` terminally rejects. `GET
/pii/erasures?account=` lists the tombstones. `GET
/pii/erasures/{id}` reads back a single request (pending or
terminal) so the second reviewer can inspect it before deciding.

- The erasable field set is a closed whitelist (`holder_name`,
  `memo`). Amounts, accounts, currencies, journal legs — the
  financial facts — can never be erased: requests naming them fail
  with `400`.
- The erasure event itself is appended to the structured audit chain,
  so the chain's hash continuity is preserved — erasure is proven,
  not hidden.
- `GET /audit/export` manifests annotate `erasure_version` /
  `erasure_count`, so downstream consumers can tell whether their
  copy predates an erasure.
- Erasure marks round-trip through disaster-recovery snapshots (a
  restore stays erased); unerased holder names round-trip as working
  data.
- Metrics: `ledger_pii_erasure_requests_total`,
  `ledger_pii_erasures_total`.

### `GET /metrics`

Prometheus-format counters, rendered by hand with the standard library
only (no client library dependency):

```bash
curl -s localhost:8080/metrics
# # HELP ledger_posts_total Total POST /entries requests received.
# # TYPE ledger_posts_total counter
# ledger_posts_total 128
# ledger_idempotency_hits_total 5
# ledger_balance_queries_total 42
# ledger_transfers_total 12
# ledger_transfer_idempotency_hits_total 3
# ledger_transfer_fee_cents_total 310
```

- `ledger_posts_total` — every `POST /entries` request received.
- `ledger_transfers_total` — every `POST /transfers` request received.
- `ledger_idempotency_hits_total` — posts that replayed an existing
  idempotency key (returned the original entry, booked nothing).
- `ledger_transfer_idempotency_hits_total` — transfers that replayed an
  existing idempotency key (returned the original receipt, booked
  nothing).
- `ledger_transfer_fee_cents_total` — total fee cents booked by transfer
  fee legs.
- `ledger_posting_rule_legs_total{rule}` — derived journal legs committed
  by automatic posting rules (LG-132), one series per rule name.
- `ledger_outbox_stream_connections` — currently open
  `GET /events/stream` live tails (gauge).
- `ledger_outbox_stream_slow_drops_total` — live-tail subscribers
  dropped for falling behind their bounded queue (LG-610): kicked
  SSE consumers that must reconnect; synced from the ledgers on
  every scrape, also readable per tenant at
  `GET /events/stream/slow-drops`.
- `ledger_fx_transfers_total` — `POST /transfers` requests that attempted
  a cross-currency transfer, including rejected ones.
- `ledger_period_rejections_total` — journal-writing requests rejected
  with `422` because the entry's timestamp fell in a closed accounting
  period (`POST /entries`, `POST /entries/batch`, `POST /transfers`,
  `POST /sweeps`, `POST /merges`, `POST /holds/{id}/capture`).
- `ledger_dry_runs_total` — what-if dry-run requests received
  (`POST /entries/dry-run`, `POST /transfers/dry-run`,
  `POST /sweeps/dry-run`), including would-be rejections.
- `ledger_fee_estimates_total` — transfer fee estimate requests received
  (`POST /transfers/fee-estimate`), including would-be rejections.
  Estimates are read-only: nothing is booked.
- `ledger_routing_requests_total` — smart-routing requests received
  (`POST /routing/decide`), including infeasible ones.
- `ledger_routing_decisions_total{rail,reason}` — routing decisions by
  rail and reason (`cheapest`, `fastest`, `deadline-cheapest`,
  `only-feasible`, `no-feasible-rail`); every decision is counted once,
  mirroring the `routing_decision` audit events.
- `ledger_sweeps_total` — every `POST /sweeps` request received.
- `ledger_sweep_idempotency_hits_total` — sweeps that replayed an existing
  idempotency key (returned the original receipt, booked nothing).
- `ledger_sweep_fx_total` — every `POST /sweeps/fx` request received.
- `ledger_sweep_fx_idempotency_hits_total` — cross-currency sweeps that
  replayed an existing idempotency key (returned the original receipt,
  booked nothing).
- `ledger_merges_total` — every `POST /merges` request received.
- `ledger_merge_idempotency_hits_total` — merges that replayed an existing
  idempotency key (returned the original receipt, booked nothing).
- `ledger_splits_total` — every `POST /accounts/{id}/split` request received.
- `ledger_split_idempotency_hits_total` — splits that replayed an existing
  idempotency key (returned the original receipt, booked nothing).
- `ledger_reversals_total` — reversal journal entries committed by
  `POST /entries/{id}/reverse` (idempotent replays book nothing new and are
  not counted twice).
- `ledger_revaluations_total` — revaluation journal entries committed by
  `POST /revaluations` (one per account/currency whose carrying value
  moved; no-op runs move it by zero).
- `ledger_batch_total` — every `POST /entries/batch` request received.
- `ledger_batch_idempotency_hits_total` — batches that replayed an
  existing batch idempotency key (returned the original receipt, booked
  nothing).
- `ledger_audit_events_total` — audit-log events written to disk (synced
  from the ledger's audit log on every scrape).
- `ledger_audit_dropped_total` — audit-log events dropped because the
  async queue was full or the log was closed. A growing value means the
  disk cannot keep up — alert on it.
- `ledger_outbox_events_total` — domain events durably written to the
  outbox (synced from the ledger on every scrape).
- `ledger_outbox_dropped_total` — outbox events dropped because the
  outbox was closed or a disk write/fsync failed. A growing value means
  the stream has gaps — alert on it.
- `ledger_audit_verify_total` — `GET /audit/verify` requests that
  executed a full hash-chain verification of the audit log.
- `ledger_audit_verify_breaks_total` — verifications that found a broken
  audit-log hash chain. Any nonzero value is an integrity incident —
  alert on it.
- `ledger_audit_export_total` — `GET /audit/export` requests that built
  an audit-chain export snapshot (LG-128).
- `ledger_audit_export_breaks_total` — audit-chain exports whose
  verification report found a broken chain. Any nonzero value is an
  integrity incident — alert on it.
- `ledger_balance_queries_total` — `GET /accounts/{id}/balance` requests
  served. Snapshot reads are not counted.
- `ledger_balance_at_queries_total` — `GET /accounts/{id}/balance-at`
  requests served.
- `ledger_ofx_exports_total` — `GET /accounts/{id}/ofx` OFX statement
  exports served.
- `ledger_ofx_imports_total` — `POST /ofx/import` OFX statement
  pre-posting imports served, including duplicates and rejected
  payloads.
- `ledger_camt053_imports_total` — `POST /camt053/import` camt.053
  statement pre-posting imports served, including duplicates and
  rejected payloads.
  debit/credit notification imports served, including duplicates
  and rejected payloads.
- `ledger_fednow_pacs008_requests_total` — `POST /fednow/pacs008`
  requests received, including rejected documents.
- `ledger_fednow_postings_total` — FedNow pacs.008 receipt postings
  committed (idempotent replays not counted twice).
- `ledger_fednow_rejections_total{reason}` — per-item pacs.008
  rejections by reason (idempotent replays not counted).
- `ledger_camt054_imports_total` — `POST /camt054/import` camt.054
  debit/credit notification imports served, including duplicates
  and rejected payloads.
- `ledger_statement_queries_total` — `GET /accounts/{id}/statement`
  JSON account statement requests served.
- `ledger_audit_sink_sent_total` — outbox domain events the audit-sink
  webhook forwarder delivered (HTTP 2xx).
- `ledger_audit_sink_failed_attempts_total` — failed audit-sink webhook
  delivery attempts (network errors and non-2xx responses).
- `ledger_audit_sink_dead_letter_total` — events the audit sink gave up
  on after exhausting retries (each recorded as an
  `audit_sink_dead_letter` audit event).
- `ledger_account_closes_total` — `POST /accounts/{id}/close` requests
  that closed an account (idempotent replays are not counted: they close
  nothing new).
- `ledger_closed_rejections_total` — the same set of write requests as
  `ledger_frozen_rejections_total`, rejected with `403` because an
  account involved was closed.
- `ledger_verify_requests_total` — `GET /entries/verify` requests served.
- `ledger_reconcile_runs_total` — `POST /reconcile` requests served.
- `ledger_reconcile_export_runs_total` — `POST /reconcile/export`
  requests served (signed reconcile exports).
- `ledger_large_tx_reports_total` — large-transaction (CTR) reports
  newly generated by `POST /compliance/large-tx-reports` (replays of
  already-generated reports are not counted).
- `ledger_sar_drafts_total` — SAR drafts assembled by `POST
  /compliance/sar/draft`.
- `ledger_sar_filed_total` — SAR filings completed by `POST
  /compliance/sar/{id}/file`.
- `ledger_frozen_rejections_total` — `POST /entries`, `POST /transfers`,
  `POST /sweeps`, `POST /merges`, and hold requests rejected with `403`
  because an account was frozen.
- `ledger_overdraft_rejections_total` — `POST /entries`, `POST
  /transfers`, `POST /merges`, and capture requests rejected with `422`
  because the posting would have overdrawn an overdraft-protected account.
- `ledger_kyc_rejections_total` — `POST /entries`, `POST
  /entries/batch`, and `POST /transfers` requests rejected with `422` by
  the KYC/尽调 gate: an expired profile blocks any amount, and an
  unverified (or pending) account is rejected above the ledger's opt-in
  KYC threshold. Replays never count — the gate runs after the
  idempotency replay check.
- `ledger_daily_limit_rejections_total` — `POST /entries` and
  `POST /transfers` requests rejected with `422` because the posting would
  have taken the account's UTC-day cumulative outflow above its configured
  daily outflow limit.
- `ledger_budget_rejections_total` — `POST /entries`,
  `POST /entries/batch`, `POST /transfers`, `POST /sweeps`, and
  `POST /holds/{id}/capture` requests rejected with `422` because the
  posting would have taken the account's UTC-calendar-month cumulative
  spend above its configured monthly spend budget.
- `ledger_low_balance_breaches_total` — low-balance alert events emitted
  (advisory; the alert never rejects a posting). Synced from the ledger on
  every scrape, like the audit-log counters.
- `ledger_period_closes_total` — every `POST /periods/{id}/close` request
  received, including rejected ones and plain closes without closing
  entries.
- `ledger_closing_entries_total` — period-closing journal entries
  committed by `POST /periods/{id}/close?closing=true`.
- `ledger_period_autocloses_total` — period auto-close plans fired by
  the background sweeper, executed and failed: a failed plan keeps its
  period open, so the count records the fire, not the outcome.
- `ledger_balance_health_violations_total` — balance-health violations
  found by the background health watchdog (advisory integrity signal).
  Synced from the ledger on every scrape. Any nonzero value is an
  incident — alert on it. The watchdog's scan interval is retunable at
  runtime via `HealthWatch.SetInterval` (LG-327); a revision moves only
  the scan cadence — the counters, the three invariant checks, and the
  per-scan coverage keep running unchanged. The per-scan coverage
  itself is a separate live knob: `Ledger.SetHealthWatchWindowDivisor`
  (LG-356) revises how many keys each scan covers (default a quarter,
  divisor 4), audited as `health_watch_window_divisor_retuned`.
- `ledger_fx_rate_stale_total` — `fx_rate_stale` alerts edge-triggered
  by the background FX-rate watch (rates that entered the opt-in warning
  window). Synced from the ledger on every scrape. Revising the live
  warning threshold (`FXRateWatch.SetWarningThreshold`, LG-323) never
  resets this counter — it keeps accumulating across revisions.
- `ledger_fx_rate_expired_total` — `fx_rate_expired` alerts
  edge-triggered by the background FX-rate watch (rates whose expiry
  has passed; transfers for the pair are rejected until a fresh rate is
  installed). Synced from the ledger on every scrape.
- `ledger_fx_rate_overridden_total` — cross-currency transfers converted
  at an approved manual rate override instead of the market rate
  (`fx_rate_overridden` audit events). Synced from the ledger on every
  scrape.
- `ledger_fx_rate_refreshes_total` — market FX rate quotes installed by
  the opt-in provider adapter (`WithFXRateProvider`) through the
  `SetFXRateRat` write path. Synced from the ledger on every scrape.
- `ledger_fx_rate_moved_total` — provider refreshes that changed a
  pair's price (`fx_rate_moved` audit events). Synced from the ledger on
  every scrape.
- `ledger_fx_rate_provider_failed_total` — market FX rate provider fetch
  failures (`fx_rate_provider_failed` audit events); the watch worker
  continues on the next tick. Synced from the ledger on every scrape.
- `ledger_fx_rate_inconsistency_total` — `fx_rate_inconsistent` alerts
  edge-triggered by the background FX-consistency watch (directed
  3-cycles of the rate table whose exact product deviates from 1 beyond
  the opt-in basis-point threshold; advisory only, conversions are never
  blocked). Synced from the ledger on every scrape.
- `ledger_balance_history_snapshots_total` — balance-history snapshot
  ticks completed by the background recorder (see
  `LEDGER_BALANCE_HISTORY_DIR` below). One per tick, not per row — it
  measures that the time series is alive, not its volume.
- `ledger_alias_sets_total` — `PUT /accounts/{id}/alias` requests served
  successfully (alias bindings, rebinds, and clears; rejected binds are
  not counted).
- `ledger_entry_links_total` — entry links declared (see "Entry links"
  above): explicit directed associations between journal entries
  (`reversal_of`, `adjustment_of`, `fee_of`, `refund_of`), including the
  `reversal_of` links `POST /entries/{id}/reverse` and
  `POST /entries/{id}/reverse-partial` declare automatically, plus the
  `mandate_of` links `POST /mandates/{id}/debits` declares (see
  "Direct-debit mandates" above). Idempotent replays of an identical
  link are not counted.
- `ledger_mandate_debits_total` — direct-debit mandate debits posted
  (see "Direct-debit mandates" above): pulls authorized by a mandate
  and booked through the full `POST` validation sequence. Idempotent
  replays of a debit key are not counted.
- `ledger_pain008_exports_total` — `GET /exports/pain008` ISO 20022
  pain.008 direct-debit initiation exports served.
- `ledger_pain008_initiates_total` — `POST /exports/pain008/initiate`
  ISO 20022 pain.008 customer direct debit initiation apply requests
  served, including rejected requests.
- `ledger_camt052_exports_total` — `GET /exports/camt052` ISO 20022
  camt.052 intraday account report exports served, including rejected
  exports.
- `ledger_camt052_imports_total` — `POST /camt052/import` ISO 20022
  camt.052 intraday account report pre-posting imports served,
  including duplicates and rejected payloads.
- `ledger_pacs002_exports_total` — `GET /exports/pacs002` ISO 20022
  pacs.002 FI-to-FI payment status report exports served, including
  rejected exports.
- `ledger_pacs002_applies_total` — `POST /exports/pacs002/apply`
  ISO 20022 pacs.002 FI-to-FI payment status report applies served,
  including rejected reports.
- `ledger_pacs028_exports_total` — `GET /exports/pacs028` ISO 20022
  pacs.028 FI-to-FI payment status request exports served, including
  rejected exports.
- `ledger_pacs028_answers_total` — `POST /exports/pacs028/answer`
  ISO 20022 pacs.028 FI-to-FI payment status request answers served,
  including rejected requests.
- `ledger_camt056_exports_total` — `GET /exports/camt056` ISO 20022
  camt.056 FI-to-FI cancellation request exports served, including
  rejected exports.
- `ledger_camt029_applies_total` — `POST /exports/camt029/apply` ISO
  20022 camt.029 cancellation status report applies served, including
  rejected reports.
- `ledger_camt029_exports_total` — `GET /exports/camt029` ISO 20022
  camt.029 cancellation status report exports served, including
  rejected exports.
- `ledger_camt056_exports_total` — `GET /exports/camt056` ISO 20022
  camt.056 FI-to-FI cancellation request exports served, including
  rejected exports.
- `ledger_camt029_applies_total` — `POST /exports/camt029/apply` ISO
  20022 camt.029 cancellation status report applies served, including
  rejected reports.
- `ledger_camt029_exports_total` — `GET /exports/camt029` ISO 20022
  camt.029 cancellation status report exports served, including
  rejected exports.
- `ledger_gpi_track_queries_total` — `GET /gpi/track/{uetr}` tracking
  queries served.
- `ledger_gpi_advances_total` — `POST /gpi/track/{uetr}/advance`
  operator advances served, including rejected advances.
- `ledger_gpi_links_total` — `POST /gpi/link` transfer-UETR
  associations served, including rejected links.
- `ledger_gpi_tracked_total` — gpi-tracked cross-border payments opened
  (one per payout drafted), synced from the ledger on every scrape.
- `ledger_gpi_settled_total` — gpi-tracked payments that reached `ACCP`.
- `ledger_gpi_rejected_total` — gpi-tracked payments that reached `RJCT`.
- `ledger_sla_breaches_total{rail}` — settlement-SLA breaches by rail
  (LG-185): payouts/transfers still unsettled when their rail's
  settlement SLA expired (fednow/rtp 20s, sepa 24h, swift 48h,
  gpi 24h, all operator-configurable); fired by `POST /sla/check` or
  the background SLA sweeper, synced from the ledger on every scrape.
- `ledger_holds_total` — every `POST /holds` request received.
- `ledger_hold_idempotency_hits_total` — holds that replayed an existing
  idempotency key (returned the original hold, reserved nothing).
- `ledger_hold_rejections_total` — hold-domain requests rejected with
  `422`: insufficient available funds, a capture exceeding the held
  amount, or a capture on a non-active or expired hold.
- `ledger_captures_total` — every `POST /holds/{id}/capture` request
  received.
- `ledger_capture_idempotency_hits_total` — captures that replayed an
  existing idempotency key (returned the original receipt, booked
  nothing).
- `ledger_partial_captures_total` — every
  `POST /holds/{id}/capture/partial` request received.
- `ledger_releases_total` — `POST /holds/{id}/release` requests received.
- `ledger_hold_sweeps_total` — hold-expiry sweeps: `POST /holds/expire`
  requests received plus background hold-sweeper ticks (see
  `LEDGER_HOLD_SWEEP_INTERVAL` below).
- `ledger_term_deposits_total` — term deposits opened:
  `POST /term-deposits` requests received.
- `ledger_term_deposit_idempotency_hits_total` — term-deposit opens
  that replayed an existing idempotency key.
- `ledger_term_deposit_accruals_total` — term-deposit interest accrual
  requests received.
- `ledger_term_deposit_maturities_total` — term-deposit maturity
  requests received.
- `ledger_term_deposit_withdrawals_total` — term-deposit early
  withdrawals received.
- `ledger_term_deposit_sweeps_total` — `POST /term-deposits/sweep`
  requests received.
- `ledger_term_deposit_rejections_total` — term-deposit requests rejected
  (insufficient available funds, not-yet-matured, conflict, …).
- `ledger_payouts_total` — `POST /payouts` requests received.
- `ledger_payouts_settled_total` — payout instructions that reached settled.
- `ledger_payouts_rejected_total` — payout requests rejected
  (maker-checker violations, invalid transitions, statement mismatches,
  Post-gate rejections on the submit/settlement legs).
- `ledger_credit_lines_total` — credit lines granted plus
  reduce/revoke requests received.
- `ledger_credit_interest_accruals_total` — credit-line interest
  accrual requests received.
- `ledger_credit_limit_rejections_total` — postings and accruals rejected
  at the credit-line floor (`ErrCreditLimitExceeded`).
- `ledger_collateral_rejections_total` — postings rejected because a new
  draw would leave utilization uncovered at the required collateral
  coverage ratio (`ErrInsufficientCollateral`).
- `ledger_pacs009_exports_total` — `GET /exports/pacs009` ISO 20022
  pacs.009 FI-to-FI credit transfer exports served, including rejected
  exports.
- `ledger_pacs009_applies_total` — `POST /exports/pacs009/apply` ISO
  20022 pacs.009 FI-to-FI credit transfer applies served, including
  rejected transfers.
- `ledger_pacs010_exports_total` — `GET /exports/pacs010` ISO 20022
  pacs.010 FI-to-FI direct debit exports served, including rejected
  exports.
- `ledger_pacs010_reconciles_total` — `GET
  /mandates/{id}/pacs010/reconcile` camt.054 reconciliation reports
  served, including rejected requests.
- `ledger_pacs010_applies_total` — `POST /exports/pacs010/apply` ISO
  20022 pacs.010 FI-to-FI direct debit applies served, including
  rejected documents.
- `ledger_ubo_sets_total` — `POST /accounts/{id}/ubo` UBO ownership
  declaration installs served, including rejected declarations.
- `ledger_ecl_exposure_requests_total` — `POST /ecl/exposures` requests
  received.
- `ledger_ecl_provision_requests_total` — `POST /ecl/provisions`
  requests received.
- `ledger_ecl_provision_replays_total` — `POST /ecl/provisions`
  requests that replayed an already-booked provision entry for the day.
- `ledger_ecl_provision_rejections_total` — `POST /ecl/provisions`
  requests rejected (no tracked exposure, unconfigured booking
  accounts, dust provision).
- `ledger_ecl_provisions_total` — ECL provision journal entries
  committed (idempotent replays not counted twice).
- `ledger_ecl_stage_migrations_total` — ECL stage migrations recorded
  (`ecl_stage_migration` audit events).
- `ledger_snapshot_backups_total` — successful periodic snapshot backup
  ticks (full and incremental; see `LEDGER_SNAPSHOT_BACKUP_DIR` below).
- `ledger_snapshot_backups_failed_total` — periodic snapshot backup
  ticks that failed after retries.
- `ledger_snapshot_diffs_total` — `GET /snapshots/diff` requests served
  successfully (read-only version diffs between backup snapshots).
- `ledger_merkle_proof_queries_total` — `GET /accounts/{id}/merkle-proof`
  requests served successfully (balance Merkle inclusion proofs).
- `ledger_settlement_runs_total` — `GET /settlement` requests served
  (all formats: `json`, `csv`, `sql`).
- `ledger_settlement_deferred_total` — transfers deferred to the next
  settlement window: transfers posted after their currency's settlement
  cutoff (LG-101).
- `ledger_settlement_next_window_queries_total` — `GET
  /settlement/next-window` requests served.
- `ledger_settlement_alerts_total` — settlement mismatch alerts across
  served settlement reports: the day-end breaks an operator works
  through, not posting rejections.
- `ledger_aging_alerts_total` — AR aging overdue alerts across served
  `GET /aging` reports: accounts whose 61-90 + 90+ day overdue cents
  exceeded the report's alert threshold.
- `ledger_dunning_escalations_total` — collections escalations
  (`dunning_escalated` audit events) fired by `EscalateDunning`. Synced
  from the ledger on every scrape.
- `ledger_period_preflight_runs_total` — every
  `POST /periods/{id}/preflight` request received, including rejected
  ones.
- `ledger_api_key_auth_failures_total` — requests rejected by the API
  key middleware (missing/invalid/expired/revoked credentials,
  insufficient scope, rate-quota denials).
- `ledger_api_key_creations_total` — API keys issued through the HTTP
  API (creations and rotations).
- `ledger_pii_erasure_requests_total` — PII erasure requests filed
  (`POST /pii/erase` requests that passed validation).
- `ledger_pii_erasures_total` — PII erasures executed after
  dual-control approval.

## Running

Requires Go 1.27+.

```bash
go vet ./...
go test -race ./...
go run .                 # listens on :8080; override with PORT, e.g. PORT=9090 go run .
```

Environment:

- `PORT` — listen address (default `8080`).
- `LEDGER_MAX_BODY_BYTES` — max accepted `POST /entries` body in bytes
  (default `1048576` = 1 MiB). Larger bodies are rejected with `413`.
  Entry payloads are tiny, so the default is generous while bounding the
  memory a single request can force the server to buffer. The cap can be
  revised at runtime with `SetMaxBodyBytes` (LG-334, `SetMaxBodyBytesCtx`
  for operator attribution): the new cap governs the next request, a
  request already in flight keeps the cap it started under, a non-positive
  value is rejected with the live cap unchanged, and a restart restores
  this environment value. A revision is recorded only in the process log,
  not the audit chain.
- `LEDGER_IDEMPOTENCY_TTL` — how long idempotency keys are retained, e.g.
  `LEDGER_IDEMPOTENCY_TTL=72h`. Keys older than the TTL are evicted so the
  replay-detection index can't grow forever in a long-running process; the
  journal itself is append-only and never pruned. Pick a TTL longer than any
  client retry window. Unset means keys never expire.
- `SHUTDOWN_TIMEOUT` — how long a graceful shutdown waits for in-flight
  requests to drain after SIGINT/SIGTERM (default `10s`, e.g. `SHUTDOWN_TIMEOUT=30s`).
  New connections are refused immediately; requests already being served run to
  completion or until the timeout.
- `LEDGER_HOLD_SWEEP_INTERVAL` — enables the background hold-expiry
  worker, e.g. `LEDGER_HOLD_SWEEP_INTERVAL=30s`. While enabled, the server
  sweeps lapsed holds on the interval (the same `ExpireHolds` sweep
  `POST /holds/expire` runs, off-journal, version untouched) and counts
  every tick in `ledger_hold_sweeps_total` alongside operator requests.
  The first tick fires after one full interval; SIGINT/SIGTERM stops the
  worker with the server. Unset or invalid means disabled — expiry stays
  lazy by predicate and available on demand via `POST /holds/expire`.
  The live interval can be retuned at runtime in place via
  `HoldSweeper.SetInterval` (LG-318, no restart; non-positive rejected,
  same-value a no-op, each real revision audited as
  `hold_sweep_interval_retuned`); a revision does not survive a restart
  — the env value governs the next start.
- `LEDGER_SLA_SWEEP_INTERVAL` — enables the background settlement-SLA
  clock evaluator (LG-185), e.g. `LEDGER_SLA_SWEEP_INTERVAL=30s`. While
  enabled, the server evaluates the default tenant's open SLA watches on
  the interval (the same `CheckSLAClocks` sweep `POST /sla/check` runs):
  watches past their rail's settlement deadline fire one `sla_breached`
  audit event each and bump `ledger_sla_breaches_total{rail}`. The first
  tick fires after one full interval; SIGINT/SIGTERM stops the worker
  with the server. Unset or invalid means disabled — breaches are
  evaluated on demand via `POST /sla/check`. The live interval can be
  retuned at runtime in place via `SLASweeper.SetInterval` (LG-322, no
  restart; non-positive rejected, same-value a no-op, each real revision
  audited as `sla_sweep_interval_retuned`); a revision does not survive
  a restart — the env value governs the next start.
- `LEDGER_PERIOD_AUTOCLOSE_INTERVAL` — enables the background period
  auto-close worker, e.g. `LEDGER_PERIOD_AUTOCLOSE_INTERVAL=1m`. While
  enabled, the server fires due plans registered with `POST
  /periods/{id}/auto-close` on the interval (executed plans close the
  period through the same path as `POST /periods/{id}/close`; failed
  plans keep their period open and are never retried by the sweeper).
  Every tick's decided plans are counted in
  `ledger_period_autocloses_total`. The first tick fires after one full
  interval; SIGINT/SIGTERM stops the worker with the server. Unset or
  invalid means disabled — periods stay on manual close.
- `LEDGER_FREEZE_SWEEP_INTERVAL` — enables the background freeze-expiry
  worker, e.g. `LEDGER_FREEZE_SWEEP_INTERVAL=1m`. While enabled, the
  server releases timed account freezes whose auto-unfreeze deadline has
  passed on the interval (the same `ExpireFrozenAccounts` sweep; every
  release is a `frozen_auto_released` audit event and bumps
  `ledger_freeze_auto_releases_total`). The first tick fires after one
  full interval; SIGINT/SIGTERM stops the worker with the server. Unset
  or invalid means disabled — release stays lazy on the write path.
  The live interval can be retuned at runtime in place via
  `FreezeSweeper.SetInterval` (LG-319, no restart; non-positive rejected,
  same-value a no-op, each real revision audited as
  `freeze_sweep_interval_retuned` with previous/current interval in
  milliseconds); a revision does not survive a restart — the env value
  governs the next start. Note the distinction the revision preserves:
  the sweeper interval only decides how often the table is scanned, not
  when any single freeze lapses — each account's `frozenUntil` deadline
  is the lazy predicate, and a manual freeze (no deadline) never
  auto-releases.
- `LEDGER_SCHEDULE_SWEEP_INTERVAL` — enables the background
  transfer-schedule worker, e.g. `LEDGER_SCHEDULE_SWEEP_INTERVAL=1m`.
  While enabled, the server fires due transfer schedules on the interval
  (the same `SweepDue` scan: idempotent per-run keys, failed runs
  retried next tick, missed runs skipped) and counts every fired run in
  `ledger_scheduled_transfers_total`. The first tick fires after one
  full interval; SIGINT/SIGTERM stops the worker with the server. Unset
  or invalid means disabled — plans stay registered but never fire until
  the worker is enabled. While running, an operator can retune the live
  scan interval in place via `ScheduleSweeper.SetInterval` (no restart;
  a non-positive revision is rejected, never a silent disable) — see
  "Scheduled transfers" above. The revision does not survive a restart:
  the env value governs the next start.
- `LEDGER_REPORT_SWEEP_INTERVAL` — enables the background report-schedule
  worker, e.g. `LEDGER_REPORT_SWEEP_INTERVAL=1h`. While enabled, the
  server generates due report subscriptions on the interval (the same
  `SweepReportsDue` scan: read-only generation, failed deliveries
  retried next tick, missed runs skipped). The first tick fires after one
  full interval; SIGINT/SIGTERM stops the worker with the server. Unset
  or invalid means disabled — subscriptions stay registered but never
  generate until the worker is enabled. The interval is read once at
  startup; an operator can retune the live sweeper in place via
  `ReportSweeper.SetInterval` (LG-316) without restarting — a restart
  restores the env value, while the revision events stay in the audit
  trail.
- `LEDGER_HEALTH_WATCH_INTERVAL` — enables the background balance-health
  watchdog, e.g. `LEDGER_HEALTH_WATCH_INTERVAL=5m`. Each tick re-checks
  the invariants the write path promises — negative balances on
  overdraft-protected accounts (the only accounts the write path
  guarantees can never go negative; credit-normal accounts legitimately
  carry negative balances), an accounting-equation spot check over a
  rotating slice of the (account, currency) keys — ceil(n/divisor) per
  scan, divisor 4 by default, so full coverage every four ticks — and
  audit-chain/version continuity
  (`len(chain) == version`, head seq in step). Every break is recorded
  as a structured audit event (`balance_health_violation`) and counted
  in `ledger_balance_health_violations_total`. The scan is read-only:
  the watchdog never writes to the books — it verifies the write-path
  gates held, after bugs, bad restores, or config drift. The first tick
  fires after one full interval; SIGINT/SIGTERM stops the worker with
  the server. Unset or invalid means disabled. While running, an
  operator can retune the live scan interval in place via
  `HealthWatch.SetInterval` (LG-327, no restart; a non-positive
  revision is rejected, never a silent disable, and a same-value
  revision is a no-op) — each real revision is audited as
  `health_watch_interval_retuned` with previous/current interval in
  milliseconds. The revision does not survive a restart: the env value
  governs the next start. Note the distinction the revision preserves:
  the interval only decides how often the book is scanned, not how
  much each scan covers — every scan still spot-checks ceil(n/divisor)
  of the (account, currency) keys, and the divisor itself is revisable
  at runtime via `Ledger.SetHealthWatchWindowDivisor` (LG-356, audited
  as `health_watch_window_divisor_retuned`, no restart, never resets
  the rotation cursor) — and the write-path risk gates are untouched.
  The same scan is also readable on demand, without enabling the
  watchdog: `GET /balance-health-violations` (LG-604) lists the
  invariants broken right now, sorted by (check, account, currency),
  in a `{"balance_health_violations": [...]}` envelope (each row
  carries `check`, `account`/`currency` where the check names one,
  check-specific `details`, and `detected_at`) — which account and
  currency breaks which invariant, and by how much, instead of only
  the cumulative counter. A healthy book is `200 []`, never `null`.
  Coverage differs per check: `negative_balance` and
  `version_continuity` run in full on every scan, but
  `accounting_equation` is a rotating spot check — each scan covers
  ceil(n/divisor) of the (account, currency) keys (divisor 4 by
  default), so every key is re-checked at least once every divisor
  scans and a single `GET` does not promise full equation coverage.
  The read is pure: it never emits a `balance_health_violation`
  event or bumps the counter, so polling it cannot inflate the
  incident signal (it advances only the scan rotation cursor, as a
  watchdog tick does).
- `LEDGER_FX_RATE_WATCH_INTERVAL` — enables the background FX-rate
  expiry watch, e.g. `LEDGER_FX_RATE_WATCH_INTERVAL=5m`. Each tick scans
  the rate table, read-only, and edge-triggers `fx_rate_stale` when a
  rate enters the warning window and `fx_rate_expired` once it crosses
  expiry, counted in `ledger_fx_rate_stale_total` /
  `ledger_fx_rate_expired_total`. The first tick fires after one full
  interval; SIGINT/SIGTERM stops the worker with the server. Unset or
  invalid means disabled. The live interval can be revised at runtime
  in place via `FXRateWatch.SetInterval` (LG-324, no restart;
  non-positive rejected, same-value a no-op, each real revision
  audited as `fx_rate_watch_interval_retuned`); a revision does not
  survive a restart — the env value governs the next start.
- `LEDGER_FX_RATE_WARNING_THRESHOLD` — the opt-in stale-warning window
  for the FX-rate watch, e.g. `LEDGER_FX_RATE_WARNING_THRESHOLD=72h`.
  Unset or invalid disables stale warnings only — expiry alerts stay
  active. The live window can be revised at runtime in place via
  `FXRateWatch.SetWarningThreshold` (LG-323, no restart; negative
  rejected, zero silences stale warnings only, same-value a no-op, each
  real revision audited as `fx_rate_warning_threshold_retuned`); a
  revision does not survive a restart — the env value governs the next
  start. The threshold is the stale window only: the scan interval
  (`LEDGER_FX_RATE_WATCH_INTERVAL`) sets the cadence, and each rate's
  own TTL sets its expiry. The same scan is also readable on demand,
  without enabling the watcher: `GET /fx-rate-alerts` (LG-605) lists
  every already-expired rate, and
  `GET /fx-rate-alerts?warning_threshold=72h` additionally lists rates
  expiring within that window, sorted by (from, to), in a
  `{"fx_rate_alerts": [...], "warning_threshold_seconds": N,
  "stale_warnings_enabled": bool}` envelope (each row carries
  `from_currency`/`to_currency`, `num`/`den`, `effective_version`,
  `expires_at`, `kind` `stale`|`expired`, and `detected_at`) — which
  pair has expired or is about to, instead of only the cumulative
  counters. `warning_threshold` is an optional Go duration: absent
  means stale warnings are off (only expired rates list, with
  `stale_warnings_enabled: false` echoed so that state is never misread
  as "nothing expiring soon"), while a supplied but unparsable, blank
  or `<= 0` value is a `400`, never silently treated as off. No alerts
  is `200 []`, never `null`. The read is pure: it never emits an
  `fx_rate_stale`/`fx_rate_expired` event, bumps no counter, and leaves
  the watcher's edge-trigger dedup marks untouched, so polling it
  cannot suppress or duplicate a watcher alert.
- `LEDGER_FX_CONSISTENCY_INTERVAL` — enables the background FX
  triangular-consistency watch, e.g. `LEDGER_FX_CONSISTENCY_INTERVAL=5m`.
  Each tick scans the rate table, read-only, and edge-triggers
  `fx_rate_inconsistent` for directed 3-cycles whose exact product
  deviates from 1 by more than `LEDGER_FX_CONSISTENCY_THRESHOLD_BPS`
  (integer basis points), counted in
  `ledger_fx_rate_inconsistency_total`. Advisory only — conversions are
  never blocked. The first tick fires after one full interval;
  SIGINT/SIGTERM stops the worker with the server. Unset or invalid
  interval disables the watcher; unset or invalid threshold disables the
  check (the threshold is opt-in). The live threshold can be revised
  at runtime in place via `FXConsistencyWatch.SetThresholdBps` (LG-325,
  no restart; negative rejected, zero disables the check while the
  watch keeps ticking, same-value a no-op, each real revision audited
  as `fx_consistency_threshold_retuned` with int64 basis points); the
  live scan interval can be revised the same way via
  `FXConsistencyWatch.SetInterval` (LG-326, no restart; non-positive
  rejected, same-value a no-op, cancelled context fail-closed, each
  real revision audited as `fx_consistency_watch_interval_retuned`
  with millisecond integers); neither revision survives a restart —
  the env value governs the next start. The threshold is the alert
  gate only: the scan interval (`LEDGER_FX_CONSISTENCY_INTERVAL`)
  sets the cadence, and each rate's own TTL sets its expiry.
- `LEDGER_TSA_INTERVAL` — enables the background RFC 3161 timestamp
  anchoring worker (with `LEDGER_TSA_URL`), e.g.
  `LEDGER_TSA_INTERVAL=1h`. Each tick countersigns the audit-chain
  head with the external timestamp authority and appends the token to
  `tsa_anchors.jsonl`; anchoring is idempotent for an unchanged head,
  and a TSA outage never blocks posting — each failure is recorded as
  a `tsa_anchor_failed` audit event and counted in
  `ledger_tsa_anchor_failures_total`. The first tick fires after one
  full interval; SIGINT/SIGTERM stops the worker with the server.
  Unset or invalid means disabled. While running, an operator can
  retune the live anchoring interval in place via
  `TimestampAnchorer.SetInterval` (LG-328, no restart; non-positive
  rejected, same-value a no-op, each real revision audited as
  `tsa_anchor_interval_retuned` with millisecond integers); a revision
  does not survive a restart — the env value governs the next start.
  The interval only sets the anchoring cadence: the endpoint
  (`LEDGER_TSA_URL`, re-sourcable at runtime via `Ledger.SetTSAURL`,
  LG-303) and the trust root (LG-302) are separate knobs.
- `LEDGER_SNAPSHOT_BACKUP_DIR` — enables the periodic snapshot backup
  worker (LG-39): the server exports disaster-recovery snapshots to this
  directory on `LEDGER_SNAPSHOT_BACKUP_INTERVAL` (e.g. `1h`). Every
  `LEDGER_SNAPSHOT_BACKUP_FULL_EVERY`-th backup (default 6) is a full
  snapshot, the rest are incremental deltas from the last successful
  backup; the worker keeps the newest `LEDGER_SNAPSHOT_BACKUP_KEEP_FULL`
  (default 7) full and `LEDGER_SNAPSHOT_BACKUP_KEEP_INCR` (default 24)
  incremental files and deletes older ones. Writes are atomic (temp file
  + rename), exports retry on failure, every successful backup is
  recorded in the audit log (`snapshot_backup`), and ticks are counted
  in `ledger_snapshot_backups_total` /
  `ledger_snapshot_backups_failed_total`. Unset dir or invalid interval
  means disabled.
- `LEDGER_SNAPSHOT_BACKUP_INTERVAL` — the backup worker's cadence,
  e.g. `LEDGER_SNAPSHOT_BACKUP_INTERVAL=1h`. The first tick fires
  after one full interval; SIGINT/SIGTERM stops the worker with the
  server. While running, an operator can retune the live backup
  interval in place via `SnapshotBackup.SetInterval` (LG-329, no
  restart; non-positive rejected, same-value a no-op, each real
  revision audited as `snapshot_backup_interval_retuned` with
  millisecond integers); a revision does not survive a restart — the
  env value governs the next start. The interval only sets the backup
  cadence: retention (`LEDGER_SNAPSHOT_BACKUP_KEEP_FULL` /
  `LEDGER_SNAPSHOT_BACKUP_KEEP_INCR`, how many files survive
  pruning) and at-rest encryption (`LEDGER_BACKUP_ENCRYPTION_KEY`,
  LG-77, whether files land sealed) are separate knobs and do not
  participate in the revision, and the FullEvery rotation counter is
  not reset — the next backup's kind still follows the uninterrupted
  full/incremental alternation. The retention depths are revisable at
  runtime too, via `SnapshotBackup.SetKeepFull` /
  `SetKeepIncremental` (LG-332, same fail-closed shape, audited as
  `snapshot_backup_keep_full_retuned` /
  `snapshot_backup_keep_incremental_retuned`); a tighter depth only
  takes effect at the next backup's regular pruning — the revision
  itself deletes no files — and a looser depth keeps older files from
  the next backup on. FullEvery and encryption stay separate knobs;
  the export retry count is itself revisable at runtime via
  `SnapshotBackup.SetMaxRetries` (LG-344, see below).
- `LEDGER_SNAPSHOT_BACKUP_FULL_EVERY` — how often a backup is a full
  snapshot, e.g. `LEDGER_SNAPSHOT_BACKUP_FULL_EVERY=6` (default 6):
  every Nth backup is full, the rest are incremental deltas from the
  last successful backup. While running, an operator can revise the
  live alternation cadence in place via `SnapshotBackup.SetFullEvery`
  (LG-333, no restart; non-positive rejected, same-value a no-op,
  each real revision audited as `snapshot_backup_full_every_retuned`
  with previous/current integer cadences); a revision does not survive
  a restart — the env value governs the next start. The cadence is a
  threshold the next backup reads live, so a revision never resets
  the rotation counter (`backups`/`lastVersion`): the next backup's
  kind is the uninterrupted counter against the new modulus, and a
  backup already in flight finishes on the old cadence. `FullEvery=1`
  means every backup from the next one on is full. The cadence only
  decides whether a future backup is full or incremental: the backup
  cadence (LG-329, how often a backup is taken), the retention depths
  (LG-332, how many files survive pruning), the export retry count
  (`MaxRetries`), and at-rest encryption (LG-77, whether files land
  sealed) are separate knobs and do not participate in the revision.
- Export retry budget (LG-344) — while running, an operator can revise
  the live export retry budget in place via `SnapshotBackup.SetMaxRetries`
  (no restart; negative rejected, same-value a no-op, each real revision
  audited as `snapshot_backup_max_retries_retuned` with previous/current
  integer counts); a revision does not survive a restart — the startup
  value (default 3) governs the next start, and there is no env knob for
  it. `MaxRetries=0` means fail-fast: a failed export is tried once with
  no backoff sleep. The budget is read once per backup tick, so a revision
  never rewrites a backup already in flight — it governs from the next
  backup. The retry count only decides how many times a failed export is
  retried: the backup cadence (LG-329), the retention depths (LG-332),
  the full/incremental cadence (LG-333), and at-rest encryption (LG-77)
  are separate knobs and do not participate in the revision.
- `LEDGER_BACKUP_ENCRYPTION_KEY` — opt-in AES-256-GCM at-rest encryption
  for snapshot backup files (full and incremental alike): 64 hex chars
  for a single key, or `kid:hex,kid:hex,...` for a rotation ring (first
  entry is the active encryption key, the rest are retired
  decrypt-only keys, so old backups keep opening after a rotation).
  Each file carries a `LEDSNAPENC1` envelope: JSON header (key id,
  random nonce, authenticated alongside the ciphertext) + raw GCM
  ciphertext; tampered files fail loudly and are refused on import.
  The envelope is content-detected, so encrypted and plaintext backups
  coexist in one directory and `GET /snapshots/diff` decrypts
  transparently with the same key ring. With no key configured the
  worker writes plaintext and emits a one-time
  `snapshot_backup_unencrypted` audit warning — fail-open, documented
  honestly — unless `LEDGER_SNAPSHOT_BACKUP_ENCRYPT_FAIL_CLOSED=1`
  (`true`/`yes` also work), which makes the tick fail instead with a
  `snapshot_backup_encryption_missing` audit event. While running, an
  operator can revise the live fail-closed posture in place via
  `SnapshotBackup.SetEncryptFailClosed` (LG-337, no restart; a bool
  has no illegal value, same-value a no-op, each real revision audited
  as `snapshot_backup_encrypt_fail_closed_retuned` with
  `previous_fail_closed` / `current_fail_closed`): flipping toward
  fail-closed stops plaintext backups from the next tick, flipping
  back toward fail-open restores the backup flow, and each flip
  re-arms the one-time warning for the new posture so its first tick
  still signals its consequence once. A backup already past the
  encryption branch runs to completion on the posture it read, and
  the key ring never participates — with a key configured, flipping
  changes nothing about the sealing path. A revision does not survive
  a restart — the env value governs the next start. This is distinct
  from the LG-329 interval, LG-332 retention depths, and LG-333
  full/incremental cadence (the same worker, different knobs).
- `LEDGER_BALANCE_HISTORY_DIR` (+ `LEDGER_BALANCE_HISTORY_INTERVAL`,
  `LEDGER_BALANCE_HISTORY_MAX_AGE_MS`) — enables the background
  balance-history recorder, e.g. `LEDGER_BALANCE_HISTORY_INTERVAL=5m`.
  While enabled, the server samples every (account, currency) balance on
  the interval and appends one row per key to append-only per-day JSONL
  files (`balance-history-YYYY-MM-DD.jsonl`) in this directory, readable
  via `GET /balance-history`. Files older than
  `LEDGER_BALANCE_HISTORY_MAX_AGE_MS` (default 90 days, in milliseconds)
  are pruned on every tick. Sampling is read-only — the recorder holds
  the read lock only for the capture, writes nothing to the books, and
  never bumps the version; failed ticks are logged and retried next
  tick. Successful ticks are counted in
  `ledger_balance_history_snapshots_total`. The directory is process
  configuration, not ledger state: after a disaster-recovery snapshot
  restore, pointing the new process at the same directory resumes the
  series — old rows are never rewritten. The first tick fires after one
  full interval; SIGINT/SIGTERM stops the worker with the server. Unset
  dir or invalid interval means disabled. While running, an operator can
  retune the live sampling interval in place via
  `BalanceHistoryRecorder.SetInterval` (LG-330, no restart;
  non-positive rejected, same-value a no-op, each real revision audited
  as `balance_history_interval_retuned` with millisecond integers); a
  revision does not survive a restart — the env value governs the next
  start. The interval only sets the sampling cadence: the retention
  window (`LEDGER_BALANCE_HISTORY_MAX_AGE_MS`, how long files survive
  pruning) and the query interface (`GET /balance-history`, which reads
  the directory) are separate knobs and do not participate in the
  revision, and the Ticks / PointsTotal counters are not reset. The
  retention window itself is revisable at runtime too, via
  `BalanceHistoryRecorder.SetMaxAge` (LG-331, same fail-closed shape,
  audited as `balance_history_max_age_retuned` with millisecond
  integers); a shorter window only takes effect at the next tick's
  regular pruning — the revision itself deletes no files — and a
  longer window keeps older files from the next tick on.
- `LEDGER_BALANCE_HISTORY_INTERVAL` — the balance-history recorder's
  sampling cadence, e.g. `LEDGER_BALANCE_HISTORY_INTERVAL=5m`. The first
  tick fires after one full interval; SIGINT/SIGTERM stops the worker
  with the server. While running, an operator can retune the live
  sampling interval in place via `BalanceHistoryRecorder.SetInterval`
  (LG-330, no restart; non-positive rejected, same-value a no-op, each
  real revision audited as `balance_history_interval_retuned` with
  millisecond integers); a revision does not survive a restart — the
  env value governs the next start. The interval only sets how often a
  sample is taken: the retention window
  (`LEDGER_BALANCE_HISTORY_MAX_AGE_MS`) and the query interface
  (`GET /balance-history`) are separate knobs. The retention window
  itself is revisable at runtime too, via
  `BalanceHistoryRecorder.SetMaxAge` (LG-331, same fail-closed shape,
  audited as `balance_history_max_age_retuned`); a shorter window only
  takes effect at the next tick's regular pruning — the revision
  itself deletes no files — and a longer window keeps older files
  from the next tick on.
- `LEDGER_TRANSFER_FEE` — default transfer fee policy. Flat form
  `"<rateBps>:<revenueAccount>"` (e.g. `LEDGER_TRANSFER_FEE="250:fee-revenue"`
  for 2.5%), or tiered form `"<minCents>:<rateBps>,...@<revenueAccount>"`
  (e.g. `"0:0,10000:250,1000000:100@fee-revenue"`). Applies to
  `POST /transfers` without an explicit fee unless the request sets
  `skip_fee`. Unset means no default fee; an invalid value fails startup
  fast. The revenue account also collects term-deposit early-withdrawal
  penalties.
- `LEDGER_TD_INTEREST_EXPENSE` — the ledger-wide interest-expense
  account for term-deposit daily interest accruals (e.g.
  `LEDGER_TD_INTEREST_EXPENSE=interest-expense`). Accruals are
  fail-closed: without this set, `POST /term-deposits/{id}/accrue`
  returns `500`.
- `LEDGER_PAYOUT_CLEARING_ACCOUNT` — the ledger-wide clearing account
  that payout submit legs debit (e.g.
  `LEDGER_PAYOUT_CLEARING_ACCOUNT=payout-clearing`). Submits are
  fail-closed: without this set, `POST /payouts/{id}/submit` returns
  `500`.
- `LEDGER_CREDIT_INTEREST_INCOME` — the ledger-wide interest-income
  account for credit-line utilization interest (e.g.
  `LEDGER_CREDIT_INTEREST_INCOME=interest-income`). Accruals are
  fail-closed: without this set, `POST /credit-lines/accrue-interest`
  returns `500`.
- `LEDGER_ECL_EXPENSE` — the ledger-wide credit-loss expense account
  for ECL provisions (e.g. `LEDGER_ECL_EXPENSE=ecl-expense`).
  Provisions are fail-closed: without this set, `POST /ecl/provisions`
  returns `500`.
- `LEDGER_ECL_ALLOWANCE` — the ledger-wide loss-allowance account for
  ECL provisions (e.g. `LEDGER_ECL_ALLOWANCE=ecl-allowance`).
  Provisions are fail-closed: without this set, `POST /ecl/provisions`
  returns `500`.
- `LEDGER_DAILY_OUTFLOW_LIMITS` — per-account per-currency daily outflow
  limits, `"<account>:<currency>:<limitCents>,..."` (e.g.
  `LEDGER_DAILY_OUTFLOW_LIMITS="cust-123:USD:100000"` caps cust-123's daily
  USD outflow at $1000.00). Postings that would exceed the day's budget
  are rejected with `422`. Unset means no limits; an invalid value fails
  startup fast.
- `LEDGER_MONTHLY_SPEND_BUDGETS` — per-account per-currency monthly spend
  budgets, `"<account>:<currency>:<budgetCents>,..."` (e.g.
  `LEDGER_MONTHLY_SPEND_BUDGETS="cust-123:USD:500000"` caps cust-123's
  monthly USD spend at $5000.00). Postings that would take the account's
  UTC-calendar-month cumulative spend above its budget are rejected with
  `422`. Unset means no budgets; an invalid value fails startup fast.
- `LEDGER_LOW_BALANCE_THRESHOLDS` — per-account per-currency low-balance
  alert levels, `"<account>:<currency>:<thresholdCents>,..."` (e.g.
  `LEDGER_LOW_BALANCE_THRESHOLDS="cust-123:USD:50000"` alerts when
  cust-123's USD balance falls below $500.00). The alert is advisory: the
  first posting that crosses the level emits one `low_balance_breach`
  audit event, counted in `ledger_low_balance_breaches_total`. Unset means
  no alert levels; an invalid value fails startup fast.
- `LEDGER_REVIEW_THRESHOLD` — ledger-wide large-transfer dual-control
  threshold in cents (e.g. `LEDGER_REVIEW_THRESHOLD="100000"` for
  $1,000.00): transfers at or above it enter `pending_review` instead of
  settling, until an operator approves (`POST /transfers/{id}/approve`)
  or rejects (`POST /transfers/{id}/reject`) them. Unset or `"0"` means
  disabled; an invalid value fails startup fast.
- `LEDGER_REVIEW_THRESHOLDS` — per-account review thresholds,
  `"<account>:<thresholdCents>,..."` (e.g.
  `LEDGER_REVIEW_THRESHOLDS="treasury:1000000,ops:500000"`); a per-account
  threshold wins over `LEDGER_REVIEW_THRESHOLD` for that account's
  outbound transfers. Unset means none; an invalid value fails startup
  fast.
- `LEDGER_REVIEW_EXPIRY` — how long a pending review may wait for a
  decision, e.g. `LEDGER_REVIEW_EXPIRY=24h`. Lapsed reviews are
  auto-rejected by `POST /transfers/reviews/expire` or the background
  worker. Unset means reviews never lapse; invalid values are ignored
  with a log line.
- `LEDGER_REVIEW_SWEEP_INTERVAL` — enables the background
  transfer-review expiry worker, e.g.
  `LEDGER_REVIEW_SWEEP_INTERVAL=5m`. While enabled, the server
  auto-rejects lapsed reviews on the interval and counts every expired
  review in `ledger_review_rejected_total`. The first tick fires after one
  full interval; SIGINT/SIGTERM stops the worker with the server. Unset
  or invalid means disabled — expiry stays lazy by predicate and
  available on demand via `POST /transfers/reviews/expire`. The live
  interval can be retuned at runtime in place via
  `ReviewSweeper.SetInterval` (LG-321, no restart; non-positive rejected,
  same-value a no-op, each real revision audited as
  `review_sweep_interval_retuned`); a revision does not survive a restart
  — the env value governs the next start.
- `LEDGER_LARGE_TX_THRESHOLDS` — per-currency large-transaction (CTR)
  reporting thresholds, `"<currency>:<thresholdCents>,..."` (e.g.
  `LEDGER_LARGE_TX_THRESHOLDS="USD:1000000,EUR:900000"`): an account's
  UTC-day inflow or outflow in that currency at/above the threshold
  generates a report into the structured audit chain on `POST
  /compliance/large-tx-reports`. Unset means no reporting; an invalid
  value fails startup fast.
- `LEDGER_LARGE_TX_REPORT_CURRENCY` — the currency converted
  large-transaction report amounts are disclosed in (default `USD`); an
  invalid value fails startup fast.
- `LEDGER_SAR_REPORTING_ENTITY` — the reporting entity (goAML filing
  institution) stamped on SAR drafts; unset omits the field.
- `LEDGER_BUSINESS_DAY_WEEKEND` — the business-day calendar's weekly
  rest days, e.g. `LEDGER_BUSINESS_DAY_WEEKEND="Fri,Sat"` (default
  `Sat,Sun`); full and abbreviated English weekday names,
  case-insensitive. Unset means the default weekend. An unknown name
  fails startup fast.
- `LEDGER_BUSINESS_DAY_HOLIDAYS` — extra non-business dates for the
  business-day calendar, e.g.
  `LEDGER_BUSINESS_DAY_HOLIDAYS="2026-01-01,2026-10-01"`. A malformed
  date fails startup fast.
- `LEDGER_ACCRUAL_BUSINESS_DAYS_ONLY` — set to `1`/`true` to make
  interest and fee accruals business-day-only (a non-business-day `asof`
  is rejected with `ErrNotBusinessDay`). Unset means calendar-day
  accruals, the historical behavior.
- `LEDGER_FX_ACCOUNT` — the ledger-wide FX clearing account, counterparty
  of cross-currency transfer legs. Unset means each cross-currency
  transfer must carry `fx_account`.
- `LEDGER_FX_RATES` — the FX rate table, `"<from>:<to>=<num>/<den>,..."`
  (e.g. `LEDGER_FX_RATES="USD:EUR=108/100,USD:CNY=720/100"` for 1 USD =
  1.08 EUR and 1 USD = 7.20 CNY). Converting `X` source cents books
  `floor(X * num / den)` target cents. Rates are directional and take
  effect at ledger version 0. Unset means no rates: any cross-currency
  transfer is rejected with `422`; an invalid value fails startup fast.
- `LEDGER_REVAL_ACCOUNT` — the P&L account receiving the gain/loss legs of
  FX revaluations (`POST /revaluations`). Unset means revaluation is
  disabled: the endpoint is rejected with `400` until configured.
- `LEDGER_AUDIT_DIR` — enables the structured audit log (see above):
  every mutating operation and every reconcile run is appended as JSONL
  to this directory, with daily rotation and a per-file size cap. Unset
  means disabled. The directory is created if needed; an unwritable
  directory fails startup fast. The log is flushed on graceful shutdown.
- `LEDGER_AUDIT_MAX_BYTES` — caps a single audit file in bytes (default
  `104857600` = 100 MiB). Past the cap the writer rotates to a new file;
  rotated files are gzipped in the background. Unset or invalid means the
  default. Revisable at runtime via `Ledger.SetAuditLogMaxBytes` (LG-301).
- `LEDGER_AUDIT_RETENTION_DAYS` — the audit-log retention window in whole
  days (see "Audit log retention" above): whole audit files older than the
  window are deleted by a sweep at startup, recorded as an
  `audit_retention_deleted` event in the trail itself. Revisable at runtime
  via `Ledger.SetAuditLogRetentionDays` (LG-301), which sweeps synchronously
  under the new window. Unset or `0` means
  unlimited retention; a negative or non-integer value fails startup fast.
- `LEDGER_ANCHOR_KEY` — the Ed25519 key for external audit-chain
  anchoring (see above): hex of a 32-byte seed or a 64-byte private key.
  Checkpoints land in `LEDGER_AUDIT_DIR` as `checkpoints.jsonl`; public
  keys of rotated-out keys land there as `anchor_retired_keys.jsonl`
  (see `Ledger.SetAnchorKey`). Unset means unconfigured; an invalid
  value fails startup fast.
- `LEDGER_OUTBOX_DIR` — enables the domain-event outbox (see above):
  every committed state change is appended as JSONL to this directory,
  one file per UTC day, fsync'd per event. Unset means disabled. The
  directory is created if needed; an unwritable directory fails startup
  fast. The outbox is closed on graceful shutdown.
- `LEDGER_AUDIT_SINK_URL` — enables the audit-sink webhook forwarder
  (see above): outbox domain events POST as HMAC-signed JSON to this
  absolute http(s) URL. Unset means disabled. The five tunables
  default to 10 attempts with 1s backoff doubling to 60s, a 1s idle
  poll, and a 10s per-attempt timeout, and are settable at startup
  via `LEDGER_AUDIT_SINK_MAX_ATTEMPTS` (integer, below 1 falls back
  to the default), `LEDGER_AUDIT_SINK_INITIAL_BACKOFF`,
  `LEDGER_AUDIT_SINK_MAX_BACKOFF`, `LEDGER_AUDIT_SINK_POLL_INTERVAL`,
  and `LEDGER_AUDIT_SINK_HTTP_TIMEOUT` (Go duration strings; invalid
  or negative values fall back to the default with a log line, never
  a fatal — an initial backoff above the max backoff is clamped to
  it). All five are revisable at runtime — the four delivery knobs
  via `(*AuditSink).SetDeliveryPolicy` (LG-306), the poll interval
  via `(*AuditSink).SetSinkPollInterval` (LG-314) — and a restart
  restores these env values, so a live revision that must survive a
  restart has to be re-applied through the env vars. The poll page
  limit (100 by default, LG-350) has no env var yet.
- `LEDGER_AUDIT_SINK_SECRET` — the shared HMAC-SHA256 secret signing
  every webhook delivery (`X-Ledger-Signature: sha256=<hex>`).
  Required when `LEDGER_AUDIT_SINK_URL` is set: a URL without a secret
  fails startup fast, because unsigned webhooks can be forged. Never
  logged. Rotatable at runtime via `(*AuditSink).RotateSinkSecret`
  (LG-313), but a restart restores this env value — update the env var
  / secret store alongside any rotation for it to persist.
- `LEDGER_WEBHOOKS` — enables the outbound signed-webhook dispatcher
  (see above): a JSON array of endpoint objects (`name`, `url`,
  `events`, `secret`/`keys`, plus optional tunables — see
  `ledger.ParseWebhookEndpoints`). Unset means disabled. Requires
  `LEDGER_OUTBOX_DIR` alongside (webhooks subscribe to the outbox
  stream); an invalid value fails startup fast. Secrets ride in the
  JSON — fine for dev/test; production deployments should render this
  variable from a secret manager rather than baking it into an image.

## Benchmarks

Single-goroutine `Ledger.Post` throughput and per-op latency, sampled on
every post:

| metric      | measured (2 runs, 2026-10-07) |
|-------------|-------------------------------|
| throughput  | 535k–583k entries/sec         |
| p50 latency | < 1 µs/op                     |
| p99 latency | 1–3 µs/op                     |

Machine: linux/amd64, AMD EPYC 9D25, Go 1.27.1. Numbers are
machine-specific; reproduce them with:

```bash
go test -run=NONE -bench=BenchmarkPost -benchtime=3s ./ledger/
```

(The raw runs were 535,093 entries/sec with p99 3 µs/op and
582,839 entries/sec with p99 1 µs/op.)

## Layout

```
.
├── ledger/
│   ├── ledger.go              # Ledger, JournalEntry, Post, Balance, Snapshot, ListEntries
│   ├── reconcile.go           # end-of-day reconciliation report (equation scan, trial-balance diffs, chain + idempotency checks)
│   ├── ledger_reconcile_test.go # reconciliation report tests (healthy, tampered, TTL, determinism)
│   ├── ledger_reconcile_base_test.go # base-currency summary: conversion, missing rates, fx_applied, race
│   ├── ledger_bench_test.go   # BenchmarkPost: throughput + p99 latency (numbers → README)
│   ├── ledger_test.go         # validation, idempotency, concurrency tests
│   ├── hierarchy.go           # sub-account parent links (cycle-guarded) + per-currency balance rollup
│   ├── tags.go                # account tags (classification labels) + tag-dimension balance rollup
│   ├── ledger_tags_test.go    # tag validation/set/clear/copy isolation, tag rollup, snapshot round-trip, audit trail
│   ├── main_tags_test.go      # PUT /accounts/{id}/tags + GET /rollup?tag=k:v endpoints
│   ├── alias.go               # human-readable account aliases (unique, audited) + alias resolution
│   ├── ledger_alias_test.go   # alias set/rebind/clear/conflict/validation/self-bind, audit events, snapshot round-trip, concurrency
│   ├── main_alias_test.go     # PUT/GET /accounts/{id}/alias + alias resolution/echo on account-scope reads
│   ├── ledger_hierarchy_test.go# parent assignment, cycle rejection, rollup aggregation, concurrency
│   ├── ledger_idempotency_ttl_test.go# TTL eviction, lazy prune, interval guard
│   ├── ledger_snapshot_test.go# versioned snapshot semantics
│   ├── snapshot.go            # disaster-recovery snapshots: JSONL export / verified import (entries + chain + holds + idempotency registries + config)
│   ├── ledger_dr_test.go      # snapshot round-trip, tamper/splice rejection, reconcile-rerun parity
│   ├── audit.go               # structured compliance audit log: async JSONL writer, daily + size rotation, gzip, corrupt-line-skipping reader, hash-chain sealing at enqueue
│   ├── audit_chain.go         # SHA-256 audit-log hash chain: canonical seal, full-chain verifier (VerifyAuditLog), restart head recovery
│   ├── ledger_audit_test.go   # audit event shapes, rotation/gzip, corrupt-line skipping, read-path silence, concurrency
│   ├── ledger_audit_chain_test.go # hash-chain sealing/linking, tamper + deletion detection, rotation/gzip continuity, corrupt-line skipping, restart recovery
│   ├── merge.go               # PostMerge: atomic account merge (all currencies → target, debt absorption) + source freeze
│   ├── ledger_merge_test.go   # merge legs/freeze/idempotency/overdraft/TTL, snapshot + incremental round-trips
│   ├── timetravel.go          # BalanceAt: point-in-time balance at a ledger version (audit-chain prefix scan)
│   ├── ledger_timetravel_test.go# time-travel correctness, currency isolation, future-version rejection, concurrent readers
│   ├── balance_history.go       # balance time-series recorder: (account,currency) snapshots → append-only per-day JSONL, retention pruning, history query
│   ├── ledger_balance_history_test.go# snapshot/query/prune/worker/snapshot-restore continuity, concurrency
│   └── ledger_list_test.go    # cursor pagination, time windows, interleaved inserts
├── main.go                    # net/http JSON API (thin assembly only)
├── metrics.go                 # Prometheus-format /metrics counters (stdlib only)
├── metrics_test.go            # /metrics exposition + counter semantics tests
├── main_test.go               # HTTP handler tests (httptest)
├── main_timetravel_test.go    # GET /accounts/{id}/balance-at handler tests (httptest)
├── main_balance_history_test.go # GET /balance-history handler + env config + /metrics exposition (httptest)
├── main_reconcile_test.go     # POST /reconcile handler tests (httptest)
├── main_graceful_test.go      # SIGTERM drain: in-flight requests complete, listener closes
└── .github/workflows/ci.yml
```

## License

MIT
