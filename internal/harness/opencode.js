import { spawn } from "node:child_process";

export const PosseEvents = async () => {
  const record = (name, payload) => new Promise((resolve) => {
    const child = spawn(POSSE_BINARY, ["_event", "opencode", name], { stdio: ["pipe", "ignore", "ignore"], timeout: 2000 });
    child.on("error", resolve);
    child.on("close", resolve);
    child.stdin.on("error", () => {});
    child.stdin.end(JSON.stringify(payload));
  });
  return {
    dispose: async () => { await record("dispose", { reason: "instance_disposed" }); },
    event: async ({ event }) => {
      if (["session.status", "session.idle", "session.error", "permission.asked", "question.asked", "server.instance.disposed"].includes(event.type)) {
        await record(event.type, event);
      }
    },
    "tool.execute.after": async (input, output) => {
      await record("tool.execute.after", { tool: input.tool, args: output.args ?? input.args });
    },
  };
};
