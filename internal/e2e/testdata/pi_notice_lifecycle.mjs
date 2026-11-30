import { spawn as realSpawn, spawnSync } from "node:child_process";
import { readFile } from "node:fs/promises";
import vm from "node:vm";

const extensionPath = process.env.POSSE_E2E_PI_EXTENSION;
const posse = process.env.POSSE_E2E_POSSE_BIN;
const source = (await readFile(extensionPath, "utf8"))
  .replace(/^import .*;\n/gm, "")
  .replace('"posse"; // POSSE_EXECUTABLE', JSON.stringify(posse))
  .replace("export default function (pi)", "globalThis.start = function (pi)");
class AssistantMessageComponent {
  updateContent(message) { this.lastMessage = message; this.visibleContent = message.content; }
  setHiddenThinkingLabel() {}
}
class ToolExecutionComponent {
  markExecutionStarted() {}
  render() { return ["tool row"]; }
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
  AssistantMessageComponent,
  ToolExecutionComponent,
});
vm.runInContext(source, context);

let watchArgs;
let received;
let ackExit = -1;
let sendCalls = 0;
const sendOutputs = [];
function spawn(command, args, options) {
  if (args[0] === "watch") watchArgs = args;
  return realSpawn(command, args, options);
}

const handlers = new Map();
const commands = new Map();
const ui = {
  notify() {},
  setStatus() {},
  setWidget() {},
  setWorkingVisible() {},
  setHiddenThinkingLabel() {},
};
const pi = {
  registerCommand(name, command) { commands.set(name, command); },
  registerMessageRenderer() {},
  on(name, handler) { handlers.set(name, handler); },
  sendMessage(message, options) {
    if (options?.triggerTurn !== true || options?.deliverAs !== "followUp") throw new Error("Notice did not wake the Lead");
    sendCalls++;
    sendOutputs.push(message.content);
    if (sendCalls === 1) throw new Error("fixture rejected the first Notice send");
    received = message.content;
    const ack = spawnSync(posse, ["ack", "all"], { cwd: process.cwd(), env: process.env, stdio: "ignore" });
    ackExit = ack.status ?? 127;
  },
};
context.start(pi);

await handlers.get("session_start")({ type: "session_start" }, {
  ui,
  sessionManager: { getSessionId: () => "pi-e2e-session" },
});
const deadline = Date.now() + 8_000;
while (received === undefined && Date.now() < deadline) await new Promise((resolve) => setTimeout(resolve, 10));
await handlers.get("session_shutdown")?.({ type: "session_shutdown" });
if (received === undefined) throw new Error(`Pi did not receive the Notice batch after ${sendCalls} send attempts`);
process.stdout.write(JSON.stringify({ received, ackExit, watchArgs, sendCalls, sendOutputs }));
if (sendCalls !== 2 || sendOutputs[0] !== sendOutputs[1]) throw new Error("Pi did not retry the exact Notice batch after the first send failed");
