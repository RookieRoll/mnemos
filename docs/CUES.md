# Action cues

Cues attach a curated memory to a command or edited path. They use `cmd:` for
shell commands and `path:` for project-relative glob patterns. A cue belongs to
an observation and follows its agent and knowledge project scope. The CLI
defaults to agent `default` and the current directory's project; use `--agent`
and `--project` to select another scope explicitly.

```sh
mnemos cue add 01EXAMPLE cmd:git commit path:**/migrations/*.sql --project my-app
mnemos cue list --project my-app
mnemos cue test --cmd "git commit -m fix" --project my-app
mnemos cue test --path src/migrations/0013_add_table.sql --project my-app
mnemos cue rm 01EXAMPLE cmd:git commit --project my-app
```

Import accepts one observation ID and cue per line; blank lines and `#`
comments are ignored. The entire file is validated and written in one
transaction.

```text
# migration review rules
01EXAMPLE path:**/migrations/*.sql
01EXAMPLE cmd:git commit
```

Run `mnemos cue import cues.txt --project my-app` to attach that file's cues.
`cue test` only previews matches. It does not deliver context, update cooldowns,
or create injection or delivery records.

## PreToolUse timing

Claude Code documents `hookSpecificOutput.additionalContext` as context read
on the next model request. For `PreToolUse`, Mnemos matches the command or path
from the submitted tool call and returns advisory context alongside its tool
result. The model can use it on the next request; it does not change the action
already submitted or its permissions. Local hook payload tests verify matching
and output shape, but do not prove real model-visible delivery or complete the
host acceptance task. See the [Claude Code hooks reference](https://code.claude.com/docs/en/hooks#add-context-for-claude)
and the implementation evidence report.
