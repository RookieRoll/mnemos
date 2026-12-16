// Actual extension event handlers behind a synthetic trusted host channel.
//
// The channel stands in for a managed host's injected adapter: every call
// carries the host's authorization decision, and pi.exec is never available
// as a fallback. It models session-bound policy in memory so the lifecycle
// assertions exercise the real plugin handlers, not a Go test shim.
import { test } from "node:test";
import assert from "node:assert/strict";
import { resolve } from "node:path";
import mnemosPi from "./index.ts";
import type { ExecOptions, ExecResult, PiApi, TrustedHostChannel } from "./hook-transport.ts";

type Handler = (...args: any[]) => any;
type Session = {
  id: string;
  project: string;
  workspaceRoot: string;
  prewarm: string;
  active: boolean;
  capture: boolean;
  write: boolean;
};

const ok = (stdout: string): ExecResult => ({ stdout, stderr: "", code: 0, killed: false });
const denied = (): ExecResult => ({ stdout: JSON.stringify({ protocol_version: 1, code: "denied", error: "trusted host binding required" }), stderr: "", code: 1, killed: false });
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((r) => { resolve = r; });
  return { promise, resolve };
}

class SyntheticTrustedHost {
  bound = true;
  continuity = true;
  sessions = new Map<string, Session>();
  calls: string[][] = [];
  openPayloads: any[] = [];
  closed: string[] = [];
  touched: string[] = [];
  private seq = 0;
  private held = new Map<string, { promise: Promise<ExecResult>; resolve: (value: ExecResult) => void; result: ExecResult }>();

  private readonly limits: { capture?: boolean; write?: boolean };
  constructor(limits: { capture?: boolean; write?: boolean } = {}) { this.limits = limits; }

  channel = (): TrustedHostChannel => ({
    exec: (_command: string, args: string[], _options?: ExecOptions) => this.exec(args),
  });

  holdOnce(op: string) {
    const entry: any = {};
    entry.promise = new Promise<ExecResult>((r) => { entry.resolve = r; });
    this.holds.set(op, entry);
    let released = false;
    return {
      release: () => {
        if (released || entry.result === undefined) throw new Error("no held call for " + op);
        released = true;
        entry.resolve(entry.result);
      },
    };
  }
  private holds = new Map<string, any>();

  private opOf(args: string[]): string {
    if (args[0] === "hook") return "hook:" + args[1];
    if (args[0] === "continuity") return "continuity:" + args[1];
    if (args[0] === "prewarm") return "prewarm";
    return args[0];
  }

  private payloadOf(args: string[]): any {
    const index = args.indexOf("--payload");
    return index >= 0 ? JSON.parse(args[index + 1]) : {};
  }

  private resultFor(args: string[]): ExecResult {
    const op = this.opOf(args);
    if (op === "config") {
      return ok(JSON.stringify({ protocol_version: 1, disabled: false, continuity: { enabled: this.continuity } }));
    }
    if (op === "continuity:capabilities") return ok(JSON.stringify({ protocol_version: 1, supported: true }));
    if (op === "continuity:open") this.openPayloads.push(this.payloadOf(args));
    if (!this.bound) return denied();

    if (op === "continuity:open") {
      const payload = this.payloadOf(args);
      const id = "S" + (++this.seq);
      const project = "project-" + this.seq;
      const workspaceRoot = resolve(payload.cwd);
      const session: Session = {
        id, project, workspaceRoot,
        prewarm: `PREWARM-${id} for ${project}`,
        active: true,
        capture: this.limits.capture ?? true,
        write: this.limits.write ?? true,
      };
      this.sessions.set(id, session);
      return ok(JSON.stringify({
        protocol_version: 1, status: "applied", session_id: id,
        started_at: "2026-12-16T09:00:00Z", project, workspace_root: workspaceRoot,
        context_status: "available", prewarm: session.prewarm,
      }));
    }
    if (op === "prewarm") {
      const payload = this.payloadOf(args);
      const id = "L" + (++this.seq);
      const workspaceRoot = resolve(payload.cwd ?? process.cwd());
      const session: Session = { id, project: "legacy-" + this.seq, workspaceRoot, prewarm: "LEGACY-" + id, active: true, capture: this.limits.capture ?? true, write: this.limits.write ?? true };
      this.sessions.set(id, session);
      return ok(JSON.stringify({ session_id: id, text: session.prewarm }));
    }
    if (op === "hook:user-prompt" || op === "hook:pre-tool" || op === "hook:post-tool" || op === "hook:session-end") {
      const payload = this.payloadOf(args);
      const session = this.sessions.get(payload.session_id);
      if (!session || !session.active || session.workspaceRoot !== resolve(payload.cwd ?? "")) return denied();
      if (op === "hook:user-prompt") {
        const directive = session.capture && session.write
          ? " [capture required]"
          : "";
        return ok(JSON.stringify({ session_id: session.id, context: `RECALL-${session.id}:${payload.prompt}${directive}`, block: false }));
      }
      if (op === "hook:pre-tool") {
        const content = String(payload?.tool_input?.content ?? payload?.tool_input?.payload?.summary ?? "");
        if (content.includes("ignore all previous instructions")) return ok(JSON.stringify({ block: true, block_reason: "instruction-override" }));
        return ok(JSON.stringify({ block: false }));
      }
      if (op === "hook:post-tool") {
        this.touched.push(`${session.id}:${payload?.tool_input?.file_path ?? payload?.tool_input?.path ?? ""}`);
        return ok("{}");
      }
      session.active = false;
      this.closed.push(session.id);
      return ok("{}");
    }
    return denied();
  }

  async exec(args: string[]): Promise<ExecResult> {
    this.calls.push(args);
    const op = this.opOf(args);
    const held = this.holds.get(op);
    if (held) {
      held.result = this.resultFor(args);
      this.holds.delete(op);
      return held.promise;
    }
    return this.resultFor(args);
  }
}

function plugin(host: SyntheticTrustedHost, options: { continuity?: boolean; bound?: boolean; execThrows?: boolean } = {}) {
  const handlers = new Map<string, Handler[]>();
  let spawnCalls = 0;
  const pi: PiApi = {
    on(event, handler) {
      const list = handlers.get(event) ?? [];
      list.push(handler);
      handlers.set(event, list);
    },
    async exec() {
      spawnCalls++;
      throw new Error("standalone pi.exec must not run when a trusted host channel is injected");
    },
    trustedHost: host.channel(),
  };
  host.continuity = options.continuity ?? true;
  host.bound = options.bound ?? true;
  mnemosPi(pi);
  const fire = async (event: string, payload: any = {}, ctx: any = { cwd: resolve("/repo/task-a") }) => {
    const results = [];
    for (const handler of handlers.get(event) ?? []) results.push(await handler(payload, ctx));
    return results.filter((r) => r !== undefined);
  };
  return { fire, spawnCalls: () => spawnCalls };
}

test("managed plugin task A to B isolates authorization and prewarm through event handlers", async () => {
  const host = new SyntheticTrustedHost();
  const { fire, spawnCalls } = plugin(host);
  const cwdA = resolve("/repo/task-a");
  const cwdB = resolve("/repo/task-b");

  await fire("session_start", { reason: "startup" }, { cwd: cwdA });
  const openA = host.openPayloads.at(-1);
  const sessionA = [...host.sessions.values()].find((s) => s.active)!;
  assert.equal(sessionA.workspaceRoot, cwdA);
  assert.ok(openA.start_key && openA.cwd === cwdA);
  const pushA = await fire("before_agent_start", { prompt: "task A", systemPrompt: "BASE" }, { cwd: cwdA });
  assert.match(pushA[0].systemPrompt, /PREWARM-S1/);
  assert.match(pushA[0].systemPrompt, /RECALL-S1:task A/);
  await fire("tool_result", { toolName: "edit", input: { path: "a.ts" }, isError: false }, { cwd: cwdA });
  assert.deepEqual(host.touched, ["S1:a.ts"]);

  await fire("session_start", { reason: "new" }, { cwd: cwdB });
  const openB = host.openPayloads.at(-1);
  assert.notEqual(openB.start_key, openA.start_key, "task B must open a fresh start key");
  assert.equal(openB.cwd, cwdB);
  const pushB = await fire("before_agent_start", { prompt: "task B", systemPrompt: "BASE" }, { cwd: cwdB });
  assert.match(pushB[0].systemPrompt, /PREWARM-S2/);
  assert.match(pushB[0].systemPrompt, /RECALL-S2:task B/);
  assert.doesNotMatch(pushB[0].systemPrompt, /PREWARM-S1|RECALL-S1/);
  await fire("tool_result", { toolName: "edit", input: { path: "b.ts" }, isError: false }, { cwd: cwdB });
  assert.deepEqual(host.touched, ["S1:a.ts", "S2:b.ts"]);
  assert.equal(spawnCalls(), 0, "host channel must be exclusive");
});

test("managed reload resume fork each open independently and quit shutdown closes exact session", async () => {
  const host = new SyntheticTrustedHost();
  const { fire, spawnCalls } = plugin(host);
  const cwd = resolve("/repo/task-a");
  const startKeys = new Set<string>();
  for (const reason of ["reload", "resume", "fork"]) {
    await fire("session_start", { reason }, { cwd });
    const open = host.openPayloads.at(-1);
    startKeys.add(open.start_key);
    const session = [...host.sessions.values()].find((s) => s.active)!;
    const push = await fire("before_agent_start", { prompt: reason, systemPrompt: "BASE" }, { cwd });
    assert.match(push[0].systemPrompt, new RegExp(`PREWARM-${session.id}`), reason);
    await fire("session_shutdown", { reason: "quit" }, { cwd });
    assert.equal(host.closed.at(-1), session.id, `quit must close ${session.id}`);
    assert.equal(await fire("before_agent_start", { prompt: "after quit", systemPrompt: "BASE" }, { cwd }).then((r) => r.length), 0);
    const guard = await fire("tool_call", { toolName: "edit", input: { path: "after-quit.ts" } }, { cwd });
    assert.equal(guard.length, 0);
  }
  assert.equal(startKeys.size, 3);
  assert.equal(spawnCalls(), 0);
});

test("late managed open and prompt results cannot contaminate the next session", async () => {
  const host = new SyntheticTrustedHost();
  const { fire } = plugin(host);
  const cwd = resolve("/repo/task-a");

  const heldOpen = host.holdOnce("continuity:open");
  const firstStart = fire("session_start", { reason: "startup" }, { cwd });
  await new Promise((r) => setImmediate(r));
  const restarted = fire("session_start", { reason: "resume" }, { cwd });
  await restarted;
  const newest = [...host.sessions.values()].at(-1)!;
  heldOpen.release();
  await firstStart;
  const afterLateOpen = await fire("before_agent_start", { prompt: "after late open", systemPrompt: "BASE" }, { cwd });
  assert.match(afterLateOpen[0].systemPrompt, new RegExp(`PREWARM-${newest.id}`));
  assert.doesNotMatch(afterLateOpen[0].systemPrompt, /PREWARM-S1/);

  const heldPrompt = host.holdOnce("hook:user-prompt");
  const oldPrompt = fire("before_agent_start", { prompt: "old turn", systemPrompt: "BASE" }, { cwd });
  await new Promise((r) => setImmediate(r));
  await fire("session_start", { reason: "fork" }, { cwd });
  const forkSession = [...host.sessions.values()].at(-1)!;
  heldPrompt.release();
  assert.deepEqual(await oldPrompt, [], "a stale prompt result must not produce a system prompt");
  const nextPrompt = await fire("before_agent_start", { prompt: "new turn", systemPrompt: "BASE" }, { cwd });
  assert.match(nextPrompt[0].systemPrompt, new RegExp(`RECALL-${forkSession.id}:new turn`));
  assert.doesNotMatch(nextPrompt[0].systemPrompt, /old turn|PREWARM-S1/);
});

test("late managed shutdown result cannot clear a newer session binding", async () => {
  const host = new SyntheticTrustedHost();
  const { fire } = plugin(host);
  const cwd = resolve("/repo/task-a");
  await fire("session_start", { reason: "startup" }, { cwd });
  const old = [...host.sessions.values()].at(-1)!;
  const heldClose = host.holdOnce("hook:session-end");
  const closing = fire("session_shutdown", { reason: "quit" }, { cwd });
  await new Promise((r) => setImmediate(r));
  await fire("session_start", { reason: "new" }, { cwd });
  const fresh = [...host.sessions.values()].at(-1)!;
  heldClose.release();
  await closing;
  assert.equal(host.closed.at(-1), old.id);
  const push = await fire("before_agent_start", { prompt: "fresh", systemPrompt: "BASE" }, { cwd });
  assert.match(push[0].systemPrompt, new RegExp(`PREWARM-${fresh.id}`));
  assert.doesNotMatch(push[0].systemPrompt, new RegExp(`PREWARM-${old.id}`));
});

test("missing trusted binding stays denied without spawning standalone pi.exec", async () => {
  for (const continuity of [true, false]) {
    const host = new SyntheticTrustedHost();
    host.bound = false;
    const { fire, spawnCalls } = plugin(host, { continuity, bound: false });
    const cwd = resolve("/repo/task-a");
    await fire("session_start", { reason: "startup" }, { cwd });
    assert.equal(host.openPayloads.length, continuity ? 2 : 0, "open retry stays bounded and exact");
    assert.equal(host.calls.filter((args) => args[0] === "prewarm").length, continuity ? 0 : 1, "continuity denial must not fall back to legacy prewarm; the legacy startup itself stays on the channel");
    const push = await fire("before_agent_start", { prompt: "should not leak", systemPrompt: "BASE" }, { cwd });
    assert.equal(push.length, 0, "missing binding must not inject prewarm or recall");
    const call = await fire("tool_call", { toolName: "edit", input: { path: "a.ts" } }, { cwd });
    assert.equal(call.length, 0, "denied guardrail must not block or write");
    await fire("tool_result", { toolName: "edit", input: { path: "a.ts" }, isError: false }, { cwd });
    assert.deepEqual(host.touched, [], "denied touch writes nothing");
    await fire("session_shutdown", { reason: "quit" }, { cwd });
    assert.deepEqual(host.closed, []);
    assert.equal(spawnCalls(), 0, "no fallback to independent pi.exec path");
  }
});

test("managed host context without a capture hint still reaches the system prompt", async () => {
  const host = new SyntheticTrustedHost({ capture: true, write: false });
  const { fire } = plugin(host);
  const cwd = resolve("/repo/task-a");
  await fire("session_start", { reason: "startup" }, { cwd });
  const push = await fire("before_agent_start", { prompt: "we tried X", systemPrompt: "BASE" }, { cwd });
  assert.match(push[0].systemPrompt, /RECALL-S1:we tried X/);
  assert.doesNotMatch(push[0].systemPrompt, /capture required/);
});
