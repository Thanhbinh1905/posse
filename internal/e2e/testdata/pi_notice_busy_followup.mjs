import { spawn as realSpawn, spawnSync } from "node:child_process";
import { readFile } from "node:fs/promises";
import vm from "node:vm";

const posse = process.env.POSSE_E2E_POSSE_BIN;
const source = (await readFile(process.env.POSSE_E2E_PI_EXTENSION, "utf8"))
  .replace(/^import .*;\n/gm, "")
  .replace('"posse"; // POSSE_EXECUTABLE', JSON.stringify(posse))
  .replace("export default function (pi)", "globalThis.start = function (pi)");
const handlers = new Map();
let received;
let watchArgs;
let notify;
const messageReceived = new Promise((resolve) => { notify = resolve; });
function spawn(command, args, options) {
  const child = realSpawn(command, args, options);
  if (args[0] === "watch") watchArgs = args;
  return child;
}
const context = vm.createContext({
  spawn,
  spawnSync,
  console,
  setTimeout,
  clearTimeout,
  setInterval,
  clearInterval,
  Text: class {},
  AssistantMessageComponent: undefined,
  ToolExecutionComponent: undefined,
});
vm.runInContext(source, context);
const ui = {
  notify() {},
  setWidget() {},
  setWorkingVisible() {},
  setHiddenThinkingLabel() {},
};
context.start({
  registerCommand() {},
  registerMessageRenderer() {},
  on(name, handler) { handlers.set(name, handler); },
  sendMessage(message, options) {
    if (options?.deliverAs !== "followUp" || options?.triggerTurn !== true) throw new Error("Notice was not queued as a follow-up");
    received = message.content;
    notify();
  },
});
await handlers.get("session_start")({}, { ui, sessionManager: { getSessionId: () => "busy-session" } });
handlers.get("agent_start")({}, { ui });
await Promise.race([
  messageReceived,
  new Promise((_, reject) => setTimeout(() => reject(new Error("Pi did not receive a Notice")), 5000)),
]);
const ack = spawnSync(posse, ["ack", "all"], { cwd: process.cwd(), env: process.env, stdio: "ignore" });
await handlers.get("session_shutdown")();
process.stdout.write(JSON.stringify({ ackExit: ack.status ?? 127, received, watchArgs }) + "\n");
if (!watchArgs?.includes("--continue-fresh")) throw new Error("Pi did not continue fresh Notices past held receipts");
