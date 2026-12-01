import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import { readFile } from "node:fs/promises";
import vm from "node:vm";

const pluginPath = `${process.env.NOTICE_STATUS_SOURCE}/internal/app/lead_opencode_plugin.js`;
const leadFile = process.env.NOTICE_STATUS_LEAD_FILE;
const watchArgs = [];
let promptCalls = 0;
const fastTimeout = (callback, delay, ...args) => setTimeout(callback, Math.min(delay, 5), ...args);
const source = (await readFile(pluginPath, "utf8"))
  .replace(/^import .*;\n/gm, "")
  .replace('const leadFile = "lead.md";', `const leadFile = ${JSON.stringify(leadFile)};`)
  .replace("export const PosseLead =", "globalThis.start =");
function spawn(_command, args) {
  if (args[0] !== "watch") throw new Error(`unexpected command: ${args.join(" ")}`);
  watchArgs.push(args);
  const child = new EventEmitter();
  child.stdout = new PassThrough();
  child.kill = () => {};
  queueMicrotask(() => {
    child.stdout.once("end", () => child.emit("close", 0));
    child.stdout.end("state: already_active\ndestination: opencode:test-session\npid: 123\n");
  });
  return child;
}
const context = vm.createContext({ spawn, readFile, console, setTimeout: fastTimeout, clearTimeout });
vm.runInContext(source, context);
const plugin = await context.start({ client: { session: { prompt: async () => { promptCalls++; } } }, directory: process.cwd() });
await plugin.event({ event: { type: "session.idle", properties: { sessionID: "test-session" } } });
await new Promise((resolve) => setTimeout(resolve, 100));
await plugin.dispose();
process.stdout.write(JSON.stringify({ watchCount: watchArgs.length, promptCalls }) + "\n");
if (promptCalls !== 0 || watchArgs.length < 6) throw new Error(`OpenCode paused on ordinary already_active status results: watches=${watchArgs.length} prompts=${promptCalls}`);
