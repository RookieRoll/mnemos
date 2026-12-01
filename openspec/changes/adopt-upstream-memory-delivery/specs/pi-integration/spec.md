# Spec Delta

## MODIFIED Requirements

### Requirement: The guardrail matches write tools independently of naming scheme

The pi-side guardrail SHALL recognize mnemos' write tools by name suffix, and SHALL recognize pi's file-editing tools by their own registered names, so that every combination of adapter prefix mode and installation route — including installation as a pi package, where the adapter prefixes the server name with the package name — still subjects mnemos writes to the write-boundary scanner and subjects file edits to the write-boundary scanner.

#### Scenario: A write through a directly configured server is scanned

- **WHEN** mnemos is configured directly in pi's MCP configuration and the model calls a mnemos write tool with a payload that trips the scanner
- **THEN** the call is blocked with a reason naming the triggered rules

#### Scenario: A write through a package-declared server is scanned

- **WHEN** mnemos is installed as a pi package, so the adapter exposes its tools under a package-derived name
- **THEN** a mnemos write tool called with a payload that trips the scanner is still blocked

#### Scenario: An unrelated tool is not treated as a mnemos write

- **WHEN** the model calls a tool whose name does not identify it as a mnemos write tool
- **THEN** the guardrail does not evaluate it and reports no block

#### Scenario: A write under any adapter prefix is scanned

- **WHEN** a harness without a dispatch matcher submits a mnemos write tool under a name the adapter derived from the server key, the prefix mode, or a package manifest
- **THEN** the write is evaluated by the scanner and blocked when its content trips the blocking risk

#### Scenario: The strict match is the default for the matcher-driven path

- **WHEN** the guardrail is reached without a harness declaring that it has no dispatch matcher
- **THEN** only the exact names the Claude Code matcher is installed for are treated as mnemos writes

#### Scenario: A pi file edit is recognized as an edit

- **WHEN** the model calls one of pi's file-editing tools with a casing that differs from the Claude Code matcher's
- **THEN** it is treated as a file edit and scanned without injecting memory through tool_call


### Requirement: Edits receive the write-boundary guardrail

Before a file-editing tool runs, mnemos SHALL evaluate the write-boundary guardrail. When the content being written trips the scanner, mnemos SHALL block the call and report why.

**Note on delivery.** Pi tool_call is guardrail-only; it does not retrieve or record memory delivery.

#### Scenario: A blocked edit does not also receive memory

- **WHEN** a file-editing tool call is blocked by the guardrail
- **THEN** the call is reported as blocked and no memory block is pushed for it

#### Scenario: A high-risk write is blocked with a reason

- **WHEN** a file-editing or mnemos-write tool is about to run with content that trips the write-boundary scanner
- **THEN** the tool call is blocked and the model is told why, naming the triggered rules

#### Scenario: An ordinary edit is unaffected

- **WHEN** a file-editing tool is about to run with ordinary content and no on-topic memory
- **THEN** the call proceeds normally with no block and no injected context

#### Scenario: The pre-tool push is not claimed where pi cannot deliver it

- **WHEN** a clean edit reaches tool_call
- **THEN** the extension does not retrieve memory or attempt a system-prompt rewrite through that event


## ADDED Requirements

### Requirement: Pi accepts supported version-one projections
Pi SHALL accept the five-field v1 projection and legacy three-field responses, validate fields and reject malformed or stale generation responses. Older strict three-field pi clients are not required to accept the five-field projection.

#### Scenario: Current CLI projection
- **WHEN** pi starts with the current CLI five-field projection
- **THEN** it uses its switches for that session generation

#### Scenario: Legacy projection
- **WHEN** an older CLI returns the valid three-field v1 projection
- **THEN** pi accepts it without guessing additional configuration

#### Scenario: Tool events cannot deliver cue context
- **WHEN** pi receives an edit tool_call
- **THEN** it runs the guardrail only, and a successful tool_result may record a touch; startup context uses before_agent_start


