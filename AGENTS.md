# AGENTS.md — Night Watch Engineering Rule Book

Authoritative specifications (always verify against these before guessing):
- `Night_Watch_Problem_Statement.md` (API contract, bank mechanics, pipeline, scoring, errors)
- `Night_Watch_Rule_Language.md` (Rule AST, operators, strict typing, §1.7 wording conventions, §2 Keyword Table)
- `Night_Watch_Night_0.json` (Golden practice night P-03 delivery trace)

---

## 1. Architecture, Stack & Deployment Rules

- **Language & Runtime:** Go (`go 1.23` in `go.mod` for compatibility with local Go 1.27 and Render builders). Single binary, single process, zero external database/Redis.
- **Minimal Dependencies:**
  - Go stdlib (`net/http` Go 1.22+ method routing, `encoding/json` with `UseNumber()`, `sync`, `time`, `math/big`, `testing`).
  - `golang.org/x/text/unicode/norm` for exact Unicode NFC normalization in `contains_any`.
  - Gemini Interactions API via `google.golang.org/genai` or direct `net/http` REST calls.
- **Hosting (Render Free Tier):**
  - Read `PORT` from environment (`os.Getenv("PORT")`, default `8080`).
  - Keep memory tiny (<50 MB) to avoid OOM restarts; keep all `session_id` state in-memory inside the single process (never run multiple workers/instances).
  - External monitor pings `GET /health` every 5–10 minutes during the 48-hour evaluation window to prevent 15-minute idle spin-down.
- **Hard SLAs:**
  - `GET /health` → HTTP `200` `{"status":"ok"}` (must respond immediately; grader allows up to 90s for initial cold start).
  - `POST /decide` → Must return valid JSON (`200`, `400`, `409`, or `422`) within **8 seconds**, including any out-of-order holdback (`gap_timeout_ms = 1500 ms`) and rule compilation.
- **No Invented Logic:** Never add extra fraud checks, heuristics, or undocumented features. Enforce the compiled rule text literally, even when it looks counterintuitive (`Rule Language §1.7 Street Tip`).

---

## 2. Concurrency, Out-of-Order (OOO) & Idempotency

- **Session Isolation:** Keep state strictly isolated per `session_id` (`sync.RWMutex` guarding a map of `*Session`). Never leak accounts, balances, history, or rules across sessions.
- **Strict Per-Session Ordering:**
  - Events in a session are ordered by `seq = 1 ... N` (`seq = 1` is `SESSION_START`, `seq = N` is `SESSION_END`).
  - **`ts` is strictly increasing with `seq`. `received_at` has NO order and MUST NEVER be used by any rule, feature, or pipeline step.**
  - Process events for each `session_id` sequentially through a single per-session lock/actor (`nextSeq` starting at `1`).
- **OOO Holdback & Dropped Events:**
  - If valid event `seq > nextSeq` arrives, park the request waiting until `nextSeq` advances to `seq` (or earlier gap slots time out).
  - When `nextSeq` has not arrived and a higher `seq` is waiting, wait at most `config.gap_timeout_ms` (`1500 ms`) for `nextSeq`. If it does not arrive within `gap_timeout_ms`, mark `nextSeq` as skipped/given-up and advance `nextSeq`.
  - Ensure waiting never breaches the 8s HTTP timeout.
- **Idempotency & Conflicts (`409`):**
  - Store the exact `(status, body, canonicalPayload)` for every `seq` that took its turn (including `200` and `422`, **not** `400`).
  - Same `seq` + identical payload → return the **exact** stored response (status + body), even if `RULES_UPDATE` or balances changed since.
  - Same `seq` + different payload → return `409 {"error":"PAYLOAD_MISMATCH"}`.
  - `seq < nextSeq` that was skipped/never stored → return `409 {"error":"STALE_SEQ"}`.

---

## 3. Request Parsing & Validation (`400` vs `422`)

- **Do NOT consume `seq` on `400`:** An invalid `400` event mutates **no** state, is **not** stored in history/idempotency, and does **not** advance or consume its `seq` turn.
- **Exact `400` error codes** (all return `{"error":"<CODE>"}`):
  1. `MALFORMED_JSON`: Body is not valid JSON or top-level value is not a JSON object `{...}`.
  2. `UNKNOWN_TYPE`: `type` is not one of the 15 valid event types.
  3. `MISSING_FIELD`: A required field for the envelope or event type is absent or `null`.
     - Exceptions: `memo` (on `TRANSFER` / `MFS_CASHOUT`) may be absent or `null`; `counterparty.first_seen` key is required, though its value may be `null`.
  4. `INVALID_FIELD`: Wrong JSON type or impossible value:
     - Use `json.Decoder` with `UseNumber()` to validate whole integers cleanly (watch out for decimals, strings, booleans, and integers >32 bits / >53 bits).
     - `amount` must be a positive whole integer (`> 0`).
     - `seq` must be an integer `>= 1`.
     - `account_age_days`, `last_active_days`, `avg_monthly_out`, `hold_capacity_per_hour`, `gap_timeout_ms`, `balance`, `ref_seq` must be valid integers (check non-negative where applicable).
     - `ts` and `received_at` must match valid `YYYY-MM-DDTHH:MM:SS+06:00` timestamps; `counterparty.first_seen` (if non-null) must be valid `YYYY-MM-DD`.
     - Enums must match exact allowed strings (`rail`, `entry_mode`, `verdict`, `customer.segment`, `customer.age_band`).
  5. `UNKNOWN_SESSION`: `session_id` has not had a `SESSION_START` yet (and `type != "SESSION_START"`).
  6. `UNKNOWN_ACCOUNT`: Money event's `account_id`, or `INTERNAL` transfer's `counterparty.account_id`, is not in `config.accounts`.
- **Extra fields:** Unknown fields not in the schema may appear on valid events—ignore them; do not reject them.
- **`422 COMPILATION_FAILED`:** Allowed **only** on `SESSION_START` and `RULES_UPDATE`. Unlike `400`, a `422` **does** take its `seq` turn (stored for duplicate replay). On failed `SESSION_START`, initialize the session with `config` and `accounts` and an empty ruleset (events reaching rule engine fall back to `default`). On failed `RULES_UPDATE`, keep the previous ruleset active.

---

## 4. Event Types & Decision Pipeline

### 15 Event Types
- **Money-in (2):** `SALARY_CREDIT`, `REMITTANCE_IN`
- **Money-out (4):** `TRANSFER`, `MFS_CASHOUT`, `CARD_TXN`, `BILL_PAY`
- **Non-money (9):** `SESSION_START`, `SESSION_END`, `RULES_UPDATE`, `LOGIN`, `DEVICE_CHANGE`, `SIM_SWAP`, `PASSWORD_RESET`, `BENEFICIARY_ADD`, `ANALYST_VERDICT`

### Non-Money Response
Return exact HTTP `200`:
```json
{"decision":"ACK","reason_codes":["NONE"],"matched_rules":[],"actions":[]}
```
(Omit `balance_after`; do not require `facts` or `explanation`.)

### Side Effects on Non-Money Events
- `SESSION_START`: Initialize `config`, `accounts` opening balances, initial `rules`.
- `RULES_UPDATE`: Atomically replace active `rules` for subsequent `seq`s.
- `ANALYST_VERDICT`: Look up `ref_seq`:
  - If stored decision for `ref_seq` was `HOLD` and still open:
    - `FRAUD` → release reserved amount back to sender's available balance.
    - `LEGIT` → capture debit permanently; if `ref_seq` was an `INTERNAL` `TRANSFER`, credit receiving `counterparty.account_id`.
  - Otherwise no money effect.
  - **Crucial:** If `verdict == "FRAUD"` and `ref_seq` was a `TRANSFER` (regardless of what decision your engine made for that transfer), permanently mark `counterparty.account_id` as `confirmed_fraud = true` for the rest of the night.

### 7-Step Money Event Pipeline (Strict Order)
1. **Money coming in (`SALARY_CREDIT`, `REMITTANCE_IN`):** Credit `account_id` (even if frozen!). Return `APPROVE`, `reason_codes: ["NONE"]`, `matched_rules: []`, `actions: []`, `balance_after`, `explanation`. Do not run rules.
2. **Frozen account:** If `account_id` is frozen → `DECLINE`, `reason_codes: ["ACCOUNT_FROZEN"]`, `matched_rules: []`, `actions: []`, `balance_after`, `explanation`.
3. **Insufficient funds:** If `available_balance < amount` → `DECLINE`, `reason_codes: ["INSUFFICIENT_FUNDS"]`, `matched_rules: []`, `actions: []`, `balance_after`, `explanation`.
4. **Rule engine:**
   - Evaluate enabled rules sorted by `(priority ASC, id ASC code-point)`.
   - Stop evaluating further rules once a matching rule has `stop: true`.
   - Record `matched_rules` in evaluation order. If none match, use `ruleset.default` (`matched_rules: []`).
   - Compute `facts` for **every** built-in fact and `f.*` feature referenced by **any enabled rule** in the live ruleset (even if evaluation stopped early or a rule did not match).
5. **Hold capacity:** If decision is `HOLD`, check holds already taken in the Dhaka clock hour (`UTC+06:00`) of this event's `ts`. If count `>= config.hold_capacity_per_hour`, flip decision to `APPROVE`, set `reason_codes: ["HOLD_CAPACITY_EXCEEDED"]`, keep `matched_rules` unchanged, and do **not** increment capacity. Otherwise increment that hour's hold count (never refunded on analyst verdict).
6. **Freeze:** If final decision is `DECLINE` and **any** matched `DECLINE` rule has `freeze: true`, set `actions: [{"type":"FREEZE","account_id":<account_id>}]` and permanently freeze `account_id`. Otherwise `actions: []`.
7. **Apply & store:**
   - `APPROVE` money-out: subtract `amount` from `account_id` (and if `INTERNAL` `TRANSFER`, immediately credit `counterparty.account_id`).
   - `HOLD`: subtract `amount` from `account_id` available balance (open reservation).
   - `DECLINE`: no balance change.
   - Set `balance_after` = `account_id`'s available balance after this event, include `explanation`, and store response under `seq`.

---

## 5. Rule Compilation (Hybrid Parser + Gemini API)

### Critical Semantic Rules
- **NEVER reject unknown facts or undefined windows with `422`!** (`Rule Language §1.4–1.6`):
  - A rule may intentionally mention an undefined concept (e.g., risk score) or an undefined window (e.g., `f.out_count_45m`).
  - It must compile to a leaf whose `fact` is treated as **missing** during evaluation (and omitted or `null` in `facts`).
- **Operators & Strict Typing (`Rule Language §1.4`):**
  - `eq`, `neq`: same JSON type as fact (`bool != number`, `string != number`). Strings exact (case-sensitive, no trim).
  - `gt`, `gte`, `lt`, `lte`: fact must be a whole number (reject `bool`/`string`).
  - `in`, `not_in`: empty array → `in` is `false`, `not_in` is `true` (only when fact is present!). Elements of a different type never equal the fact.
  - `contains_any`: fact must be a string; Unicode **NFC** normalize + lowercase both sides; empty array → `false`; `""` matches any present string.
  - `is_missing`: true iff fact is missing or `null`.
  - **Missing/type-mismatch rule:** Every operator **except `is_missing`** evaluates to **`false`** when the fact is missing, `null`, or incompatible in type — **including `neq` and `not_in`**! Only a wrapping `{"not": ...}` flips `false` to `true`.
- **Condition Combinators:**
  - `all`: true iff all children true (empty `[]` → `true`).
  - `any`: true iff any child true (empty `[]` → `false`).
  - `not`: `!child`.

### Compilation Strategy (8s Timeout Budget)
1. **Cache by exact `rule.text`:** Identical rule texts across `RULES_UPDATE` or across sessions never need recompilation.
2. **Deterministic Parser First (<1 ms):** Handle standard `Rule Language §1.7` templates deterministically where unambiguous.
3. **Gemini API Fallback (Strict Structured JSON Output):**
   - Use **current** models only: **`gemini-3.5-flash-lite`** / **`gemini-3.1-flash-lite`** for ultra-low latency or **`gemini-4-hydrogen`** for complex nested rules. **NEVER** use deprecated `gemini-2.5-*`, `gemini-2.0-*`, or `gemini-1.5-*`.
   - Use the **Interactions API** (`POST https://generativelanguage.googleapis.com/v1/interactions` or `google.golang.org/genai` `client.Interactions.Create`) with `response_format: {"type": "text", "mime_type": "application/json", "schema": ...}` (**not** legacy `response_mime_type` / `generateContent`).
   - Compile all uncached rules in one batched call (or concurrent goroutines) with a **4.5s hard context timeout** so the total `/decide` latency stays safely below 8s.
   - Validate AST structure (`op` enums, `decision`/`reason` enums, value types) in Go; **do not** reject unknown `fact` names.

---

## 6. Facts, Features & Edge-Case Traps

- **`facts` Object Rules:**
  - Emitted only on events that reached Step 4 (Rule engine).
  - Must contain **every** built-in fact and `f.*` feature read by **any enabled rule** in the live ruleset (`null` if missing).
  - Do **not** include `event.*` fields, disabled rules' facts, or unreferenced features.
- **History Semantics (`Rule Language §1.6`):**
  - History = every valid, non-duplicate event already processed in this night in `seq` order, **regardless of decision** (`APPROVE`, `HOLD`, `DECLINE`), including events from before `RULES_UPDATE`.
  - Lost (`STALE_SEQ`), `400`-invalid, and duplicate events are **not** in history.
  - Past event matches only if it shares a non-missing key with the current event (`account_id`, `customer.id`, `card_id`, `device_id`, or `counterparty.account_id`). If current event lacks the key, feature is missing.
  - Window `[t - W, t]` is **inclusive on both ends**. Minutes "since" are whole minutes rounded down (`diffSeconds / 60`, non-negative).
- **The 6 Inclusive-Current Features** *(all other features EXCLUDE the current event)*:
  1. `f.agents_90m` (distinct `event.agent_id`, `MFS_CASHOUT`, key `account_id`, 90m, **includes current**, 0 if none)
  2. `f.card_max_120m` (max `event.amount`, `CARD_TXN`, key `card_id`, 120m, **includes current**, `null`/missing if none)
  3. `f.cp_senders_30m` (distinct `event.account_id`, `TRANSFER`, key `counterparty.account_id`, 30m, **includes current**, 0 if none)
  4. `f.out_sum_30m_inc` (sum `event.amount`, outgoing 4 types, key `account_id`, 30m, **includes current**, 0 if none)
  5. `f.senders_15m` (distinct `event.account_id`, `TRANSFER`, key `counterparty.account_id`, 15m, **includes current**, 0 if none)
  6. `f.senders_to_cp_60m` (distinct `event.account_id`, `TRANSFER`, key `counterparty.account_id`, 60m, **includes current**, 0 if none)
- **Strict Window Enumerations (Any Other `N` Is Missing):**
  - `f.failed_logins_{N}m`: `N` ∈ `{20, 30, 45, 60}` (plus standalone `f.failed_25m`).
  - `f.out_count_{N}m`: `N` ∈ `{10, 15, 20, 25, 30}` (plus standalone `f.out_cnt_60m`).
  - `f.out_sum_{N}m`: `N` ∈ `{15, 30, 60, 90}` (plus `f.out_sum_30m_inc`).
- **Built-in Fact Formulas (Money-out / `TRANSFER` rules):**
  - `txn.hour`: `0..23` in Dhaka (`UTC+06:00`).
  - `txn.geo_is_home`: `event.geo == event.customer.home_geo` (money-out events carrying `geo`; missing otherwise).
  - `txn.amount_pct_of_monthly_avg`: `floor(amount * 100 / max(1, avg_monthly_out))` (money-out only; exact integer division).
  - `counterparty.first_seen_days`: calendar days in Dhaka (`UTC+06:00`) from `first_seen` to `ts` date; missing if `first_seen == null`; `TRANSFER` only.
  - `counterparty.mins_since_beneficiary_add`: whole minutes rounded down since latest earlier `BENEFICIARY_ADD` of same `customer.id` with `beneficiary.account_id == counterparty.account_id`; missing if never; `TRANSFER` only.

---

## 7. Mandatory Verification Gates

Before considering any milestone or deploy complete:
1. **`go test -race ./...`** must pass with zero warnings/races.
2. **Night 0 Golden Replay (`Night_Watch_Night_0.json`):** Replay all deliveries (including OOO `[4, 3]`) through `POST /decide` and assert exact HTTP status and JSON fields (`decision`, `reason_codes`, `matched_rules`, `actions`, `balance_after`, `facts`).
3. **Edge-case test suite:**
   - 30-goroutine concurrent burst on one account (no over-spend / balance race).
   - OOO `gap_timeout_ms` expiration + late arrival ≥4s returning `409 STALE_SEQ`.
   - Duplicate replay returning original response even after `RULES_UPDATE` and balance change.
   - `400` errors not consuming `seq` turn vs `422` consuming `seq` turn.
   - Strict type mismatch (`boolean == 1` → `false`), missing fact on `neq`/`not_in` → `false`, wrapped `not` → `true`, and NFC + lowercase `contains_any`.
4. **Live smoke test:** Verify deployed Render HTTPS `/health` returns `200 {"status":"ok"}` and external pinger is active before 10:00 PM lock.
