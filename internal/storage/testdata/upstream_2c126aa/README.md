# Upstream schema sample

`0006`–`0009` are byte-for-byte copies of `internal/storage/migrations/` from
`polyxmedia/mnemos` commit `2c126aa0e139815a50dcd24c55f278fa809a3f2e`.
Versions `0001`–`0005` are byte-identical to this fork's files and are reused
by `TestSchemaBaselineSamples`. That test constructs disposable SQLite databases
for the fork through `0012` and upstream through `0009`, checks distinguishing
tables and columns, and pins the complete `sqlite_master` schema digests.

The fork's `0007`–`0009` are memory evolution, host session ID, and continuity.
Upstream's same numbers are session retrieval arm, native documents, and cues
with retrieval events. Numeric migration ledger entries therefore cannot identify
which history produced a database.
