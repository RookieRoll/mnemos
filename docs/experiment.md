# Local push/index experiment protocol

This protocol is fixed before any local host result is read. Use a disposable
`--config` TOML file and SQLite database, plus test prompts and a dedicated
Claude Code configuration directory. A real Claude Code host must confirm text
entering model-visible context before an effect result is accepted. No real
host result is claimed by the implementation tests.

## Window and collection

Set `[experiment] enabled = true`, an RFC3339 `start`, and a `version` that
names the delivery policy and scoring rules. Any change to delivery selection,
budget, hook behavior, or score threshold starts a new version and start time.
The configured `[retrieval] mode` remains the fallback for calls without a
reliable host session ID; such calls are excluded from the randomized groups.
The assignment key is harness kind, host session ID, and version. Export and
report only one version/window at a time.

Raw collection defaults to off. For blind prompt labels, explicitly set
`collect_prompts = true`, a positive `retention`, and `export_path` to a file in
the isolated experiment directory. The current CLI sample uses only unexpired
prompt inputs; command/path collection is independently optional. Each
decision write and `mnemos prune` deletes expired raw inputs. Keep the private
scoring log away from the person labelling samples.

## Blind labels and scoring

Run `mnemos --config lab.toml experiment sample --n 100 --seed 20261130`.
The command writes a JSON array to `export_path`; each row has the prompt,
candidate memory title and bounded content, with `Relevant` initially null.
The rows have no arm, score, or displayed flag. It also writes a private
`export_path.events.json` scoring log with the candidate/displayed IDs. Give
only the first file to the labeller; have the labeller set `Relevant` to true
or false and save a separate labelled JSON file. The fixed seed and ordered
event query make a repeated export byte identical while the database, inputs,
window and retention state are unchanged.

Run `mnemos --config lab.toml experiment score --labels labelled.json` to
obtain the share of labelled prompt events with a helpful candidate. Shown
precision requires trusted display records. When none are available, `Shown`
is empty and precision is unavailable. Unlabelled pairs and unknown events are skipped. This fork records
candidate IDs but no candidate scores, so score-floor replay is omitted from
the report; no score-floor effect is inferred.

## Conversation report

Create a JSON array of `WindowedConversation` records from **real** Claude Code
transcripts and delivery events. Each row carries `Version`, `StartedAt`,
`HostID`, `Arm`, `Found`, `Excluded`, `Metrics` (typed prompts, pushback, memory
mentions, `mnemos_get_many` opens and searches) and `Delivery` (prompt hook
events/fires, cue/pretool fires and injected characters). Count only user
prompts and do not count synthetic harness prompts. Record missing transcripts
as `Found: false`, rather than silently dropping assigned sessions. The
delivery counts must be reconciled against the same database's event log;
the event's selected IDs and character count describe the prepared hook payload,
not an acknowledgment from the host. The command-hook protocol returns JSON to
the host but provides no trusted receipt callback to Mnemos, so production
delivery writes keep `host_confirmed = false`. Use the real Claude Code debug
log and a model-visible context check for host acceptance; a local hook run or
its database event is not that evidence. For action cues, Mnemos matches the
submitted PreToolUse command or path and returns `additionalContext` alongside
the tool result for the next model request. This is advisory context for the
next step; it does not modify the already-submitted action or its permissions.
The real-host task remains open until the context is verified in Claude Code.

Run `mnemos --config lab.toml experiment report --labels labelled.json
--conversations conversations.json`. The report excludes records outside the
configured version/start and marks the window incomparable if any were
supplied. No winner is declared if either arm has fewer than 40 measured
conversations or 400 typed prompts, prompt-hook coverage is below 80%, or an
arm's two longest conversations hold more than 50% of its prompts. A split
more than three standard deviations from 50/50 is a data problem. More than
20% missing transcripts is reported as a warning. Rates are pooled over
prompts, with a fixed 2000-resample cluster bootstrap over conversations
(seed 20261107) for 95% intervals. Primary measure: saved memories mentioned
in replies per 100 prompts. Pushback is the guardrail; injected characters
per prompt is the cost tiebreaker. The same labelled sample, event log,
conversation metrics and window produce the same JSON report.

The report's conversation metrics are an operator-supplied offline manifest;
the CLI does not parse Claude Code transcripts itself. Preserve the manifest,
labelled sample, scoring log, configured start/version and host transcript
hashes as evidence for an actual evaluation. Do not call a synthetic or
manifest-only report a host result.
