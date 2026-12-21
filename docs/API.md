# Scoped observation reading API

## Continuity v1

| Method and route | Operation |
|---|---|
| `GET /v1/continuity/capabilities` | Side-effect-free v1 support discovery |
| `POST /v1/continuity/open` | New independent session or same start-key confirmation |
| `POST /v1/continuity/checkpoint` | Exact owned save/clear with revision CAS |
| `POST /v1/continuity/context` | Read candidates or one explicit source without consuming it |

Existing API-key authentication applies. POST bodies use the same flat snake_case
v1 fields as `mnemos continuity <open|checkpoint|context> --payload JSON`; open
uses the inner object described in [MCP_TOOLS.md](MCP_TOOLS.md#shared-session-continuity-explicit-v1).
Legacy `POST /v1/sessions` remains unchanged. Supply Git `cwd`, or also explicit
`workspace_root` for non-Git projects. Project labels cannot substitute for roots.

Strict raw requests are at most 32 KiB: valid UTF-8, no unknown fields/trailing
values. Payloads are at most 16 KiB. Context budgets the entire compact JSON
response (default 32 KiB, maximum 64 KiB); headers are outside that budget.
Open keeps the committed identity even if `context_status=unavailable`.

Success is HTTP 200. Error envelopes contain `protocol_version:1`, `code` and safe
`error`: validation 400, unavailable 404, conflict 409 (owned revision when known),
unsupported 501, storage_failure 500. Missing/out-of-scope sources are equivalent.
Mutation timeouts or invalid receipts mean unknown outcome; repeat the original
key/input to confirm, without generating a new fallback session or request ID.

Go client methods: `ContinuityCapabilities`, `ContinuityOpen`,
`ContinuityCheckpoint`, `ContinuityContext`, all taking context first. Matching
input/result types use the `Continuity` prefix. `ExpectedRevision` is a pointer
so zero is explicit. Mutation transport/receipt failures return
`OutcomeUnknownError`; server errors retain `APIError` status/body and work with
`IsConflict`. The client never retries automatically with another identity.

Default visibility is owner; workspace publication is explicit. Source references
do not expand memory access. Recovery never restores a process, executes next
steps or claims work. Always verify current files/tests. Ordinary logical JSON
dumps omit this state; consistent same-machine SQLite backups preserve it.

## Observation reading

These additive routes share the domain operations behind `mnemos_get_many` and
`mnemos_neighborhood`. They require non-empty `project`; omitted `agent_id`
resolves to `default`, matching save. This scope is additive and does not redefine
legacy single-ID get or replay as access-controlled operations.

| Method and route | Input | Result |
|---|---|---|
| `POST /v1/observations/batch` | `ids` (1-32), `project`, visibility and byte options | Ordered, deduplicated `items` with per-ID statuses |
| `POST /v1/observations/neighborhood` | `id`, `project`, optional `before`/`after` (0-10, default 3), same options | Ordered summaries, window and limit metadata |

Both accept `agent_id`, `include_raw`, `include_stale`, `as_of` (RFC3339), and
`max_bytes` (default 32768, range 1-262144). Default visibility is valid-now and
non-raw. History/raw options never relax project/agent scope. `as_of` selects
fact/system validity using current metadata, not a complete historical database
snapshot; `include_stale` explicitly includes all temporal states.

```json
{"project":"mnemos","ids":["01A","01B","01A"],"max_bytes":32768}
```

```json
{"project":"mnemos","id":"01A","before":0,"after":3}
```

Each unique result has `id`, `status` (`ok`, `unavailable`, `omitted_for_size`).
Unavailable deliberately covers missing and filtered IDs without identifying why.
Only `ok` entries contain an `observation` (batch) or `summary` (neighbourhood).
New envelope fields use snake_case; full observations retain existing PascalCase field names, with additive
`topic_key` and `evidence` in snake_case. The Go client handles this distinction.

The shared limit counts compact JSON-encoded selected observation/summary
objects, including all their text and metadata. Detail vectors/model names are
excluded. Bounded status-envelope overhead and transport whitespace are outside
the budget. Details are complete or omitted, never silently truncated. Responses
report `bytes_returned`, `max_bytes`, and `content_limited`. To inspect an omitted
large detail, retry that ID with a larger permitted budget. Summaries cap title
at 256 and snippet at 512 UTF-8 bytes and expose truncation flags. Window counts
apply after visibility filtering; hidden anchors expose no sibling counts.

Malformed/invalid inputs return HTTP 400; operational storage/bookkeeping errors
return HTTP 500; unavailable IDs are successful HTTP 200 per-item results.
Existing API-key authentication applies to these routes.

```go
c := client.New("http://localhost:8080", client.WithAPIKey(key))
details, err := c.GetMany(ctx, client.GetManyInput{
    Project: "mnemos", IDs: []string{"01A", "01B", "01A"}, MaxBytes: 32768,
})
// Check err, then details.Items[i].Status before reading Observation.
_ = details
_ = err
zero, three := 0, 3
window, err := c.Neighborhood(ctx, client.NeighborhoodInput{
    Project: "mnemos", ID: "01A", Before: &zero, After: &three,
})
_ = window
_ = err
```

For explicit inspection, set `IncludeRaw: true`, `IncludeStale: true` or a nonzero
`AsOf` on either client input. Zero pointers preserve a zero-width side; nil
pointers use defaults. Methods accept `context.Context` first.

Only unique returned detail observations increment existing access aggregates.
Bookkeeping failures fail the request atomically. These are service-read measures,
not confirmed network receipt or successful-use evidence. Summary browsing changes
no access counts. No database migration, read-event table, stored cursor, copied
result memory or injection event is added. Requests, snippets and size calculations
are transient; referenced paths/URLs are never automatically dereferenced.


## Topics, explicit replacement, and evidence

`POST /v1/observations` accepts optional `TopicKey`, `ReplacesID`,
`UnpinReplacement`, and `Evidence` alongside the existing fields. Full observations retain existing PascalCase fields and add `topic_key` and
`evidence` in snake_case; each evidence entry also uses snake_case. Search
accepts exact `TopicKey` as a filter without changing score. Details, search results
and neighbourhood summaries expose version metadata where present.

```json
{"Project":"mnemos","Title":"transaction rule","Content":"multiple writes use a transaction","Type":"convention","TopicKey":"database/transactions","Evidence":[{"locator":"docs/decision.md","relation":"supports","revision":"abc","selector":"transaction-section","fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}
```

The same topic appends; only `ReplacesID` replaces a live same-agent/project target.
The replacement creates a version, supersession link, and old-version invalidation
atomically. Omitted topic inherits; changing the target topic is rejected. A pin
inherits unless `UnpinReplacement` explicitly acknowledges unpinning; pinned expiry
stays cleared. Raw cannot replace trusted content. A matching request retry is
idempotent; a changed request or stale target yields HTTP 409 with
`{"code":"conflict","error":"..."}`. Existing-ID metadata restore uses the same
conflict classification. Other bad metadata requests are HTTP 400.

Evidence is optional and independent of topics. Requests may submit at most 16 references before deduplication; repeated identities
are stored once. Each reference contains: bounded locator (2048 bytes), revision (256), selector (512), optional
64-hex SHA-256 fingerprint, relation `supports`/`refutes`, and latest marker. There
is no source-body/quote field. New saves derive `key` and start `unverified`; repeated
identities are stored once and do not count as independent proof. Locators are
never fetched. Old evidence stays on its version; replacements do not inherit it.

`POST /v1/observations/{id}/evidence/check` accepts:

```json
{"evidence_key":"<stored key>","status":"changed"}
```

The server stores its clock's `checked_at` and the latest caller-reported
`unverified`, `matched`, `changed`, or `unavailable` status. `matched` requires a
recorded fingerprint baseline. This is not independent verification, successful
use, or a confidence score; it never changes observation trust/rank/validity/pins.
No check history or source content is saved. Missing observation/reference is
unavailable as an error; typed conflicts use 409; invalid inputs use 400;
operational failures use 500.

```go
saved, err := c.Save(ctx, client.SaveInput{
    Project: "mnemos", Title: "transaction rule", Content: "writes use transactions",
    Type: "convention", TopicKey: "database/transactions",
    Evidence: []client.EvidenceReference{{Locator: "docs/decision.md", Relation: "supports"}},
})
if err != nil { return err }
checked, err := c.CheckEvidence(ctx, client.EvidenceCheckInput{
    ObservationID: saved.Observation.ID,
    EvidenceKey: saved.Observation.Evidence[0].Key, Status: "unavailable",
})
_ = checked
if client.IsConflict(err) { /* inspect the current version before retrying */ }
```

See [BACKUP.md](BACKUP.md) for the metadata-preserving snapshot path. These fields
add optional topic metadata, one owner-bound evidence table, and an optional original
`replacement_hash` on existing supersession links for original-request retry identity; they do not
introduce a topic hierarchy, revision ledger, check-history or source-document store.


## Scope B (personal/global) and global publication API

`POST /v1/observations`, `POST /v1/search`, `POST /v1/context`, `POST /v1/observations/batch`, `POST /v1/observations/neighborhood`, `POST /v1/correct`, `POST /v1/convention` accept optional `scope` (`project`, `personal`, `global`, `combined`); omitted keeps legacy project behavior. Writes reject `global`, `combined`, `all`, `auto` and unknown scopes before any storage write; `scope: "global"` through the three MCP write tools only applies to publish an existing eligible record. Direct `personal` needs both a server-side trusted subject and a separate explicit per-task no-project state from a trusted transport (missing fields, fixed identity, `FixedAgentID`, or request `scope` never substitute); project-bound trusted subjects still read their own personal rows through in-project `combined`. `combined` is independent of global publication: disabling global publication or clearing its independent approvers keeps current-project plus own-personal retrieval while stopping all existing global-grant projection; re-enabling restores still-approved grants. `GET /v1/capabilities` reports `scopes`, `personal_scope`, `global_publication`, and `scope_semantics` from store support plus transport-proven trusted identity/authorization; `personal` appears only with explicit no-project task proof, `global` only while publication is enabled with independent approvers, and `combined` appears for a transport that proves in-project own-personal retrieval even when global is closed; unproven capabilities stay closed. Explicit `include_raw` is owner-only on personal/project reads; other authors' raw rows and all global scope rows stay hidden even with `include_raw`, and initial screening plus pre-return visibility recheck share the same include/time conditions. Personal and cross-domain combined search rank by relevance before applying limits with deterministic tie-breakers and comparable lexical scores. Personal rows reside in independent tables, never in legacy `observations`, and legacy reads/snapshots/deletes never reach them. Global grants are created and independently approved/revoked through trusted-host endpoints:

- `POST /v1/global/publications` — body requires `observation_id`, `project`, `audience_subject`, explicit `applicable_project` (empty string explicitly means no-project audience; omitted is rejected), `valid_until`, `event_key`; only the caller's currently valid verified 8-type curated formal project record can be applied; the optional `reason` is persisted as `application_basis` and included in the application payload digest (same-key reason edits conflict); applications inherit the caller's Capture+Write and subject/project permission envelope; `session_id` is not applicable and rejected; personal records, wildcards, unverified records, and self-approval are rejected.
- `GET /v1/global/publications` — requires a trusted subject and project binding; lists grant metadata visible to the caller as author/requester/approver/audience or independently configured publication approver for the source project (verification reviewers gain no listing authority).
- `POST /v1/global/publications/{id}/approve` — independent approver (`basis`, `event_key`) configured under `[global_publication].approvers` for the source project with matching trusted project binding (never derived from `[verification].reviewers`); self-approval is rejected; approval is idempotent per event key and replay after revocation returns revoked.
- `POST /v1/global/publications/{id}/revoke` — author/requester/approver or independently configured publication approver under matching project binding records revoker, basis and `revocation_version`; revoked grants are immediately invisible and replaying an old apply/approve never restores them.

Reads check audience subject, applicable project, content hash/version, source project/author, 8-type curated formal eligibility, validity/expiry, latest trusted verification, and non-revoked status before sorting/pagination and re-verify before return; snapshot restore does not invent grants and personal rows remain owner-only. `write_stats` also reports low-cardinality publication application counters (`publication_requests`, `publication_submitted`, `publication_rejected`, `publication_replayed`, `publication_unknown`) without content, reason, event keys, projects, subjects, or sessions.
