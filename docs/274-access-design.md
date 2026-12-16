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
ID-based write operations are implemented. The stock stdio `serve` entry now
provisions a fixed local policy after creating each exact MCP session: subject
`default`, project from the server workspace, canonical worktree identity, a
process-scoped host instance, and the generated session ID. The MCP connection
map applies that policy only to its current session. HTTP remains unbound in
the stateless stock server because an HTTP-supplied session ID cannot prove the
current concurrent host session. Skills and native recall inherit service
checks. Legacy contexts with no bound grant retain old behavior. Denied ID
reads use an untracked lookup so they cannot increment access counts. CLI hook
lifecycle and Pi capability policy remain unbound. `mnemos_save` accepts an
optional stable `event_key`; its subject/project-scoped receipt and the
observation/evolution write share the SQLite transaction, and replay returns
the saved result without rerunning mutation. This closes the observation save
event path only: skill/native writes and graph edge side effects do not yet use
the receipt transaction, so full R01–R10 is incomplete.

## R01–R10 evidence matrix

| Requirement | Evidence in this slice | Status / remaining verification |
|---|---|---|
| R01 Stable memory identity | Stock stdio serve binds host, default subject, worktree, process host instance, exact generated MCP session | Partial: CLI/HTTP/Pi host identities remain separate/unbound |
| R02 Explicit project | Stock policy fixes `serverProject`; `Scope` rejects caller project/subject changes | Partial: host project overrides are not modeled |
| R03 Session read/write mode | Per-session policy persists; readonly/closed gates tested | Partial: delegated policy issuance/config is absent |
| R04 Single designated writer | Local stock policy chooses `default`; actual MCP save denies alternate subject | Covered for local stock session, not delegated host issuance |
| R05 Independent recall/inject/capture | Separate checks in memory, skill, native and touch paths | Partial: hooks/Pi switches and all side effects are not bound |
| R06 Stable event idempotency | `mnemos_save.event_key` is hashed after service normalization; receipt and observation/evolution result commit atomically; default MCP serve verifies replay result, conflict, and write-failure rollback | Observation save path covered; restart on the integrated save path and multi-handle concurrent `mnemos_save` retries remain unverified |
| R07 Scope isolation | Memory, skill, native recall, MCP policy middleware and HTTP resolver context | Partial: indirect graph mutations, sync, and every route need proof |
| R08 Session recovery isolation | MCP session map keys exact connection; existing continuity remains owner/workspace scoped | Policy is not applied to CLI hook/Pi recovery selection |
| R09 Legacy/default compatibility | No-policy contexts preserve legacy; migration additive; stock MCP receives fixed policy | Old-default/empty-session transport matrix not run in this slice |
| R10 Pi lifecycle | Candidate Pi suite passed 68/68, including late startup/prompt/shutdown | Policy projection/binding/capability lifecycle not implemented |
