import { spawn } from "node:child_process";
import { once } from "node:events";
import { createInterface } from "node:readline";
import assert from "node:assert/strict";
import type { TestContext } from "node:test";

export async function openTestMCP(t: TestContext, binary: string, config: string, env: NodeJS.ProcessEnv, cleanup?: () => void) {
  const server = spawn(binary, ["--config", config, "serve"], { env, stdio: ["pipe", "pipe", "pipe"], windowsHide: true });
  const closed = once(server, "close");
  const lines = createInterface({ input: server.stdout });
  let stderr = "";
  server.stderr.on("data", (chunk) => { stderr = (stderr + chunk.toString()).slice(-2000); });
  let nextID = 0;
  const pending = new Map<number, { resolve(value: any): void; reject(reason: any): void; timer: NodeJS.Timeout }>();
  lines.on("line", (line) => {
    const message = JSON.parse(line);
    const request = pending.get(message.id);
    if (!request) return;
    pending.delete(message.id);
    clearTimeout(request.timer);
    if (message.error) request.reject(new Error(JSON.stringify(message.error)));
    else request.resolve(message.result);
  });
  server.on("error", (error) => { for (const request of pending.values()) request.reject(error); });
  t.after(async () => {
    for (const request of pending.values()) clearTimeout(request.timer);
    server.stdin.end();
    const timer = setTimeout(() => server.kill(), 3000);
    try {
      await closed;
    } finally {
      clearTimeout(timer);
      lines.close();
      cleanup?.();
    }
  });
  const request = (method: string, params: any = {}) => new Promise<any>((resolveRequest, reject) => {
    const id = ++nextID;
    const timer = setTimeout(() => { pending.delete(id); reject(new Error(`${method} timed out: ${stderr}`)); }, 12_000);
    pending.set(id, { resolve: resolveRequest, reject, timer });
    server.stdin.write(JSON.stringify({ jsonrpc: "2.0", id, method, params }) + "\n");
  });
  const call = async (name: string, args: Record<string, unknown>) => {
    const result = await request("tools/call", { name, arguments: args });
    assert.equal(result.isError ?? false, false, JSON.stringify(result));
    return result.structuredContent ?? JSON.parse(result.content.find((c: any) => c.type === "text").text);
  };
  await request("initialize", { protocolVersion: "2025-03-26", capabilities: {}, clientInfo: { name: "mnemos-pi-test", version: "0.14.0" } });
  server.stdin.write(JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }) + "\n");
  return { request, call };
}
