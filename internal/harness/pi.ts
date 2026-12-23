import { spawn } from "node:child_process";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

export default function (pi: ExtensionAPI) {
  const record = (name: string, payload: unknown) => new Promise<string>((resolve) => {
    let output = "";
    const child = spawn(POSSE_BINARY, ["_event", "pi", name], { stdio: ["pipe", "pipe", "ignore"], timeout: 2000 });
    child.stdout.on("data", (chunk) => { output += chunk; });
    child.on("error", () => resolve(""));
    child.on("close", () => resolve(output));
    child.stdin.on("error", () => {});
    child.stdin.end(JSON.stringify(payload));
  });
  for (const name of ["agent_start", "ui_prompt_start", "session_shutdown", "tool_call"] as const) {
    pi.on(name, async (event) => { await record(name, event); });
  }
  pi.on("agent_settled", async (event) => {
    const nudge = await record("agent_settled", event);
    if (nudge) pi.sendUserMessage(nudge);
  });
  let limited = false;
  pi.on("after_provider_response", async (event) => {
    // The response after a 429 shows that Pi retried inside the same request.
    if (limited || event.status === 429) await record(event.type, { status: event.status });
    limited = event.status === 429;
  });
  pi.on("agent_end", async (event) => {
    const messages = event.messages.filter((m) => m.role === "assistant" && m.stopReason === "error");
    if (messages.length) await record(event.type, { messages });
  });
}
