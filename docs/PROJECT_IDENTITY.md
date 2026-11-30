# Knowledge project and workspace identity

Mnemos uses two distinct identities. A **knowledge project** is the readable
`project` label on observations and native note queries. A **continuity
workspace** is the canonical worktree root and opaque key that authorizes
checkpoint and resume operations.

When a caller does not provide `project`, the CLI, hooks, MCP server and Pi
adapter derive the knowledge label from the current directory. A repository
subdirectory uses the repository root's name. A linked worktree uses its main
checkout's name, so those two directories can find the same knowledge. A
submodule uses its own name. An independent clone uses its own directory name;
clones with the same name can share a label. A non-Git directory uses its
basename, while home and filesystem roots provide no implicit label. An
explicit `project` takes priority, and existing stored labels are not
rewritten.

Continuity authorization does not use that label as proof of ownership.
Linked worktrees and independent clones retain different canonical workspace
keys even when their knowledge labels match. A checkpoint from one workspace
cannot be mutated or automatically resumed by another. Legacy sessions with
no workspace binding do not become resumable because their project matches.
For a non-Git directory, continuity still requires an explicit workspace root.

Use an explicit project to isolate knowledge when two unrelated repositories
have the same directory name. Changing the project label has no effect on
already saved observations; migrate them only through an explicit data process.
