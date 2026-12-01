# Spec Delta

## MODIFIED Requirements

### Requirement: Adapter projection is nonsecret and side effect free
Config projection for pi SHALL default to protocol_version 1 and return exactly disabled, continuity.enabled, retrieval.mode and experiment.enabled alongside protocol_version. Retrieval mode SHALL be push or index and default to push; experiment.enabled SHALL default to false. It SHALL not open storage, probe embedding or create files. An absent implicit default may use defaults; an absent explicit file SHALL fail.

#### Scenario: Secrets exist in the main configuration
- **WHEN** config --client pi reads configured server and provider credentials
- **THEN** the projection excludes both credentials and unrelated settings

#### Scenario: Explicit selector is misspelled
- **WHEN** its file does not exist
- **THEN** projection reports an error rather than silently selecting the default store

#### Scenario: Existing TOML has no delivery settings
- **WHEN** an existing configuration omits retrieval and experiment settings
- **THEN** the projection returns retrieval.mode push and experiment.enabled false
