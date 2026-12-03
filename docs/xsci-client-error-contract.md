# Client error contract — Anthropic surface (OxSci)

Every error sub2api returns to a client on `POST /v1/messages` and
`POST /v1/messages/count_tokens` (groups on the `anthropic` platform: Anthropic
OAuth / setup-token / API-key accounts and Bedrock accounts), as the client sees
it on the wire; in §10, every error and decline on `POST /v1/messages` of
a group on the `openai` platform, where sub2api translates the Messages request
to OpenAI Responses (P198 T4); and, in §11, how a composite group (the agents'
one key per environment) lands each request on one of the two (P198 T4). It is written for callers that classify these errors (e.g. the
oma-core runtime adapter calling token.xsci.ai through the Claude Agent SDK /
Claude Code CLI) and states sub2api facts only: what happened, whether the same
request can succeed, whether waiting helps. What a caller does about each row is
the caller's decision; §4 is the short version for consumers.

The table is locked by `backend/internal/handler/xsci_client_error_contract_test.go`:
every row is driven through the real code path and checked against what the
client receives, and the test fails if this document's §2 table and the test's
row table differ in any cell. See §8 before changing either.

Build: `oxsci-custom-v3` after 5a05227e7 (upstream v0.2.23 + OxSci commits):
P160 T9 rework, and `model_unsupported` for a model the group did not serve in
the last 7 days (P160 Q6). Upstream v0.2.26 sync (P198 T3): adds
`E-REQ-BODY-DUPLICATE-FIELD`; every other row unchanged. P198 T4: §10, the
OpenAI-platform groups' `/v1/messages` (the Messages translation), with its
own table and a refusal answer for OpenAI's policy blocks; §11, composite
groups (native first); §2 unchanged.

## 1. How an error looks on the wire

### 1.1 Two kinds of answer (`Class` column)

**(a) The upstream's own answer to this request.** sub2api returns what the
upstream answered, unchanged: its HTTP status and its JSON body (`type`,
`error.type`, `error.message`, `request_id`) byte for byte; in a stream, the
upstream's `event: error` frame as the upstream sent it. There is **no
`error.code`**. This is the answer whenever sub2api did not compute anything
on top: a 400 or other 4xx the upstream gave for the request, a request-level
429, an error event inside the upstream's stream, count_tokens answers.

**(b) A conclusion sub2api computed** from more than one upstream answer or
from its own state: no account available, failover ran out, concurrency /
queue limits, billing / quota / subscription / RPM limits, the caller's own
key, a model no account of the group can serve, local failures. These use the
standard Anthropic envelope plus a stable `error.code`:

```json
{"type":"error",
 "error":{"type":"rate_limit_error","code":"upstream_rate_limited",
          "message":"Upstream rate limit exceeded, please retry later",
          "upstream":{"status":429,"type":"rate_limit_error","message":"…","request_id":"req_…"}},
 "request_id":"5f0c…"}
```

- `error.type` is the standard Anthropic type of the HTTP status (table below),
  so a client that only knows the standard takes the right path.
- `error.code` is always present on (b) and never on (a): its absence means
  "this is the upstream's own answer".
- `error.upstream` is present only when upstream answers led to the conclusion:
  the last upstream answer — `status` (as sub2api classified it: an
  `overloaded_error` event before any output counts as 529), `type`, `message`,
  `request_id`. `message` is left out when the answer is about the account
  itself (upstream 401 / 402 / 403, credit balance, disabled organization).
  Nothing that identifies an account is ever included.
- `request_id` is the response's `X-Request-ID`.
- `Retry-After` (whole seconds) is sent where the `Retry-After` column says so.

| HTTP | error.type of a (b) answer |
|---|---|
| 400, 408, other 4xx | `invalid_request_error` |
| 401 | `authentication_error` |
| 402 | `billing_error` |
| 403 | `permission_error` |
| 404 | `not_found_error` |
| 413 | `request_too_large` |
| 429 | `rate_limit_error` |
| 529 | `overloaded_error` |
| 500, 502, 503 | `api_error` |

Statuses outside Anthropic's own table that sub2api keeps: **408** (the client
was too slow sending the body; HTTP's own code, SDKs retry it); **502** (the
upstream failed or no upstream account was usable; HTTP's gateway code, retried
by every SDK like 500); **503** (sub2api itself is out of capacity: account
pool, body buffer, billing lookup, concurrency store; retried like 500 and
carries `Retry-After` when known). 529 is used only for upstream overload,
which clients treat specially (Claude Code's `--fallback-model` switches model
after repeated 529s); sub2api's own capacity limits must not trigger that.

`error.code` values: the API-key middleware's codes keep their original
spelling (`API_KEY_REQUIRED`, `INVALID_API_KEY`, …), billing answers use
sub2api's billing reasons (`USER_RPM_EXCEEDED`, …), the rest are lower
snake_case. Compare them as exact strings.

`Body` column:

| Body | Shape |
|---|---|
| `envelope` | the (b) envelope above |
| `upstream` | the upstream's JSON body, byte for byte (a) |
| `upstream, enveloped` | (a) from an upstream whose body is not an Anthropic error (Bedrock): the upstream's message in `{"type":"error","error":{"type","message"},"request_id"}` with the upstream's request id; no code |
| `none` | no body |

Some messages are in Chinese, as upstream sub2api ships them (`E-AUTH-GROUP-*`,
`E-AUTH-KEY-QUOTA-EXHAUSTED`, `E-AUTH-KEY-EXPIRED`, `E-BILLING-KEY-WINDOW`);
the code is what to match on.

### 1.2 `"stream": true` (`Stream form` column)

- **Before any byte of the response is sent**, every error is JSON with the
  row's status and `Content-Type: application/json`, also for `"stream": true`
  and also when the upstream had already answered `200 text/event-stream`.
- **After a ping.** A `"stream": true` request that waits for a user or account
  slot gets keepalive pings (`data: {"type": "ping"}`, every
  `concurrency.ping_interval`, default 10 s). The first ping commits
  `HTTP 200` + `text/event-stream`; any later error is a frame in that stream
  and the row's HTTP status is never sent ("after ping" in the column).
- **After output started**, errors are frames in the 200 stream.
- Every error frame is `event: error` + `data: <one-line JSON>` + a blank
  line, and a failed stream carries **exactly one** error frame, last:

| Stream form | Frame data |
|---|---|
| `frame` / `frame after ping` | the (b) envelope |
| `upstream frame` / `upstream frame after ping` | the upstream's own error, as sent (mid-stream events: the upstream's `data:` line; an (a) HTTP answer after a ping: its JSON body on one line) |

### 1.3 Headers

- `Retry-After` only where the column says `yes` / `when known`. The upstream's
  own `Retry-After` is never forwarded, also not with an (a) answer.
- `X-Request-ID` on every response: the client's `X-Request-ID` if it sent a
  valid one, else a sub2api UUID. A stream whose upstream answered 200 carries
  the upstream's request id instead (`req_…` for Anthropic).
- `X-Client-Request-ID` on every `/v1` response: a sub2api UUID.
- Both ids are stored with the error in sub2api's ops error log
  (`xsci-token errors --q <id>` finds the row; `--upstream` shows each upstream
  attempt behind it).

## 2. Contract table

Placeholders in `{braces}` are filled per request; `(upstream text)` is the
upstream's `error.message` unchanged; `(upstream type)` its `error.type`.
`HTTP` is the status the client receives (`200` for frames inside a stream;
`= upstream`: the upstream's status; `= rule`: the rule's status).

| ID | Class | HTTP | Body | error.type | error.code | message | Stream form | Retry-After |
|---|---|---|---|---|---|---|---|---|
| E-AUTH-MISSING-KEY | b | 401 | envelope | `authentication_error` | `API_KEY_REQUIRED` | `API key is required in Authorization header (Bearer scheme), x-api-key header, or x-goog-api-key header` | JSON | no |
| E-AUTH-INVALID-KEY | b | 401 | envelope | `authentication_error` | `INVALID_API_KEY` | `Invalid API key` | JSON | no |
| E-AUTH-KEY-IN-QUERY | b | 400 | envelope | `invalid_request_error` | `api_key_in_query_deprecated` | `API key in query parameter is deprecated. Please use Authorization header instead.` | JSON | no |
| E-AUTH-TOO-MANY-INVALID | b | 429 | envelope | `rate_limit_error` | `INVALID_AUTH_RATE_LIMITED` | `Too many invalid authentication attempts; retry later` | JSON | yes |
| E-AUTH-LOOKUP-OVERLOADED | b | 503 | envelope | `api_error` | `API_KEY_AUTH_OVERLOADED` | `API key authentication is temporarily unavailable` | JSON | no |
| E-AUTH-LOOKUP-FAILED | b | 500 | envelope | `api_error` | `INTERNAL_ERROR` | `Failed to validate API key` | JSON | no |
| E-AUTH-KEY-DISABLED | b | 401 | envelope | `authentication_error` | `API_KEY_DISABLED` | `API key is disabled` | JSON | no |
| E-AUTH-IP-DENIED | b | 403 | envelope | `permission_error` | `ACCESS_DENIED` | `Access denied. Your IP is {ip}` | JSON | no |
| E-AUTH-USER-INACTIVE | b | 401 | envelope | `authentication_error` | `USER_INACTIVE` | `User account is not active` | JSON | no |
| E-AUTH-GROUP-DELETED | b | 403 | envelope | `permission_error` | `GROUP_DELETED` | `API Key 所属分组已删除` | JSON | no |
| E-AUTH-GROUP-DISABLED | b | 403 | envelope | `permission_error` | `GROUP_DISABLED` | `API Key 所属分组已停用` | JSON | no |
| E-AUTH-GROUP-NOT-ALLOWED | b | 403 | envelope | `permission_error` | `GROUP_NOT_ALLOWED` | `API Key 所属专属分组不再允许当前用户使用` | JSON | no |
| E-AUTH-NO-SUBSCRIPTION | b | 403 | envelope | `permission_error` | `SUBSCRIPTION_NOT_FOUND` | `No active subscription found for this group` | JSON | no |
| E-AUTH-KEY-QUOTA-EXHAUSTED | b | 402 | envelope | `billing_error` | `API_KEY_QUOTA_EXHAUSTED` | `API key 额度已用完` | JSON | no |
| E-AUTH-KEY-EXPIRED | b | 403 | envelope | `permission_error` | `API_KEY_EXPIRED` | `API key 已过期` | JSON | no |
| E-AUTH-SUBSCRIPTION-MAINTENANCE | b | 500 | envelope | `api_error` | `SUBSCRIPTION_MAINTENANCE_FAILED` | `Failed to maintain subscription usage windows` | JSON | no |
| E-BILLING-NO-BALANCE | b | 402 | envelope | `billing_error` | `INSUFFICIENT_BALANCE` | `{balance message}` | JSON; frame after ping | no |
| E-BILLING-SUBSCRIPTION-INVALID | b | 403 | envelope | `permission_error` | `SUBSCRIPTION_INVALID` | `{subscription message}` | JSON; frame after ping | no |
| E-BILLING-SUBSCRIPTION-LIMIT | b | 429 | envelope | `rate_limit_error` | `USAGE_LIMIT_EXCEEDED` | `{daily/weekly/monthly} usage limit exceeded` | JSON; frame after ping | no |
| E-BILLING-UNAVAILABLE | b | 503 | envelope | `api_error` | `BILLING_SERVICE_ERROR` | `Billing service temporarily unavailable. Please retry later.` | JSON; frame after ping | no |
| E-BILLING-KEY-WINDOW | b | 429 | envelope | `rate_limit_error` | `API_KEY_RATE_{5H,1D,7D}_EXCEEDED` | `{key window}` | JSON; frame after ping | no |
| E-BILLING-RPM | b | 429 | envelope | `rate_limit_error` | `{USER,GROUP}_RPM_EXCEEDED` | `{rpm scope} requests-per-minute limit exceeded` | JSON; frame after ping | yes |
| E-BILLING-PLATFORM-QUOTA | b | 429 | envelope | `rate_limit_error` | `USER_PLATFORM_{DAILY,WEEKLY,MONTHLY}_QUOTA_EXHAUSTED` | `{Daily/Weekly/Monthly} usage quota exhausted for this platform.` | JSON; frame after ping | yes |
| E-GROUP-UNASSIGNED | b | 403 | envelope | `permission_error` | `group_unassigned` | `API Key is not assigned to any group and cannot be used. Please contact the administrator to assign it to a group.` | JSON | no |
| E-GROUP-MODEL-NOT-ALLOWED | b | 404 | envelope | `not_found_error` | `model_not_allowed` | `Model "{model}" is not available for this group` | JSON | no |
| E-REQ-BODY-TOO-LARGE | b | 413 | envelope | `request_too_large` | `request_body_too_large` | `Request body too large, limit is {limit}` | JSON | no |
| E-REQ-BODY-READ-TIMEOUT | b | 408 | envelope | `invalid_request_error` | `request_body_timeout` | `Timed out reading request body` | JSON | no |
| E-REQ-BODY-READ-FAILED | b | 400 | envelope | `invalid_request_error` | `request_body_unreadable` | `Failed to read request body` | JSON | no |
| E-REQ-BODY-BUSY | b | 503 | envelope | `api_error` | `request_body_buffer_full` | `Request body buffering capacity is exhausted; retry later` | JSON | yes |
| E-REQ-BODY-EMPTY | b | 400 | envelope | `invalid_request_error` | `request_body_empty` | `Request body is empty` | JSON | no |
| E-REQ-BODY-INVALID | b | 400 | envelope | `invalid_request_error` | `request_body_invalid` | `Failed to parse request body` | JSON | no |
| E-REQ-BODY-DUPLICATE-FIELD | b | 400 | envelope | `invalid_request_error` | `request_body_invalid` | `Request body declares field "{field}" more than once` | JSON | no |
| E-REQ-MODEL-MISSING | b | 400 | envelope | `invalid_request_error` | `model_required` | `model is required` | JSON | no |
| E-REQ-MODEL-RULE | b | 400 | envelope | `invalid_request_error` | `model_parameters_unsupported` | `{model rule}` | JSON | no |
| E-LIMIT-USER-CONCURRENCY | b | 429 | envelope | `rate_limit_error` | `gateway_concurrency_limit` | `Concurrency limit exceeded for user, please retry later` | JSON; frame after ping | no |
| E-LIMIT-ACCOUNT-CONCURRENCY | b | 429 | envelope | `rate_limit_error` | `gateway_concurrency_limit` | `Concurrency limit exceeded for account, please retry later` | JSON; frame after ping | no |
| E-LIMIT-QUEUE-FULL | b | 429 | envelope | `rate_limit_error` | `gateway_queue_full` | `Too many pending requests, please retry later` | JSON; frame after ping | no |
| E-LIMIT-SLOT-ERROR | b | 503 | envelope | `api_error` | `gateway_concurrency_unavailable` | `Service temporarily unavailable, please retry later` | JSON; frame after ping | no |
| E-POOL-EXHAUSTED | b | 503 | envelope | `api_error` | `no_available_accounts` | `No available accounts: {reason}` | JSON; frame after ping | when known |
| E-POOL-MODEL-UNSUPPORTED | b | 404 | envelope | `not_found_error` | `model_unsupported` | `Model "{model}" is not supported by any configured account in this group` | JSON; frame after ping | no |
| E-UP-MODEL-NOT-FOUND | b | 404 | envelope | `not_found_error` | `model_unsupported` | `Model "{model}" is not supported by any configured account in this group` | JSON; frame after ping | no |
| E-UP-400 | a | 400 | upstream | (upstream type) | — | (upstream text) | JSON; upstream frame after ping | no |
| E-UP-4XX | a | = upstream | upstream | (upstream type) | — | (upstream text) | JSON; upstream frame after ping | no |
| E-UP-REQUEST-429 | a | 429 | upstream | `rate_limit_error` | — | (upstream text) | JSON; upstream frame after ping | no |
| E-UP-BEDROCK-CONTENT-FILTER | a | 400 | upstream, enveloped | `invalid_request_error` | — | (upstream text) | JSON; frame after ping | no |
| E-UP-429 | b | 429 | envelope | `rate_limit_error` | `upstream_rate_limited` | `Upstream rate limit exceeded, please retry later` | JSON; frame after ping | when known |
| E-UP-529 | b | 529 | envelope | `overloaded_error` | `upstream_overloaded` | `Upstream service overloaded, please retry later` | JSON; frame after ping | no |
| E-UP-5XX | b | 502 | envelope | `api_error` | `upstream_unavailable` | `Upstream service temporarily unavailable` | JSON; frame after ping | no |
| E-UP-ACCOUNT | b | 502 | envelope | `api_error` | `upstream_account_error` | `Upstream account unavailable, please contact administrator` | JSON; frame after ping | no |
| E-UP-REQUEST-FAILED | b | 502 | envelope | `api_error` | `upstream_request_failed` | `Upstream request failed` | JSON; frame after ping | no |
| E-UP-PASSTHROUGH-RULE | b | = rule | envelope | (type of the status) | `error_passthrough_rule` | (rule message) | JSON; frame after ping | no |
| E-STREAM-UPSTREAM-ERROR | a | 200 | upstream | (upstream type) | — | (upstream text) | upstream frame | no |
| E-STREAM-DISCONNECTED | b | 200 | envelope | `api_error` | `stream_read_error` | `upstream stream disconnected: {reason}` | frame | no |
| E-STREAM-IDLE | b | 200 | envelope | `api_error` | `stream_timeout` | `upstream stream idle for {interval}` | frame | no |
| E-STREAM-LINE-TOO-LONG | b | 200 | envelope | `api_error` | `response_too_large` | `upstream SSE line exceeded {n} bytes` | frame | no |
| E-STREAM-INCOMPLETE | b | 200 | envelope | `api_error` | `upstream_stream_incomplete` | `Upstream stream ended unexpectedly` | frame | no |
| E-CLIENT-GONE | — | 499 | none | — | — | — | none | no |
| E-CT-POOL-EXHAUSTED | b | 503 | envelope | `api_error` | `no_available_accounts` | `Service temporarily unavailable` | JSON | when known |
| E-CT-BEDROCK | b | 404 | envelope | `not_found_error` | `count_tokens_unsupported` | `count_tokens endpoint is not supported for Bedrock` | JSON | no |
| E-CT-UP-ANSWER | a | = upstream | upstream | (upstream type) | — | (upstream text) | JSON | no |
| E-CT-REQUEST-FAILED | b | 502 | envelope | `api_error` | `upstream_unavailable` | `Request failed` | JSON | no |

## 3. What each row means

`Prod 7d (old build)` counts client-visible errors in sub2api's ops error log
for 2026-11-12 15:54Z – 11-19 15:54Z under the build before this contract
(`xsci-token errors --since 7d`, matched by path and message, P160 T9 v1).

| ID | When it happens | Same request can succeed? | Waiting helps? | Notes | Prod 7d (old build) |
|---|---|---|---|---|---|
| E-AUTH-MISSING-KEY | No `Authorization: Bearer`, `x-api-key` or `x-goog-api-key` header. | no | no | Client configuration. | — |
| E-AUTH-INVALID-KEY | Key unknown, or a credential header over the size limit. | no | no | Each one counts toward `E-AUTH-TOO-MANY-INVALID` for the client IP. | — |
| E-AUTH-KEY-IN-QUERY | `?key=` or `?api_key=` on the URL. | no | no | | — |
| E-AUTH-TOO-MANY-INVALID | The client IP sent too many invalid keys (default 120 in 60 s) and is blocked (default 60 s). | after Retry-After | yes | While blocked, a valid key gets this too. Retry-After = seconds left in the block. | — |
| E-AUTH-LOOKUP-OVERLOADED | Too many key lookups in flight (database slow). | yes | yes, seconds | | — |
| E-AUTH-LOOKUP-FAILED | Key lookup failed (database error). | maybe | maybe | | — |
| E-AUTH-KEY-DISABLED | Key disabled. | no | no | | — |
| E-AUTH-IP-DENIED | Key has an IP allow / deny list and the client IP is not allowed. | no | no | `{ip}` is the client IP as sub2api sees it. | — |
| E-AUTH-USER-INACTIVE | The key's user is disabled. | no | no | | — |
| E-AUTH-GROUP-DELETED | The key's group was deleted. | no | no | | — |
| E-AUTH-GROUP-DISABLED | The key's group is disabled. | no | no | | — |
| E-AUTH-GROUP-NOT-ALLOWED | Key bound to an exclusive group the user may no longer use. | no | no | | — |
| E-AUTH-NO-SUBSCRIPTION | Subscription-type group; the user has no active subscription to it. | no | no | | 10 |
| E-AUTH-KEY-QUOTA-EXHAUSTED | The key's own spending quota is used up. | no | no | An admin raises the quota. | — |
| E-AUTH-KEY-EXPIRED | The key is past its expiry time. | no | no | | — |
| E-AUTH-SUBSCRIPTION-MAINTENANCE | Advancing the subscription's usage windows failed (database write). | maybe | maybe | | — |
| E-BILLING-NO-BALANCE | Balance-mode group and the user's balance is ≤ 0: at auth, or found by the billing re-check after the slot wait. | no | no | `{balance message}`: `Insufficient account balance` at auth, `insufficient balance` after the wait. Needs a top-up. | — |
| E-BILLING-SUBSCRIPTION-INVALID | The subscription expired or was suspended: at auth, or found after the slot wait. | no | no | `{subscription message}`: `subscription has expired`, `subscription is suspended` (auth), `subscription is invalid or expired` (after the wait). | — |
| E-BILLING-SUBSCRIPTION-LIMIT | The subscription's daily / weekly / monthly USD limit is reached: at auth, or after the slot wait. Same answer on both paths. | after the window resets | yes, until reset | No Retry-After. | — |
| E-BILLING-UNAVAILABLE | The balance / subscription lookup failed or the billing circuit breaker is open. | yes | yes | | — |
| E-BILLING-KEY-WINDOW | The key's 5 h / 1 d / 7 d spending window is used up. | after the window | yes | `{key window}`: `api key 5小时限额已用完`, `api key 日限额已用完`, `api key 7天限额已用完`; the code names the window. No Retry-After. | — |
| E-BILLING-RPM | User or group requests-per-minute limit. | next minute | yes | `{rpm scope}`: `user` / `group`. Retry-After = seconds to the next minute. | — |
| E-BILLING-PLATFORM-QUOTA | The user's daily / weekly / monthly quota for the platform is used up. | after the reset | yes | Retry-After = seconds to the window reset (60 when unknown). | — |
| E-GROUP-UNASSIGNED | The key has no group and ungrouped keys may not be scheduled (prod: not allowed). | no | no | | — |
| E-GROUP-MODEL-NOT-ALLOWED | The group's model allowlist is on and the requested model is not on it. | no | no | Another model may be allowed. | — |
| E-REQ-BODY-TOO-LARGE | Body over `gateway.max_body_size`. | no | no | `{limit}` like `256MB`. With the group allowlist on, the allowlist reads the body first and the text is `Request body is too large` (same status and code). | — |
| E-REQ-BODY-READ-TIMEOUT | The client was too slow sending the body. | yes | — | | — |
| E-REQ-BODY-READ-FAILED | The body could not be read (truncated, bad encoding, transport error). | maybe | — | | — |
| E-REQ-BODY-BUSY | sub2api's request-body memory budget is exhausted (many large bodies in flight). | yes | yes, seconds | Retry-After: `1`. | — |
| E-REQ-BODY-EMPTY | Empty body. | no | no | | — |
| E-REQ-BODY-INVALID | Body is not valid JSON for the Messages API. | no | no | | — |
| E-REQ-BODY-DUPLICATE-FIELD | The body declares the same field twice in one object (`model`, `max_tokens`, `messages[1].role`, …), equal values included; checked before any upstream call. | no | no | Upstream sub2api v0.2.24 (GHSA-p3r4-jcm3-2hph): billing and policy read the first value while the forwarded body can carry the last. `{field}` is the field path (at most 64 characters, quoted). Inside user key spaces (JSON Schema `properties`, tool arguments) only exact duplicates count. Same code as `E-REQ-BODY-INVALID`. | new in this build |
| E-REQ-MODEL-MISSING | No `model`. | no | no | | — |
| E-REQ-MODEL-RULE | A `*-5-5` model with a thinking setup that model does not take; checked before sending (messages and count_tokens). | no | no | `{model rule}` names the rule, e.g. `claude-sonnet-5-5 requires adaptive thinking or thinking.type=between_tools; omit thinking or use one of those modes`. | — |
| E-LIMIT-USER-CONCURRENCY | The user is at its concurrency limit and no slot freed within 30 s. | yes | yes | A stream request is pinged while it waits, so this usually arrives as a frame in a 200 stream (old build, 7d: 2147 of 2969 were stream requests). | 2969 |
| E-LIMIT-ACCOUNT-CONCURRENCY | Every candidate account stayed busy past the account wait timeout. | yes | yes | | — |
| E-LIMIT-QUEUE-FULL | Too many requests are already waiting for the user's or the account's slots; answered at once. | yes | yes | | 182 |
| E-LIMIT-SLOT-ERROR | The concurrency store (Redis) failed. | maybe | yes | | 7 |
| E-POOL-EXHAUSTED | No account of the group can take the model now (rate-limited, overloaded, temporarily unschedulable, cooling the model down for a reason other than "model not found", or none schedulable). Also when some accounts are cooling the model down for "model not found" and the others cannot be selected, for a model the group served in the last 7 days (otherwise `E-UP-MODEL-NOT-FOUND`). | yes, later | yes | Retry-After (OxSci) = seconds until the first account becomes selectable, when sub2api knows it; same estimate as `GET /v1/sub2api/availability`. `{reason}` is `no available accounts` with the default scheduler. It can also follow upstream errors: after an upstream 503 sub2api waits 2 s, forgets which accounts it already tried and selects again; if by then every account is cooling down, this row is the answer. | 7515 |
| E-POOL-MODEL-UNSUPPORTED | The group has accounts, but none is configured for the model (model mapping / whitelist). | no | no | Another model may be served. Also on count_tokens. | — |
| E-UP-MODEL-NOT-FOUND | Accounts of the group answered the upstream's "model not found" (404 `not_found_error`, `model: …`) for the model, in this request (failover ran out on them; `error.upstream` is the last answer) or earlier, while the model's cooldown on the account lasts (30 min; no upstream call, no `error.upstream`). Which accounts must have answered depends on whether the group served the model in the last 7 days (a usage log row with that requested model). **Served**: every account of the group configured for the model. **Not served**: the accounts that were tried, at least one — every failover answer of this request was "model not found", or (nothing tried now) an account is cooling the model down for that reason and no other account can be selected. Accounts not tried — rate-limited, overloaded, beyond the switch budget — do not hold a not-served model back. | no | no — the cooldown only spares upstream calls | Another model may be served. Same code and text as `E-POOL-MODEL-UNSUPPORTED`; `error.upstream` tells the two apart. Also on count_tokens and in `GET /v1/sub2api/availability` (`code: model_unsupported`). Nothing is written to the accounts not tried: once they recover they are selected for the model again, so a not-served model that one of them does have is found then (and, served from then on, is judged by every account). The usage lookup runs only here, after the request failed (cached per group and model: 10 min served, 1 min not served). Until P160 T9 the first request was `502 Upstream request failed` and the next ones `503 No available accounts` + Retry-After for the length of the cooldown; until P160 Q6 that was still the answer whenever an account of the group had not been tried (P160 #174: 8 of 13 accounts rate-limited). | — |
| E-UP-400 | The upstream rejected the request with 400 (invalid parameter, model id not valid on that upstream, client too old for the model, …). | no | no | No failover. sub2api first retries silently on thinking-signature and thinking-budget 400s. Account-level 400s (credit balance too low, organization disabled, identity verification) are not this row: they take the account out and fail over (`E-UP-ACCOUNT`). | 31 |
| E-UP-4XX | The first account answered another 4xx for the request (404 not about the model, 405, 409, 413, 422, …): no failover. Also a 4xx an API-key account with custom error codes kept giving when retried on the same account (5 tries / 10 s). | no | no | The upstream's status and body as they are. 401 / 402 / 403 never come back this way (`E-UP-ACCOUNT`). | part of the old E-UP-OTHER's 18 |
| E-UP-REQUEST-429 | An Anthropic subscription account answered 429 `rate_limit_error` "Error" with no rate-limit window headers: Anthropic rejected this request, not the account (P160 T3). | no — every account gives the same answer | not observed | No failover; the account is not marked. | in E-UP-429's 66 |
| E-UP-BEDROCK-CONTENT-FILTER | A Bedrock 500 / 502 / 503 / 504 whose message contains `blocked by content filtering policy`. | no | no | No failover. Bedrock's body is not an Anthropic error, so its message is put in the envelope (400, no code). | — |
| E-UP-429 | Every tried account answered 429 (account rate limit). | yes, later | yes | Each account is cooled down (to its window reset, or 5 s). Retry-After (OxSci) = seconds until the first account becomes selectable again, the same estimate as `E-POOL-EXHAUSTED`; `GET /v1/sub2api/availability` returns `retry_after_s`. | 66 (incl. request-level) |
| E-UP-529 | Every tried account was overloaded (HTTP 529, or an `overloaded_error` event before any output). | yes, later | yes | Overloaded accounts cool down (prod: 10 min). Status 529 since P160 T9 (was 503). | — |
| E-UP-5XX | Every tried account answered 500 / 502 / 503 / 504 (or another 5xx), the connection failed, or the stream broke before its first byte. | yes | maybe | A broken stream is retried on the same account first. `error.upstream` only when an upstream answered. | 4 |
| E-UP-ACCOUNT | Failover ran out on answers about the accounts themselves: upstream 401 / 403 (the account's credential or permission), 402, or an account-level 400 (credit balance too low, organization disabled, identity verification). Also count_tokens getting such an answer. | no | an admin has to act | Never 401 / 403 to the client: the caller's key is fine (Claude Code would ask to log in again). `error.upstream` has status, type and request id, no message. Subscription accounts retry a 403 on the same account first (up to 5 tries / 10 s). | — |
| E-UP-REQUEST-FAILED | The request could not be completed and no row above applies: a local failure before or while forwarding (no credential, request build), or failover ran out on an answer without its own row (e.g. "model not found" on the accounts tried while an account of the group was not tried, for a model the group served in the last 7 days; or "model not found" from some accounts tried and another answer from the others). | maybe | maybe | `error.upstream` when an upstream answered. | part of the old E-UP-OTHER's 18 |
| E-UP-PASSTHROUGH-RULE | An admin error-passthrough rule matched the last upstream answer once failover ran out (§5). | per rule | — | Status and message as the rule says (status kept, or the rule's code; upstream text or the rule's text); `error.type` is the standard type of that status; `error.upstream` attached. Rules never change (a) answers. | — |
| E-STREAM-UPSTREAM-ERROR | The upstream sent `event: error` after output had started (`Overloaded`, `api_error`, content filter, …); or before any output with a type other than `overloaded_error`, and every account tried gave such an event. | Overloaded / api_error: yes; content filter: no | — | Forwarded as the upstream sent it, in the 200 stream. No failover once output started; before output it fails over first. | 7 |
| E-STREAM-DISCONNECTED | The upstream connection broke after output started. | yes | — | `{reason}`: `connection reset by peer`, `unexpected EOF`, `EOF`, `… timeout`, `upstream connection error`, …. One frame (until P160 T9 a second, generic frame followed). | 3 |
| E-STREAM-IDLE | No upstream data for `gateway.stream_data_interval_timeout` after output started. | yes | — | `{interval}` like `3m0s` (default 180 s); off when the setting is 0. One frame. | — |
| E-STREAM-LINE-TOO-LONG | One upstream SSE line was longer than `gateway.max_line_size`. | no | no | One frame. | — |
| E-STREAM-INCOMPLETE | The upstream stream ended without `message_stop` and without an error event, after output started; also how Bedrock stream failures end. | yes | — | | part of the old E-UP-OTHER's 18 |
| E-CLIENT-GONE | The client disconnected or cancelled before the answer. | — | — | Only in sub2api's logs; nobody receives it. | 1 |
| E-CT-POOL-EXHAUSTED | count_tokens: no account available. | yes, later | yes | Same code and Retry-After as `E-POOL-EXHAUSTED`, other text. count_tokens never fails over. | 45 |
| E-CT-BEDROCK | count_tokens selected a Bedrock account. | maybe — selection is per request | — | Bedrock has no count_tokens; count locally. | 108 |
| E-CT-UP-ANSWER | count_tokens: the upstream answered an error (429, 529, 4xx, 5xx other than the account's own 401 / 402 / 403). | depends on the status | — | The upstream's status and body as they are (count_tokens never fails over). | 34 |
| E-CT-REQUEST-FAILED | count_tokens: the connection to the upstream failed. | yes | maybe | | — |

## 4. For consumers

- Read `error.code` first and match it as an exact string.
- No `error.code`: the answer is the upstream's own (a) — handle it by the
  standard `error.type` / HTTP status, exactly as for api.anthropic.com. A
  client written only for the standard (or for another gateway) keeps working;
  one that knows sub2api gets the precise reason.
- In a stream, read the JSON of the `event: error` frame; it has the same
  fields as the JSON body.
- `error.upstream` (when present) says what the upstream last said; use it for
  logs and for finer decisions, not instead of the code.
- `GET /v1/sub2api/availability?model=…` answers `{"available":false,"code":…}`
  with the code a request would get now: `no_available_accounts` (with
  `retry_after_s` when known) or `model_unsupported`. The probe sends nothing
  upstream; it reads the "model not found" answers accounts already gave. On an
  OpenAI-platform group it answers the same way (§10.4), and on a composite
  group for the platform the model lands on — without `?model=`, for one side
  of the group, native first (§11).
- On an OpenAI-platform group a decline is not an error: it is HTTP 200 with
  `stop_reason: "refusal"`, exactly as Claude declines (§10).

| Codes | Meaning | What helps |
|---|---|---|
| `gateway_concurrency_limit`, `gateway_queue_full`, `gateway_concurrency_unavailable`, `no_available_accounts`, `upstream_rate_limited`, `upstream_overloaded`, `upstream_unavailable`, `upstream_stream_incomplete`, `stream_read_error`, `stream_timeout`, `request_body_buffer_full`, `request_body_timeout`, `API_KEY_AUTH_OVERLOADED`, `BILLING_SERVICE_ERROR`, `INVALID_AUTH_RATE_LIMITED` | Capacity or a transient failure, in sub2api or upstream. | Wait and retry the same request (Retry-After when sent). |
| `USER_RPM_EXCEEDED`, `GROUP_RPM_EXCEEDED`, `USER_PLATFORM_*_QUOTA_EXHAUSTED`, `API_KEY_RATE_*_EXCEEDED`, `USAGE_LIMIT_EXCEEDED` | A usage window of this key / user / subscription is full. | Wait for the window (Retry-After when sent: next minute / quota reset); retrying sooner fails the same way. |
| `model_unsupported`, `model_not_allowed` | No account of this group can serve this model (not configured; the upstream does not know it — for a model the group did not serve in the last 7 days, on the accounts tried; or the group's allowlist excludes it). Waiting does not help. | Another model. |
| `upstream_account_error`, `INSUFFICIENT_BALANCE`, `API_KEY_QUOTA_EXHAUSTED`, `BILLING_ERROR`, `SUBSCRIPTION_NOT_FOUND`, `SUBSCRIPTION_INVALID`, `API_KEY_REQUIRED`, `INVALID_API_KEY`, `API_KEY_DISABLED`, `API_KEY_EXPIRED`, `USER_INACTIVE`, `ACCESS_DENIED`, `GROUP_DELETED`, `GROUP_DISABLED`, `GROUP_NOT_ALLOWED`, `group_unassigned` | The key, its user, its group, its money or the upstream accounts behind it are not usable. | An admin. Not retrying, not another model. |
| `api_key_in_query_deprecated`, `request_body_too_large`, `request_body_unreadable`, `request_body_empty`, `request_body_invalid`, `model_required`, `model_parameters_unsupported` | The request itself is wrong. | Change the request. |
| `count_tokens_unsupported` | count_tokens cannot be answered by the selected account. | Count locally. |
| `upstream_request_failed`, `INTERNAL_ERROR`, `SUBSCRIPTION_MAINTENANCE_FAILED`, `response_too_large`, `error_passthrough_rule`, `gateway_error` | Other failures (`gateway_error`: any gateway answer without a more specific code; `error_passthrough_rule`: shaped by an admin rule). | Decide by `error.type` / status; `error.upstream` when present. |

## 5. Error-passthrough rules (prod rule 1)

Runtime configuration on prod since 2026-11-19 (P160 T3 Q2), not code:

```json
{"id": 1, "name": "anthropic: pass through mid-stream upstream errors", "enabled": true, "priority": 10,
 "platforms": ["anthropic"], "error_codes": [403], "match_mode": "all",
 "keywords": ["content filtering", "Unable to complete this request", "Overloaded"],
 "passthrough_code": false, "response_code": 502, "passthrough_body": true}
```

On this surface a rule is consulted only for a gateway answer once failover
ran out (`E-UP-PASSTHROUGH-RULE`); it never changes an upstream answer (a).
The cases rule 1 was made for — mid-stream and pre-output `event: error` with
"Overloaded", content filtering or "Unable to complete this request" — are now
upstream frames forwarded as they are (`E-STREAM-UPSTREAM-ERROR`) or
`E-UP-529`, whatever the rule says. Rule 1 can still match only an HTTP 403
whose body carries a keyword after failover: it turns that `E-UP-ACCOUNT`
answer into `E-UP-PASSTHROUGH-RULE` (502, upstream text as message). Rule 1 is
therefore redundant; deleting it changes only that case back to `E-UP-ACCOUNT`.
The test drives rule 1 on mid-stream, pre-output and HTTP-403 answers.

## 6. Settings this contract assumes

Prod, read 2026-11-19: `allow_ungrouped_key_scheduling` false;
`min_claude_code_version` / `max_claude_code_version` empty; the beta policy has
no `block` rule; error-passthrough rules: rule 1 only; the Anthropic accounts
have no pool mode and no custom error codes (P160 T3). Config defaults for the
rest (`gateway.scheduling.load_batch_enabled`, `gateway.max_account_switches`,
the invalid-auth limiter, the ping interval). The "model not found" cooldown
is 30 minutes (code constant `upstreamModelNotFoundCooldown`). The served window
of `E-UP-MODEL-NOT-FOUND` is 7 days (`xsciModelServedWindow`), read from the
usage log by group and requested model (the expression of index
`idx_usage_logs_effective_requested_model_created`). A change to any of these
can add or change rows; check §7.

## 7. Not covered

- `POST /v1/responses`, `POST /v1/chat/completions`: their own error bodies
  and stream events. `/v1/messages` on an OpenAI-platform group is §10.
- `/antigravity/v1/messages`, Gemini (`/v1beta/…`): their own forwarders.
- `GET /v1/models`, `/v1/usage`, `/v1/sub2api/*` (except the availability
  `code` in §4): not model calls.
- Off for OxSci's anthropic groups (see §6); each answers with its own error
  when turned on (through the same envelope, code `gateway_error`): the Claude
  Code version gate (400), beta-policy `block` rules (400 `beta feature … is not
  allowed`), content moderation / security audit, the reasoning-effort policy
  (403), TypeSafe System One groups (404), group profit control (503 `No available
  accounts: all candidates rejected by group profit control`, code
  `no_available_accounts`), `gateway.failover_on_400`, the Antigravity
  prompt-too-long fallback. Warmup interception answers with a mock 200.
- Not reachable in this build: the handler's own `Invalid API key` /
  `User context not found` (the middleware always sets the context);
  `USER_NOT_FOUND` (a key without a user is looked up as unknown →
  `E-AUTH-INVALID-KEY`); a bare `No available accounts` (no scheduler path
  returns an account without a slot or a wait plan).
- Below the router: header / body read deadlines of the HTTP server (the
  connection closes), and a panic (500 from the recovery middleware, generic
  body).

## 8. Changing this contract

The shaping is one OxSci layer: `backend/internal/service/xsci_client_errors.go`
and `backend/internal/handler/xsci_client_errors.go`, switched on per request by
the route middleware `handler.XSciClientErrorContract` (first on `/v1`, and
wrapped around the root `/messages/count_tokens` alias). Upstream functions
reach it through one-line `[OXSCI] P160 T9` hooks; requests without the mark
(other paths, upstream's own unit tests) keep upstream's behaviour. The
`model_unsupported` verdict is `GatewayService.XSciModelUnsupported` (same
file); its usage lookup is `backend/internal/repository/xsci_usage_log_served.go`.

A change to what a client sees (status, body, `error.type`, `error.code`,
message, `error.upstream`, frame, Retry-After) on these endpoints — our own
commit or an upstream sync — must update, in the same commit:

1. the code;
2. `ceContract` in `backend/internal/handler/xsci_client_error_contract_test.go`
   (the row and its drives);
3. §2 and §3 of this document (same ids, same order, same cells).

For the OpenAI-platform groups (§10) the same holds for `ceOpenAIContract` in
`backend/internal/handler/xsci_openai_client_error_contract_test.go` and
§10.2 / §10.3; their shaping is `service/xsci_openai_client_errors.go`,
`service/xsci_openai_policy_refusal.go` and
`handler/xsci_openai_client_errors.go`.

`go test -tags unit ./internal/handler/ -run 'TestXSciClientErrorContract|TestXSciAvailability|TestXSciOpenAI'`
runs the checks: `TestXSciClientErrorContract` drives every row (and checks the
§1 rules on each: (a) rows carry no code, (b) rows always do and use the
standard type of their status), `TestXSciClientErrorContractMatchesDoc`
compares this document with `ceContract`, `TestXSciAvailabilityAgreesWithContract`
checks the availability probe; `TestXSciOpenAIClientErrorContract` and
`TestXSciOpenAIClientErrorContractMatchesDoc` do the same for §10. A sub2api
sync (upstream rebase) is not done until they pass. Tell the consumers (P175 / oma-core) about any row that
changed.

## 9. How the test drives the rows

The harness (`xsci_client_error_contract_harness_test.go`) builds the `/v1`
middleware chain of `routes/gateway.go` in the same order (contract mark,
request logger, body limit, client request id, ops error logger, endpoint,
API-key auth, group model allowlist, duplicate-field check, group assignment; the composite-group
step is left out, a no-op for anthropic groups — the composite run of §11 adds
it), a real `GatewayHandler` and
`GatewayService`, a scripted upstream, and in-memory repositories (account
state writes — rate limits, model cooldowns — land on the in-memory accounts,
as the database write does on prod; a usage log whose served lookup answers
from the drive's list, empty unless the drive marks the model served), and
sends one HTTP request per drive. `E-UP-MODEL-NOT-FOUND` also sends the
follow-up requests of the same client to show the cooled model answers the
same without reaching the upstream, and, for P160 #174, that the accounts not
tried are left as they were and are tried again once they recover.

Driven at the closest function instead, because the real path needs state a
unit test cannot set cheaply:

- `E-LIMIT-USER-CONCURRENCY`: the 30 s user-slot wait is a constant; the drive
  calls the same wait with 60 ms and the handler's error writer.
- `E-BILLING-UNAVAILABLE`, `E-BILLING-KEY-WINDOW`, `E-BILLING-RPM`,
  `E-BILLING-PLATFORM-QUOTA` and the after-the-wait drives of
  `E-BILLING-SUBSCRIPTION-*`: the billing error is fed to `billingErrorDetails`
  and the handler's writer (the same two calls the handler makes).
  `E-BILLING-NO-BALANCE` after the wait is driven end to end, plain and after
  a ping.
- `E-AUTH-TOO-MANY-INVALID`: invalid keys are sent until the limiter blocks,
  with the threshold lowered to 10.

## 10. OpenAI-platform groups: `/v1/messages` through the Messages translation

A group on the `openai` platform with "Messages dispatch" on
(`allow_messages_dispatch`) takes `POST /v1/messages`: sub2api translates the
request to OpenAI Responses, sends it to an OpenAI account of the group (an API
key, or a ChatGPT seat through Codex OAuth) and translates the answer back
(`OpenAIGatewayHandler.Messages`, `OpenAIGatewayService.ForwardAsAnthropic`).
A Claude client (the Claude CLI under oma-core) sees the same contract as on an
Anthropic group: §1 holds, every gateway answer carries a code from §4, and a
decline is Claude's refusal. Composite groups and accounts routed to Chat
Completions or a native Anthropic endpoint are not covered (§10.5).

### 10.1 How it differs from §2

**Refusals (`Class` r).** OpenAI declines a request three ways; each is
answered the way Claude declines, HTTP 200 and a normal message that ends with
`stop_reason: "refusal"` and `stop_details`:

```json
{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":
 {"type":"refusal","category":"bio","explanation":"This content was flagged for possible biological risk. …"}},
 "usage":{…}}
```

- a policy block (`E-OAI-POLICY-REFUSAL`): an `error` / `response.failed`
  event or an HTTP error whose code is `<topic>_policy` (`bio_policy`,
  `cyber_policy`, …), `content_policy_violation`, or `invalid_prompt` naming
  safety; also an event without a code that has OpenAI's classifier wording
  ("flagged for possible … risk"). `category` is the topic of `<topic>_policy`
  (`bio`, `cyber`, …; null otherwise), `explanation` the upstream's text;
- a refusal content part in the answer, or an answer that ended incomplete
  with `incomplete_details.reason` `content_filter` (`E-OAI-REFUSAL`):
  `category` null, `explanation` the refusal text (null for content_filter).

What the upstream produced before it declined stays in the message (a text
block, thinking); the refusal text is never a text block. A model that says in
its text that it will not help is not a refusal, as with Claude. Stream form
`refusal stream`: a `"stream": true` request gets `message_start` (sent first
when the block came before any output), the open block closed, `message_delta`
as above and `message_stop`; a `"stream": false` request gets the message JSON
with `stop_reason` and `stop_details`. `Body` `refusal` means that message.

**Classes and bodies.** OpenAI's error bodies are not Anthropic errors, so the
upstream's own answer (a) is always `upstream, enveloped` (the upstream's
message in the standard envelope, no code, the upstream's `x-request-id` as
`request_id`); `HTTP` `= event` is the semantic status of an in-stream event
(400 for an invalid request or an overflowing context window, 403, 429, 529
for capacity shedding, otherwise 502). Stream form `JSON; frame after output`:
JSON with that status before any output reached the client, one `event: error`
frame (`error.type` of that status) after.

**History and reasoning (P198 T9).** Every request carries the client's
whole conversation, on API keys as on ChatGPT seats: the translation sends
`store: false` and never `previous_response_id`, and no longer cuts an API-key
history to its last 12 messages. A conversation over the model's context
window is the upstream's 400 (`E-OAI-STREAM-UPSTREAM-ERROR`, `E-OAI-UP-4XX`),
never a silent cut. GPT's reasoning reaches the client as `thinking.signature`
(OpenAI ciphertext `gAAAA…` from the OpenAI API and ChatGPT seats; Amazon
Bedrock's own token `rsn_…` from an API key on a Bedrock endpoint, P206 T7);
sent back on the next request, it goes to the OpenAI account again as
encrypted reasoning with `summary: []`, as Codex sends it, but only to an
account of the issuer that wrote it. An OpenAI account gets no other thinking
signature (the other issuer's, Claude's, xAI's): it cannot read them, and a
reasoning item without a summary is a malformed request (Bedrock: 400
`Invalid 'input': value did not match any expected variant`). An account that
still cannot decrypt the reasoning (`invalid_encrypted_content`; Bedrock: 400
`invalid encrypted reasoning`: another seat or account produced it) gets the
request once more without the reasoning, on the same account, and the client
sees only that answer: no account health failure, no failover. Other targets
(Grok) still drop GPT's signatures, `gAAAA…` and `rsn_…`.

**§2 rows that apply unchanged.** The API-key middleware, the group gates, the
body checks and the slot / billing logic are the same code or reach the same
writers: `E-AUTH-*`, `E-BILLING-*`, `E-GROUP-UNASSIGNED`,
`E-GROUP-MODEL-NOT-ALLOWED`, `E-REQ-BODY-*`, `E-REQ-MODEL-MISSING`,
`E-LIMIT-*`, `E-POOL-MODEL-UNSUPPORTED` and `E-CLIENT-GONE` answer as in §2.
The test drives `E-REQ-BODY-EMPTY`, `E-REQ-BODY-INVALID`, `E-REQ-MODEL-MISSING`,
`E-LIMIT-SLOT-ERROR` and `E-POOL-MODEL-UNSUPPORTED` through this path. Not on
this path: `E-POOL-EXHAUSTED` (its counterpart `E-OAI-POOL-EXHAUSTED` has the
same code, another text), `E-REQ-MODEL-RULE` (`E-OAI-REQ-MODEL-RULE`), `E-UP-*`,
`E-STREAM-*` (the `E-OAI-UP-*` / `E-OAI-STREAM-*` rows), `E-CT-*`.

### 10.2 Contract table (OpenAI-platform groups)

| ID | Class | HTTP | Body | error.type | error.code | message | Stream form | Retry-After |
|---|---|---|---|---|---|---|---|---|
| E-OAI-POLICY-REFUSAL | r | 200 | refusal | — | — | (upstream text) | refusal stream | no |
| E-OAI-REFUSAL | r | 200 | refusal | — | — | (refusal text) | refusal stream | no |
| E-OAI-DISPATCH-OFF | b | 403 | envelope | `permission_error` | `gateway_error` | `This group does not allow /v1/messages dispatch` | JSON | no |
| E-OAI-MODEL-RETIRED | b | 404 | envelope | `not_found_error` | `model_unsupported` | `Model "{model}" targets GPT-5.5, which retired from Codex with ChatGPT sign-in on October 14, 2026. Select an available replacement such as GPT-6.1 Sol or GPT-6 Luna, or configure an API-key upstream that supports GPT-5.5.` | JSON; frame after ping | no |
| E-OAI-REQ-MODEL-RULE | b | 400 | envelope | `invalid_request_error` | `model_parameters_unsupported` | `{model rule}` | JSON | no |
| E-OAI-POOL-EXHAUSTED | b | 503 | envelope | `api_error` | `no_available_accounts` | `Service temporarily unavailable` | JSON; frame after ping | when known |
| E-OAI-UP-4XX | a | = upstream | upstream, enveloped | (type of the status) | — | (upstream text) | JSON; frame after ping | no |
| E-OAI-UP-ACCOUNT | b | 502 | envelope | `api_error` | `upstream_account_error` | `Upstream account unavailable, please contact administrator` | JSON; frame after ping | no |
| E-OAI-UP-429 | b | 429 | envelope | `rate_limit_error` | `upstream_rate_limited` | `Upstream rate limit exceeded, please retry later` | JSON; frame after ping | when known |
| E-OAI-UP-529 | b | 529 | envelope | `overloaded_error` | `upstream_overloaded` | `Upstream service overloaded, please retry later` | JSON; frame after ping | no |
| E-OAI-UP-5XX | b | 502 | envelope | `api_error` | `upstream_unavailable` | `Upstream service temporarily unavailable` | JSON; frame after ping | no |
| E-OAI-UP-REQUEST-FAILED | b | 502 | envelope | `api_error` | `upstream_request_failed` | `Upstream request failed` | JSON; frame after ping | no |
| E-OAI-PASSTHROUGH-RULE | b | = rule | envelope | (type of the status) | `error_passthrough_rule` | (rule message) | JSON; frame after ping | no |
| E-OAI-STREAM-UPSTREAM-ERROR | a | = event | upstream, enveloped | (type of the status) | — | (upstream text) | JSON; frame after output | no |
| E-OAI-STREAM-INCOMPLETE | b | 200 | envelope | `api_error` | `upstream_stream_incomplete` | `Upstream stream ended unexpectedly` | frame | no |

### 10.3 What each row means

| ID | When it happens | Same request can succeed? | Waiting helps? | Notes | For consumers (P175 / oma-core) |
|---|---|---|---|---|---|
| E-OAI-POLICY-REFUSAL | An OpenAI policy block (§10.1), before output, after output started, or as the HTTP answer; streamed or not. | no — every account gives the same answer | no | No failover, no account cooldown, no account health failure (until P198 T4 a block without `cyber_policy` failed over on every seat and ended `502 Upstream service temporarily unavailable`, P193 T17). `cyber_policy` keeps upstream sub2api's governance (risk-control log, tokens=0 usage row, optional session block); any other code is a request-scoped row in the ops error log (code = the upstream's). | A refusal: `stop_reason` `refusal`, as from Claude. The Claude CLI ends the turn with its Usage Policy sentence and `stop_reason` refusal on the result frame: oma-core's existing criterion routes it as `refused` (fallback). Nothing new to match. |
| E-OAI-REFUSAL | The model declined: a refusal content part, or the answer ended incomplete for `content_filter`. | no | no | Was `end_turn` with the refusal text dropped until P198 T4. | As `E-OAI-POLICY-REFUSAL`. |
| E-OAI-DISPATCH-OFF | The group has "Messages dispatch" off. | no | no | Group configuration. | An admin (403: oma-core reads the status). |
| E-OAI-MODEL-RETIRED | A ChatGPT-seat group and a model that maps to GPT-5.5: upstream sub2api v0.2.26 treats GPT-5.5 as retired from ChatGPT sign-in. | no | no | Same code as `E-POOL-MODEL-UNSUPPORTED`, upstream's own text. An API-key account still serves GPT-5.5. | Another model (404: `model_unusable`). |
| E-OAI-REQ-MODEL-RULE | The translation rejects the request before sending because the model does not take its parameters: GPT-6.2 Sol / Astra, GPT-6.1 Sol / Terra with reasoning effort `none` or `minimal` (e.g. `thinking.type: disabled`), when the request names that GPT model. A request that names a Claude model, which the group's Messages dispatch mapping sends to such a model, is not rejected: its effort is raised to the lowest level the model takes (`low`; P198 T9). Claude Code sends `thinking.type: disabled` on its side queries, which therefore reach GPT-6.2 at `low`; GPT-6 Luna takes `none` and gets it. | no | no | `{model rule}` like `gpt-6.2-sol does not support reasoning effort "minimal"; use low, medium, high, xhigh or max`. | The code is `model_parameters_unsupported`; the Claude CLI hands over only the message, which oma-core's message table does not know, so oma-core classifies it by status (400: the task fails). |
| E-OAI-POOL-EXHAUSTED | No account of the group can take the model now: rate-limited, overloaded, temporarily unschedulable, a per-model limit, a ChatGPT seat paused on its 5 h / 7 d usage window, or none schedulable. | yes, later | yes | Same code as `E-POOL-EXHAUSTED`; the text is the OpenAI handler's own. Retry-After = the first account back (§10.4). | As `E-POOL-EXHAUSTED`: oma-core matches no message here and reads the 503 as capacity on the model's accounts — the same route. |
| E-OAI-UP-4XX | The OpenAI account answered a 4xx for the request (invalid parameter, unknown model on that upstream, …) and it is not failed over. | no | no | Also a non-failover 401 / 402 / 403 would be `E-OAI-UP-ACCOUNT`. `invalid_encrypted_content` (Bedrock: `invalid encrypted reasoning`) is retried once without the replayed reasoning first (§10.1, P198 T9, P206 T7). | As `E-UP-400` / `E-UP-4XX`. |
| E-OAI-UP-ACCOUNT | Failover ran out on answers about the accounts (401, a credential 403, 402, a deactivated workspace), or such an answer was not failed over. | no | an admin has to act | Never 401 / 403 to the client. `error.upstream` without message. | As `E-UP-ACCOUNT`. |
| E-OAI-UP-429 | Every tried account answered 429, or a rate-limit event before output (a seat's 5 h / 7 d window included). | yes, later | yes | Accounts are cooled to their window reset. Retry-After = the first account back (§10.4). | As `E-UP-429`. |
| E-OAI-UP-529 | Every tried account shed load (`server_is_overloaded` / `slow_down`, retried on the same account first). | yes, later | yes | Was `503` until P198 T4. | As `E-UP-529`. |
| E-OAI-UP-5XX | Every tried account answered 5xx, the connection failed, or a stream failed before output and was failed over; also a `"stream": false` request whose upstream stream broke, went idle or ended without its terminal event. | yes | maybe | | As `E-UP-5XX`. |
| E-OAI-UP-REQUEST-FAILED | A local failure before or while forwarding (no credential, request build), or failover ran out on an answer without its own row. | maybe | maybe | | As `E-UP-REQUEST-FAILED`. |
| E-OAI-PASSTHROUGH-RULE | An admin error-passthrough rule for the `openai` platform matched the upstream answer (prod has none: rule 1 is `anthropic` only). | per rule | — | | As `E-UP-PASSTHROUGH-RULE`. |
| E-OAI-STREAM-UPSTREAM-ERROR | An `error` / `response.failed` event that is not failed over: after output started, or before output when switching accounts cannot help (the context window overflowed, an invalid request). | depends on the status | — | Was always `502 api_error` until P198 T4, so an overflowing context window read as transient. | By status: 400 → the request is wrong; 429 / 529 → capacity; 502 → transient. |
| E-OAI-STREAM-INCOMPLETE | After translated output started, the upstream stream broke, went idle (`gateway.stream_data_interval_timeout`) or ended without its terminal event. | yes | — | One frame (until P198 T4 the stream just stopped). | As `E-STREAM-INCOMPLETE`. |

### 10.4 Availability

`GET /v1/sub2api/availability?model=…` with a key of an OpenAI-platform group
with Messages dispatch on answers like §4: the model is routed as a
`/v1/messages` request routes it (the group's Messages dispatch mapping, else
the channel mapping) and the accounts are filtered as for count_tokens (no
slot, nothing upstream). `available: true`; or `no_available_accounts` with
`retry_after_s` = when the first account that serves the model comes back —
its rate limit, overload, temporary unschedulability or per-model limit ends,
or, for a ChatGPT seat paused on its 5 h / 7 d usage window, that window
resets — omitted when no account comes back by itself; or `model_unsupported`
when no account of the group is configured for the model (GPT-5.5 on seats
included). Concurrency in use does not make the pool unavailable (a request
waits for a slot), as on Anthropic groups. A group with Messages dispatch off
answers 404, as before. The `E-POOL-EXHAUSTED` answer carries the same
estimate as Retry-After.

### 10.5 Not covered (OpenAI-platform groups)

- Grok and the multi-protocol API-key providers (composite groups: §11); accounts the translation routes to Chat Completions or to a native
  Anthropic endpoint; `/v1/messages/count_tokens` (its own bridge).
- Off for OxSci's OpenAI groups, each with its own answer through the envelope
  (code `gateway_error` unless §4 names it) when turned on: the cyber session
  block (403), content moderation / security audit, the reasoning-effort and
  fast policies (403), group profit control, custom error codes on an account
  (`Upstream gateway error` → `upstream_request_failed`), web search emulation.
- `"stream": false` requests get nothing until the upstream finishes (no
  keepalive; a long reasoning can meet an idle timeout in front of sub2api,
  P198 T3 e).

## 11. Composite groups (one key per environment)

A composite group holds accounts of several platforms; the agents' key of an
environment is bound to one (P198 T2 Q3). Each request's model is resolved as
the composite-route step of `routes/gateway.go` does: an explicit composite
route, else account model ownership (accounts whose model mapping claims the
model), else the model-name detector (`claude-*` → anthropic, `gpt-*` →
openai, …), then **native first** (P198 T4, the user's rule) for a Claude
model on `/v1/messages` and its count_tokens:

- the group has Claude accounts (anthropic platform, Bedrock included, or
  Antigravity accounts in mixed scheduling) bound to it, whatever their
  status — active, rate limited, in error or switched off by hand: the model
  stays on them, also while they are throttled or broken, and the client gets
  that platform's answer — never a silent switch to another vendor. To map
  Claude models to GPT, unbind the group's Claude accounts;
- the group has none and Messages dispatch is on: the model is mapped by the
  group's Messages dispatch mapping (`messages_dispatch_model_config`, now kept
  on composite groups) and served by its OpenAI accounts;
- an explicit composite route for the model wins — a route marked
  `fallback` only under the rule below.

**Fallback routes** (P198 T8, the user's rule: native first in both
directions, one route table for both). A composite route marked
`"fallback": true` applies only while the group has no account of the
requested model's **own platform** bound to it — the platform the model-name
detector gives it (`claude-*` → anthropic, Bedrock included, and Antigravity
accounts in mixed scheduling; `gpt-*` → openai; `gemini-*` → gemini, and
mixed Antigravity; …). "Has an account" is the same membership as native
first: any status — an own-platform account in error, disabled or switched
off by hand still counts, and a failed lookup counts as having one. When the
group has one, the fallback route is skipped and resolution goes on as if it
were not there: the next matching route that is not a fallback, account
ownership, the detector, native first. A model the detector cannot place has
no own platform, so its fallback routes always apply. Routes not marked
fallback keep winning as before (the mark defaults to false). It holds on
every endpoint the route matches (`/v1/messages`, count_tokens,
`/v1/responses`, `/v1/chat/completions`, …), for the availability probe too.
The pair the rule names (data in the group's route table, set in the admin
UI or `POST /api/v1/admin/groups/{id}/composite-routes`; nothing ships
configured):

| public model | match | target | upstream model | fallback |
|---|---|---|---|---|
| `gpt-6.1-sol` | exact | anthropic | `claude-opus-5-5` | yes |
| `claude-opus-` | prefix | openai | `gpt-6.1-sol` | yes |

so a GPT model reaches Claude accounts only through a fallback route and only
in a group without OpenAI accounts; a Claude model in a group without Claude
accounts takes its fallback route when one matches, else the Messages
dispatch mapping above. A Claude → GPT route served on `/v1/messages` goes
through the Messages translation, so it needs Messages dispatch on, like any
route to openai there. Pure openai and anthropic groups have no composite
routes: a group that needs cross-vendor fallback is made a composite group.

What the client sees is then the table of the platform the request landed
on: §2 for a Claude model on Claude accounts (the test drives every §2 row
again with the key's group composite:
`TestXSciClientErrorContractCompositeGroup`), §10 for a GPT model or a Claude
model mapped to GPT (`TestXSciOpenAIClientErrorContractCompositeGroup`). The
availability probe resolves `?model=` the same way and answers with that
platform's branch (§4 / §10.4); a model that resolves to no platform —
unknown, or claimed by accounts of several platforms — is
`{"available":false,"code":"model_unsupported"}`, and a request for it is
answered `400` `invalid_request_error` `gateway_error` `Model is not supported
by composite groups` (no upstream call). A composite probe without `?model=`
(oma-core's `llm_pool_gate` sends one when the task pins no model) is answered
native first by one side of the group, as a pure group of that vendor answers
a probe without a model (P198 T10): the group has Claude accounts bound to it
(the same membership as native first — any status; Antigravity only in mixed
scheduling) → the Claude side, looking at those accounts only, as an anthropic
group (§4); else it has OpenAI accounts (any status) → the OpenAI side, looking
at those only, as an openai group (§10.4, so `404` while Messages dispatch is
off); else → as an empty anthropic group,
`{"available":false,"code":"no_available_accounts"}`. A failed membership
lookup counts as having the accounts. Until P198 T10 that probe was a `400`
(`model is required for a composite group`), which the gate reads as no
answer. The composite step's own rejections on `/v1/messages` are gateway
answers too, code `gateway_error` (until P198 T4 OpenAI-style bodies): a model
claimed on several platforms with an OpenAI OAuth account among them (`400`
`Model "{model}" is mapped on multiple provider platforms in this group;
configure an explicit composite route`) and a failed route lookup (`500`
`Failed to resolve composite model route`). Pure openai groups (Messages dispatch maps every Claude
model, as before) and anthropic groups are unchanged.
