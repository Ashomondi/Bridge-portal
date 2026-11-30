# API_CONTRACTS.md

How the frontend, Go backend, and AI service agree on interfaces. Update this
as real endpoints are built — this is meant to track actual contracts, not
aspirational ones. Once the project has a real number of endpoints, consider
generating this from an OpenAPI spec instead of maintaining it by hand.

## Auth model

- Every authenticated request carries the caller's identity (user + active
  membership) and resolves to a `school_id`.
- When the caller belongs to more than one school, the request selects one with
  `X-School-ID`. When the caller holds more than one role in the selected
  school, it selects one with `X-Membership-ID`.
- The Go backend sets `app.school_id` for the request's database transaction
  so RLS does the enforcement — see `ARCHITECTURE.md`.
- Every endpoint declares which permission(s) it requires. A request without
  the right permission (via the caller's badges) is rejected before it
  reaches any handler logic — not filtered afterwards.
- Parent-facing endpoints additionally scope to "children this parent is a
  guardian of" — never just "this school."

### Tenant and permission boundary

`RequireIdentity` accepts an application-supplied `Identity` callback that must
verify the session, active membership, and current school against trusted auth
state. It validates the returned nonzero UUIDs and role; it does not itself
verify credentials or grant permissions. `TenantTxFunc.WithTenantTx(ctx,
principal, fn)` derives the transaction school from `Principal.SchoolID`.
Pass the principal returned by `RequireIdentity`, never one assembled from
request JSON, query parameters, or `X-School-ID` / `X-User-ID` headers. The
underlying application transaction function must use that school in
transaction-local `app.school_id`, execute the callback, and commit or roll back.

Roles describe membership; they are not a blanket permission grant. Endpoint
authorization must evaluate the required badge permissions, their class/club
scope and validity window, plus resource ownership. Parent access requires a
current `student_guardians` relationship in the same school. Fee management and
manual matching require bursar permissions; payment initiation also requires
explicit confirmation of child and amount. RLS restricts schools, not these
within-school permissions. Missing or invalid identity is `401 UNAUTHENTICATED`;
insufficient permission is `403 FORBIDDEN`. Return `404 NOT_FOUND` for a resource
outside the caller's authorized scope without disclosing whether it exists.

These are integration requirements. The shared contracts implement identity
shape validation and principal-derived tenant selection; the server, auth,
permission middleware, and database pool are still scaffolding. `AuditLogger`
is only an interface: AC-29 is **not addressed** by this foundation. Production
handlers must wire durable, redacted audit events into the same transaction as
the protected change and propagate logging failure before claiming AC-29.

### Internal service authentication

Internal calls require both a service credential and a delegated user context.

- `X-Internal-Service-Token: <INTERNAL_SERVICE_TOKEN>` is the shared service
  secret (configured as `AI_SERVICE_SECRET_TOKEN` in Python). Go's
  `RequireInternalService` middleware enforces it with a constant-time
  comparison. It authenticates **only the calling service**; it does not
  resolve a user, school, membership, or permission.
- `X-User-Context: <base64url(json_payload)>.<hex(hmac_sha256(base64url_payload, INTERNAL_SERVICE_TOKEN))>`
  is the short-lived delegated context (user, school, membership, channel,
  session, `exp`). It is verified by the internal API route that consumes it,
  which must also apply the same tenant, badge-permission, and
  guardian-relationship checks as a frontend request. Unsigned user/school
  headers are never delegation credentials.

Both credentials are required; the service token alone grants no student or
school access. For verified chat, migration `000004` enforces that
`chat_sessions` rows in `VERIFIED` state carry a non-null, non-blank
`access_token_hash` alongside `guardian_user_id`, `verified_at`, and
`expires_at > verified_at`, and Go enforces `expires_at > now()` on every
request. The AI service is restricted to permission-checked Go endpoints and
never accesses PostgreSQL, raw biometric templates, or nurse clinical records.
Restrict internal routes to the private service network, use TLS, rotate
service tokens, and redact both headers from logs. Production must reject the
example development secrets. `X-User-Context` verification and delegated
session issuance are not mounted in the current scaffolding.

## Rule: the AI service never touches the database directly

The AI service (Python/FastAPI) has no direct database credentials. It:

1. Receives a request already carrying the caller's identity and permission
   context (forwarded by the Go backend, not re-derived by the AI service).
2. Calls specific, permission-checked Go endpoints to fetch facts (fee
   balance, attendance record, syllabus status, etc.).
3. Uses the model only to phrase, translate, summarise, or map — never to
   originate a fact that should come from the database.
4. Any action with a real-world effect (starting an STK push, updating
   syllabus coverage, posting a reminder) calls a Go endpoint to perform it;
   the AI service does not write to storage on its own.

This is the enforcement point for "AI never invents a fee balance" and "AI
never handles money directly" from `AGENTS.md` and `SECURITY.md`.
## AI service authentication (decided 2026-10-29)

The AI service authenticates to the Go backend with a **service token plus a
short-lived signed user context** (user, school, membership, and, for
WhatsApp, the verified session). Every call carries both; a valid token
without a valid, unexpired context is rejected. A hybrid with mutual TLS may
be added later.

## Rate limits

- **OTP (phone):** one request per minute; more than five requests in thirty
  minutes blocks the requesting phone for 24 hours (not the guardian's
  account).
- **OTP (IP):** app login also limits each requesting IP address, but with a
  much higher threshold (50 requests in thirty minutes) and a short 15-minute
  block, because a school network or mobile carrier NAT serves many users.
  Blocking the shared IP must never lock out a whole school for a day.
- **AI-facing endpoints:** limits are on backend lookups per verified
  session (fee-balance, attendance, payment lookups), with a tighter limit on
  payment starts. Numbers are set by the team and QA. Assistant messages
  themselves are not capped.

## Endpoint groups

> Each group below should end up as a real section with method, path,
> request/response shape, and required permission. Unless a handler status note
> says otherwise, the entries are agreed contracts rather than mounted routes.

### Auth & onboarding

Handler implementation status: `auth.RegisterRoutes` mounts the two public OTP
endpoints. All other onboarding endpoints below are still contracts.

- `POST /api/v1/auth/otp/request` (public):
  `{ "phone_number": "+254712345678" }` →
  `{ "status": "success", "data": { "message": "OTP sent", "cooldown_seconds": 60 } }`.
  An SMS is dispatched only when an active account uses the phone number, but
  the response is identical for unknown numbers so callers cannot enumerate
  accounts. Limits: one request per minute per phone; more than five requests
  in thirty minutes blocks the phone for 24 hours. The requesting IP has a
  separate, higher limit (50 requests in thirty minutes) with a 15-minute
  block so a shared school network is not locked out for a day.
- `POST /api/v1/auth/otp/verify` (public):
  `{ "phone_number": "+254712345678", "otp": "123456" }` →
  `{ "status": "success", "data": { "token": "<jwt>", "expires_at": "<rfc3339>", "user": {...}, "memberships": [...] } }`.
  Five wrong attempts consume the OTP.
- `POST /api/v1/staff-invites` (permission: `staff.invites.create`; random QR
  token, default 08:00–18:00 East Africa Time, rolls to the next day when the
  current window has closed; adjustable and revocable; rejects privileged and
  unknown roles) and `POST /api/v1/staff-invites/{id}/revoke`. A staff invite
  is redeemed through the public `POST /api/v1/registrations` flow and approved
  with `POST /api/v1/registrations/{id}/verify`: approval creates the staff
  account/membership for the invited role, consumes the invite (`status='used'`),
  and requires the applicant phone to match the invite. It never creates a
  student or enrolment.
- `POST /api/v1/parent-qr` (generate, valid 12 hours; token embeds the school id) and
  `POST /api/v1/parent-qr/{id}/revoke` (permission: `parents.qr.manage`; dean,
  principal, deputy; revoking expires any linked delegated verifier badges).
  Revoking an already-revoked QR is idempotent: it returns
  `{ "revoked": true, "already_revoked": true }` and writes no extra audit row.
- `POST /api/v1/registrations` (public; parent or staff submission via a QR token;
  creates a *pending* record with no data access and no student link). An
  invalid, expired or revoked QR returns `410 Gone`; an existing admission
  number sets `is_duplicate_flag`.
- `POST /api/v1/registrations/{id}/verify` (permission: `registrations.verify`;
  held by staff verifiers, delegable for the QR's active window). `approve`
  for a parent submission creates the user/student/enrolment/guardian records,
  deletes the uploaded document bytes, keeps a `verification_records` row and
  triggers the billing hook; for a staff submission it creates the staff
  membership instead and creates no student. `reject` deletes the document and
  schedules the submission for purge.
- `POST /api/v1/verifier-grants` (permission: `verifier.grant`; staff memberships
  only — a parent target returns `422`; the grant expires with the QR)
- `POST /api/v1/students/admit` (permission: `students.admit`; manual first-load
  admission, duplicate admission numbers return `409`)
- `POST /api/v1/students/re-enrol` (permission: `students.admit`; carries active
  students into a target academic year's enrolments)
- `POST /api/v1/guardians/me/phone-change/request-otp` and
  `POST /api/v1/guardians/me/phone-change/confirm` (2FA to the new number; updates
  the phone, sends an alert to the old number, pauses chat payments for 24
  hours and invalidates active chat sessions)
- Unverified/rejected submissions are purged after
  `UNVERIFIED_SUBMISSION_RETENTION_DAYS` by the worker via
  `onboarding.PurgeExpiredUnverifiedSubmissions`.

### WhatsApp & parent sessions
- `POST /whatsapp/webhook` (receiving number resolves the school)
- `POST /chat/sessions` (admission number → masked guardian numbers)
- `POST /chat/sessions/{id}/otp` (OTP sent only to the chosen registered
  number); sessions last 6 hours

### Academics
- `GET /classes/{id}/roster` (permission: `class.students.view`)
- `GET /classes/{id}/stats` (permission: `class.stats.view` — means only, no
  names)
- `POST /classes/{id}/attendance` (class teacher; one daily roll-call)
- `PUT /classes/{id}/subjects/{sid}/marks` (assigned subject teacher only)
- `POST /classes/{id}/marks-assignments` (permission:
  `marks.reassign`; dean, principal, deputy)
- `POST /classes/{id}/results/release` (class teacher; rejected unless every
  subject has marks for every student)
- `POST /classes/{id}/results/reopen` and `.../re-release` (class teacher;
  re-release requires a teacher's note per corrected mark; notifies only
  affected parents)
- `POST /report-comments/draft` (AI service drafts; teacher edits and
  publishes)
- `GET/PUT /timetables`, `GET/PUT /calendar` (dean; term-date changes also
  trigger the fee-change notice)
- `POST /syllabus/coverage` — called by AI service after mapping a teacher's
  natural-language input to CBC strands/sub-strands (Release 2)
- `GET /students/{id}/performance-history` (parent/teacher, scoped; returns
  CBC levels per subject per term, never rank)

### Fees & payments

Handler implementation status: `billing.RegisterRoutes` implements the four
endpoints below (`POST /api/v1/billing/fee-structures`,
`POST /api/v1/billing/fee-structures/charge-current`,
`GET /api/v1/students/{id}/fee-balance`, and `GET /api/v1/students/{id}/ledger`)
in `backend/internal/billing`, but route mounting in `backend/cmd/server/main.go`
remains pending application composition. All monetary fields serialize as
fixed two-decimal KES strings (e.g. `"10000.00"`).

- `POST /api/v1/billing/fee-structures`
  - **Auth & tenant scope:** Requires a valid `contracts.Principal` via
    `contracts.RequireIdentity` (`401 UNAUTHENTICATED`). `Service.LoadFeeStructure`
    binds the transaction solely to `Principal.SchoolID` via `contracts.TenantDB.WithTenantTx`.
  - **Permission:** Requires an active non-parent `memberships` row (`status = 'active'`)
    with an active, unexpired school-wide badge granting `billing.fee_structures.manage`
    (`403 FORBIDDEN` otherwise). Requires a configured `AuditLogger` (`500 AUDIT_LOGGER_REQUIRED` if nil).
  - **Request body (`LoadFeeStructureInput`, `Decode` unknown fields rejected):**
    `{academic_year_id, term_id, grade_level_id, boarding_status?, items: [{title|name, amount, is_compulsory?}]}`.
  - **Validation & variants:** Validates that `academic_year_id`, `term_id`
    (belonging to `academic_year_id`), and `grade_level_id` exist in `Principal.SchoolID`;
    rejects empty items, duplicate case-insensitive item titles, non-positive amounts,
    >2 decimal places, and overflow beyond `NUMERIC(12,2)` (`422`).
    In Release 1, `boarding_status` defaults to `"all"` and rejects `"boarder"` / `"day"`
    (`422 UNSUPPORTED_BOARDING_VARIANT`) or unknown values (`422 INVALID_BOARDING_STATUS`).
  - **Idempotency, conflict & charging:** Upserts the term `fee_periods` row.
    If an identical structure already exists for `(school_id, academic_year_id, grade_level_id, term_id, 'all')`,
    returns it idempotently; if items/amounts differ, returns `409 FEE_STRUCTURE_CONFLICT`.
    Whenever `academic_years.is_current` or `terms.is_current` is true (on initial insert
    or identical replay), triggers idempotent `ChargeGradeForTerm` for active enrolled students.
    Persists a `billing.fee_structure.load` audit event in the same transaction.
  - **Success (`201`):** `{"status":"success","data":{id, school_id, academic_year_id, term_id, grade_level_id, fee_period_id, boarding_status, due_date, total_amount, items, created_at}}`.
- `POST /api/v1/billing/fee-structures/charge-current`
  - **Auth & permission:** Same `RequireIdentity` + `billing.fee_structures.manage` badge check + mandatory `AuditLogger`.
  - **Behavior:** Idempotently charges all preloaded `'all'`-variant fee structures in
    `Principal.SchoolID` whose academic year or term is now `is_current = true`.
    Emits `billing.fee_structure.charge_current` audit event.
  - **Success (`200`):** `{"status":"success","data":{"structures_processed":<int>,"charges_created":<int>}}`.
- `GET /api/v1/students/{id}/fee-balance`
  - **Auth & tenant scope:** Requires `contracts.RequireIdentity` (`401 UNAUTHENTICATED`).
    Validates UUID `{id}` (`400 INVALID_STUDENT_ID`). Looks up student strictly in
    `Principal.SchoolID` (`404 STUDENT_NOT_FOUND` when missing or in another school).
  - **Visibility:** Allowed for either (a) an active non-parent staff/bursar membership
    holding an active school-wide `billing.ledgers.view` badge, or (b) an active
    guardian linked in `student_guardians` with `is_fee_payer = TRUE`. Non-fee-paying
    guardians (`is_fee_payer = FALSE`), unlinked guardians, and staff without
    `billing.ledgers.view` receive `403 FORBIDDEN`.
  - **Success (`200`):** `{"status":"success","data":{student_id, admission_number, student_name, opening_balance, billed_amount, paid_amount, current_balance, credit_balance, due_date, terms: [{academic_year_id, year, term_id, term_number, due_date, opening_balance, billed_amount, paid_amount, credit_applied, credit_transferred, current_balance, credit_balance}], items, fee_change_notes}}`.
    Aggregate balances equal the sum across preserved per-term `fee_ledgers` rows (`terms`).
- `GET /api/v1/students/{id}/ledger`
  - **Auth & visibility:** Identical authentication, tenant isolation, `billing.ledgers.view` / `is_fee_payer = TRUE` rules as `fee-balance`.
  - **Success (`200`):** Returns the `StudentFeeBalance` fields plus `entries: [{id, term_id, entry_type, amount, reference, description, created_at}]`
    ordered deterministically by `created_at ASC, id ASC` (`entry_type` in `charge | payment | credit_applied | adjustment`).
  - **Note on pagination:** Currently returns the student's full entry list without query pagination parameters.
- `POST /payments/stk-push` *(planned/unimplemented on this branch)* — AI service calls this after confirming child + amount with the parent; never initiates without that confirmation step
- `GET /payments/unmatched` *(planned/unimplemented on this branch)* — feeds the AI reconciliation feature
- `POST /payments/{id}/match` *(planned/unimplemented on this branch)* — bursar confirms an AI-suggested match
- `POST /payment-plans/{id}/reminder-check` *(planned/unimplemented on this branch)* — AI service reads pledge vs. actual payments and arrears, triggers a reminder job (does not send directly — enqueues via the notification system)

### Notifications

Handler implementation status: `notifications.RegisterRoutes` implements the
two HTTP handlers below in `backend/internal/notifications/http.go`, but they
are **not yet mounted** in `backend/cmd/server/main.go` (still a placeholder
pending auth/session middleware and server composition).

- `GET /api/v1/notifications`
  - **Auth & tenant scope:** Requires a valid `contracts.Principal` via
    `contracts.RequireIdentity` (`401 UNAUTHENTICATED` when missing or invalid).
    `Service.List` passes the `Principal` to `contracts.TenantDB.WithTenantTx`,
    deriving `school_id` solely from `Principal.SchoolID` (query/header school
    overrides are ignored).
  - **Recipient access:** Returns only rows in `in_app_notifications` where
    `school_id = Principal.SchoolID` and `recipient_user_id = Principal.UserID`,
    ordered deterministically by `created_at DESC, id`.
  - **Pagination:** Offset-based via `contracts.Pagination` (`page` default `1`,
    max `1,000,000`; `per_page` default `25`, max `100`). Invalid values return
    `422 INVALID_PAGINATION`. Out-of-range pages return `200` with `data: []`
    and `meta.total` set to the caller's total notification count.
  - **Success (`200`):** Uses the shared paginated envelope (`status: "success"`,
    `data` array of `{id, category, title, body, metadata, is_read, read_at, created_at}`
    with UTC RFC 3339 timestamps, and `meta: {page, per_page, total}`), with
    `Content-Type: application/json` and `Cache-Control: no-store`.
  - **Errors:** `401 UNAUTHENTICATED`, `422 INVALID_PAGINATION`,
    `500 INTERNAL_ERROR`.
- `PATCH /api/v1/notifications/{id}/read`
  - **Auth & tenant scope:** Requires a valid `contracts.Principal` via
    `contracts.RequireIdentity` (`401 UNAUTHENTICATED` when missing or invalid)
    and derives `school_id` solely from `Principal.SchoolID` via
    `contracts.TenantDB.WithTenantTx`.
  - **Ownership & tenant isolation:** Updates only where
    `school_id = Principal.SchoolID AND recipient_user_id = Principal.UserID AND id = {id}`,
    additionally enforced by PostgreSQL forced RLS. Notices belonging to another
    user or another school return `404 NOTIFICATION_NOT_FOUND` without disclosing
    existence.
  - **Request body:** None required.
  - **Idempotent read timestamp:** Sets `is_read = true` and
    `read_at = coalesce(read_at, now())`, so repeat calls succeed with `200`
    and preserve the original `read_at` timestamp.
  - **Success (`200`):** `{"status":"success","data":{"id":"<uuid>","is_read":true}}`
    with `Cache-Control: no-store`.
  - **Errors:** `400 INVALID_NOTIFICATION_ID` (non-UUID/zero `{id}`),
    `401 UNAUTHENTICATED`, `404 NOTIFICATION_NOT_FOUND`, `500 INTERNAL_ERROR`.
- `POST /notifications/send` *(planned/unimplemented — not built in
  `internal/notifications`; internal job-queue scheduling remains pending in
  `internal/jobs` and `cmd/worker`)*.

### AI-service-facing (internal only — never exposed to frontend directly)
- `POST /internal/ai/parent-query` — resolves a parent's natural-language
  question by calling the appropriate read endpoints above. On WhatsApp it
  returns only minimal facts and a link for anything else.
- `POST /internal/ai/blog-safety-check` — checks a draft post for children's
  personal details before a patron publishes (Release 2)

## Response conventions

The helpers in `backend/internal/internalapi/contracts` define these envelopes
for consumers that adopt them. Existing handlers must be checked individually;
this is not a claim that every endpoint already uses these helpers. New routes
use the `/api/v1` prefix; the endpoint sketches above omit that prefix.

Success (`200`, or `201` for creation):

```json
{"status":"success","data":{"id":"10000000-0000-0000-0000-000000000001"}}
```

Paginated success (empty collections use `[]`):

```json
{"status":"success","data":[],"meta":{"page":1,"per_page":25,"total":0}}
```

Error (the HTTP status is not repeated inside `error`):

```json
{"status":"error","error":{"code":"FORBIDDEN","message":"Access denied.","details":{}}}
```

`data` is the endpoint payload; `meta` is omitted for non-paginated responses.
`details` is an object for safe, structured validation information. Never expose
SQL errors, secrets, provider payloads, or another tenant's identifiers. Unknown
errors become the generic `500 INTERNAL_ERROR` response. Helpers set
`Content-Type: application/json` and `Cache-Control: no-store`.

| HTTP | Code | Meaning / implementation |
|---|---|---|
| 400 | `INVALID_JSON` | `Decode`: malformed JSON, unknown fields, multiple JSON values, or body over the limit |
| 401 | `UNAUTHENTICATED` | `RequireIdentity` / tenant adapter: absent or invalid principal; auth middleware must use this for invalid/expired credentials |
| 403 | `FORBIDDEN` | Handler permission denial; emitted using `Fail` |
| 404 | `NOT_FOUND` | Handler resource lookup outside authorized scope; emitted using `Fail` |
| 409 | `CONFLICT` | Handler rejects a duplicate or invalid state transition; emitted using `Fail` |
| 422 | `INVALID_PAGINATION` | `Pagination`: out-of-range or non-integer page values |
| 422 | `VALIDATION_ERROR` | Handler field/domain validation; emitted using `Fail` |
| 429 | `RATE_LIMITED` | Reserved for rate-limit middleware, not implemented yet |
| 500 | `INTERNAL_ERROR` | Unexpected error or response serialization failure |

Pagination is **offset-based** (not cursor-based) using positive integer query
parameters: `page` defaults to **1** (maximum **1,000,000**) and `per_page`
defaults to **25** (maximum **100**), where SQL queries compute
`OFFSET = (page - 1) * per_page` and `LIMIT = per_page`. Non-integer,
non-positive, or out-of-range values return `422 INVALID_PAGINATION`. `total` in
`meta` is the number of records matching the caller's authorized filters before
pagination. Endpoints must use a stable ordering with an ID tie-breaker.
Empty/out-of-range pages return an empty `[]` collection with `200`, not an
error.

`Decode` limits each JSON request body to **1 MB (1,048,576 bytes)** via
`http.MaxBytesReader`, rejects unknown fields (`DisallowUnknownFields`), and
accepts exactly one JSON value. Oversized bodies currently return
`400 INVALID_JSON`, not `413`. Because `Decode` is an explicit per-handler
helper rather than global server middleware in the current scaffolding, handlers
must call `Decode` on every JSON endpoint to enforce the limit consistently.
Use canonical, nonzero UUID strings (`ValidID`); timestamps use RFC 3339 with an
explicit offset (storage in UTC), dates use `YYYY-MM-DD`, and school-local
presentation uses `Africa/Nairobi`. Financial DTOs should use decimal strings
with two fractional digits in KES to avoid floating-point loss.

## What's not yet decided

- How OTP limits and blocks apply to app login.
- Response conventions above.
- Exact lookup-limit numbers for AI-facing endpoints (a parent-assistant loop
  must not be able to hammer fee-balance lookups).
