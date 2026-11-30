# Delivery host-confirmation contract

## Decision

Mnemos' current production delivery paths must persist `host_confirmed = 0`.
The event's `displayed_ids` and `chars` describe the final context selected and
serialized by Mnemos. They are not proof that a host accepted the response.

`delivery.Decision` therefore has no caller-settable confirmation boolean, and
the SQLite delivery store writes the confirmation column as the literal `0`.
A valid host-session identifier, non-empty local stdout, or a successful write
does not change that value. A future confirmation path needs a distinct,
trusted receipt from the host integration and tests for that receipt contract.

## Integration evidence

Mnemos currently uses Claude Code command hooks. The [Claude Code hooks
reference](https://code.claude.com/docs/en/hooks#add-context-for-claude) says
`additionalContext` is consumed on the next model request; for `PreToolUse` it
appears alongside the tool result. The [PreToolUse decision-control
fields](https://code.claude.com/docs/en/hooks#pretooluse-decision-control) list
permission decisions, decision reasons, input updates, and additional context.
They do not define a receipt callback or an acknowledgment field for command
hooks. `PostToolUse` reports tool completion and tool output, not acceptance of
the preceding hook context. So these contracts provide no trustworthy signal
for setting `host_confirmed = 1` in the current Mnemos integration.

The regression test `TestDeliveryEventsRemainUnconfirmedWithoutHostReceipt`
records local prompt-hook, pre-tool, prewarm, and recovery output with a host
session ID, then verifies that the selected references and character counts
persist while every host-confirmation value remains false. The test does not
claim actual Claude Code host delivery.

OpenSpec task 4.1's event schema is unchanged. Item 77 accepts that cue context
from Claude `PreToolUse` is available with the tool result to the next model
request; tasks 2.4, 3.4, and 7.2 still need real Claude Code host validation.
Local hook output or Pi execution cannot prove that Claude exposed the text to
the model. Separately, the current Claude command-hook contract has no trusted
receipt callback, so even host-visible cue text does not set
`host_confirmed = true`.

## Reproducible verification

Environment: Windows amd64, Go `go1.27.4`; `GOCACHE` was set to
`D:\software\Orca\mnemos\mnemos-adopt-upstream-memory-delivery\.tmp-confirm-go-cache`
and `TEMP`/`TMP` to `.tmp-confirm-test` inside the same workspace. Tests used
temporary databases and fixture data; no live Mnemos config, database, Claude
Code host, or Pi host was used.

The focused regression and adjacent final-output checks passed:

```powershell
go test ./cmd/mnemos ./internal/prewarm ./internal/storage -run 'TestDeliveryEventsRemainUnconfirmedWithoutHostReceipt|TestPromptDecisionMatchesRenderedOutput|TestPreToolDecisionMatchesRenderedOutput|TestDeliveryDecisionMatchesFinalBudgetedContext' -count=1 -v -timeout=180s
```

All selected tests passed, including all four `prompt_hook`, `pre_tool`,
`prewarm`, and `recovery` subtests of
`TestDeliveryEventsRemainUnconfirmedWithoutHostReceipt`.

`go vet ./...` exited 0 with no output. With `CGO_ENABLED=0`, `go build ./...`
exited 0; Go printed a module-cache stat-cache warning (`Access is denied`)
while writing under `D:\go\pkg\mod\cache\download`, but completed the build.

The full run was:

```powershell
go test ./... -count=1 -timeout=5m
```

It exited nonzero. The complete captured output is in
[`2026-11-host-confirmation-full-go-test.log`](2026-11-host-confirmation-full-go-test.log).
`cmd/mnemos` failed `TestRunDoctorFlagsObsoleteHooks`: the dirty cue draft changes
the doctor output to identify the newly installed `PreToolUse just-in-time
memory` hook, while the existing assertion expects that hook to be reported as
obsolete. `internal/dream` failed
`TestMergedAgentStillUpdatesFromNewCorrections` with `dream: maintenance lease
is busy`. No unrelated files were changed to mask these failures.

The OpenSpec CLI was rerun with
`openspec instructions apply --change adopt-upstream-memory-delivery --json`:
`19/22` tasks complete. The remaining unchecked tasks are 2.4 at `tasks.md:14`,
3.4 at `tasks.md:21`, and 7.2 at `tasks.md:44`; no task checkbox was changed.
