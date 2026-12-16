# Matter 274 scoped access foundation

This first implementation slice gives host adapters one small authorization
contract rather than treating model-authored `agent_id` or `project` as proof
of authority.

## Identity and policy

An authorized session is identified by the tuple `(host_id, subject_id,
project_id, workspace_id, host_instance, session_id)`. All six values are
required. A transport may omit requested subject/project labels to inherit the
host binding, or repeat the same labels; a conflicting label is denied. It
cannot select a different writer or capability.

The persisted policy is attached to the exact session. `closed` denies all
delegated knowledge capabilities; `read_only` can independently enable recall,
injection, and capture; `read_write` additionally permits writes only when the
bound subject equals the host-selected `writer_id`. This does not change legacy
sessions with no policy row. Checkpoint ownership and session close remain
separate continuity operations.

## Persistence

Migration 0017 adds session policy rows and a durable source-event receipt key
space `(domain, subject_id, project_id, event_key)`. Receipt payload hashes are
kept separate from results. `DB.ApplyScopedEvent` executes mutation and receipt
in one immediate SQLite transaction, replays the stored result for an identical
event, and rejects a reused key with a different payload. Failed mutations roll
back both data and receipt.

## Boundary of this slice

The policy types, SQLite persistence, generic atomic event primitive, and
memory-service checks for recall, context injection, capture, ID detail, and
ID-based write operations are implemented. MCP can provision a policy through
an injected trusted `HostPolicy` callback and applies it to the connection's
current session; HTTP can bind policy through an injected authenticated
`HostSession` resolver. The stock CLI server does not install either provider,
so legacy deployments remain unbound until a host supplies trusted state.
Skills and native recall now inherit the same service-context checks. Legacy
contexts with no bound grant retain old behavior. Denied ID reads use an
untracked lookup so they cannot increment access counts. CLI hook payloads,
Pi policy projection/lifecycle, native synchronization side effects, and full
related graph/native/skill route coverage still need integration before the
full R01–R10 contract can be claimed. No Bot role or new product dependency is
introduced.

## R01–R10 evidence matrix

| Requirement | Evidence in this slice | Status / remaining verification |
|---|---|---|
| R01 Stable memory identity | Six-field `access.Identity`; exact session policy key | Partial: no host adapter mints/binds it yet |
| R02 Explicit project | `Scope` rejects conflicting project and inherits the bound project | Partial: host project resolution is not integrated |
| R03 Session read/write mode | Migration 0017 and memory-service capability gates | Partial: grant provisioning routes are not wired |
| R04 Single designated writer | `WriterID` comparison; read-only and wrong-writer unit cases | Implemented in policy primitive; host binding unverified |
| R05 Independent recall/inject/capture | Separate policy bits enforced in search/context/save | Partial: automatic hooks and all capture routes are not wired |
| R06 Stable event idempotency | `ApplyScopedEvent`; persisted replay after reopen, conflict, rollback, two DB handles | Tested for generic transactional primitive; domain write callers must adopt it |
| R07 Scope isolation | Memory search/context/details/direct ID writes, skill list/match/write, native recall, and HTTP/MCP middleware enforce scope when bound | Partial: native synchronization, all tool handlers/routes, and indirect graph mutations need wider tests |
| R08 Session recovery isolation | Existing continuity implementation remains unchanged | Not extended to policy binding or cross-host source selection |
| R09 Legacy/default compatibility | No-policy contexts preserve legacy behavior; migration is additive | Tested for absent policy; full old-default/empty-session transport suite not run |
| R10 Pi lifecycle | Existing Pi suite still verifies session generations and late-result discard | Policy projection/binding and capability toggles not implemented |
