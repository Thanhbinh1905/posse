import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import { spawnSync } from "node:child_process";
import { readFile } from "node:fs/promises";
import vm from "node:vm";

const extensionPath = process.env.POSSE_E2E_PI_EXTENSION;
const posse = process.env.POSSE_E2E_POSSE_BIN;
const source = (await readFile(extensionPath, "utf8"))
  .replace(/^import .*;\n/gm, "")
  .replace('"posse"; // POSSE_EXECUTABLE', JSON.stringify(posse))
  .replace("export default function (pi)", "globalThis.start = function (pi)");
const watchArgs = [];
let sendCalls = 0;
function spawn(_command, args) {
  if (args[0] !== "watch") throw new Error(`unexpected command: ${args.join(" ")}`);
  watchArgs.push(args);
  const child = new EventEmitter();
  child.stdout = new PassThrough();
  child.stderr = new PassThrough();
  child.kill = () => {};
  queueMicrotask(() => {
    child.stdout.once("end", () => child.emit("close", 0));
    child.stdout.end("state: already_active\ndestination: pi:test-session\npid: 123\n");
  });
  return child;
}
const context = vm.createContext({ spawn, spawnSync, console, setTimeout, clearTimeout, setInterval, clearInterval, Text: class {}, AssistantMessageComponent: undefined, ToolExecutionComponent: undefined });
vm.runInContext(source, context);
const handlers = new Map();
context.start({
  registerCommand() {},
  registerMessageRenderer() {},
  on(name, handler) { handlers.set(name, handler); },
  sendMessage() { sendCalls++; },
});
const ui = { notify() {}, setWidget() {}, setWorkingVisible() {}, setHiddenThinkingLabel() {} };
await handlers.get("session_start")({}, { ui, sessionManager: { getSessionId: () => "test-session", getEntries: () => [] } });
await new Promise((resolve) => setTimeout(resolve, 2_300));
await handlers.get("session_shutdown")();
process.stdout.write(JSON.stringify({ watchCount: watchArgs.length, sendCalls }) + "\n");
if (sendCalls !== 0 || watchArgs.length < 2 || watchArgs.some((args) => !args.includes("--continue-fresh"))) throw new Error("Pi created a model turn, omitted fresh-delivery mode, or did not re-arm after an already_active status");
