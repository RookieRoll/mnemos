# Claude native note index

Native note indexing is optional and reads only the Claude configuration root
named in the selected TOML file:

```toml
[native_memory]
enabled = true
root = "/path/to/isolated/claude-config"
```

Mnemos reads Markdown files under `projects/*/memory/` and stores a rebuildable
FTS projection in its SQLite file. It does not edit Claude's files. `MEMORY.md`,
non-Markdown files, symlinks and files larger than 256 KiB are skipped.

```sh
mnemos native sync
mnemos native rebuild
mnemos native search migrations --project my-app
mnemos native get native:0123456789abcdef --project my-app
mnemos native search migrations --project my-app --cross-project
```

Search returns a separate native section with note ID, project, configured
root and modification time. The MCP `mnemos_search` response uses
`native_results`; `mnemos_get_many` accepts `native:` IDs and returns them in
`native_items`. The `native_cross_project` MCP option must be explicit to
search or read another project. Both paths remain limited to the configured
root. A read checks the source file again and reports a stale note rather
than returning changed cached content. Safety scanning and byte budgets apply
to returned note material.

Native notes remain distinct from curated observations. They do not enter
observation decay, promotion, near duplicate merging, dream journaling or the
logical JSON export. Disable the feature by setting `enabled = false`; the
projection remains rebuildable in the database.
