import { readFile } from "node:fs/promises";
import { execFileSync, spawn as realSpawn } from "node:child_process";
import vm from "node:vm";

const binary = process.env.NOTICE_ACK_BIN;
const pluginPath = `${process.env.NOTICE_ACK_SOURCE}/internal/app/lead_opencode_plugin.js`;
const leadFile = process.env.NOTICE_ACK_LEAD_FILE;
const ackIDsFile = process.env.NOTICE_ACK_IDS;
const ackCodes = [];
const acknowledgedIDs = [];
const watchFailures = [];
const messages = [];
let promptCalls = 0;
let plugin;
let resolveFinished;
const finished = new Promise((resolve) => { resolveFinished = resolve; });

const source = (await readFile(pluginPath, "utf8"))
  .replace(/^import .*;\n/gm, "")
  .replace('const posse = "posse";', `const posse = ${JSON.stringify(binary)};`)
  .replace('const leadFile = "lead.md";', `const leadFile = ${JSON.stringify(leadFile)};`)
  .replace("export const PosseLead =", "globalThis.start =");

function spawn(command, args, options) {
  const child = realSpawn(command, args, options);
  if (args.includes("--handoff")) {
    child.once("close", (code) => {
      if (code !== 0) {
        watchFailures.push(code);
        if (watchFailures.length >= 2) resolveFinished({ failed: true });
      }
    });
  }
  return child;
}

const context = vm.createContext({
  spawn,
  readFile,
  console,
  setTimeout,
  clearTimeout,
  setInterval,
  clearInterval,
});
vm.runInContext(source, context);
const client = {
  session: {
    messages: async () => ({ data: messages }),
    prompt: async (request) => {
      promptCalls++;
      messages.push({ parts: request.body.parts });
      const ids = (await readFile(ackIDsFile, "utf8")).trim().split("\n");
      const id = ids[promptCalls - 1];
      if (!id) throw new Error(`no expected Notice ID for prompt ${promptCalls}`);
      execFileSync(binary, ["ack", id], { cwd: process.cwd(), env: process.env });
      acknowledgedIDs.push(id);
      ackCodes.push(0);
      if (promptCalls === 1) {
        const deadline = Date.now() + 10000;
        while (Date.now() < deadline) {
          try {
            await readFile(process.env.NOTICE_ACK_RELEASE);
            break;
          } catch {
            await new Promise((resolve) => setTimeout(resolve, 10));
          }
        }
        if (Date.now() >= deadline) throw new Error("test did not release the pending OpenCode turn");
      }
      await plugin.event({ event: { type: "session.idle", properties: { sessionID: "session-1" } } });
      if (ackCodes.length >= 2 && promptCalls >= 2) resolveFinished({ complete: true });
      return { data: {} };
    },
  },
  tui: { showToast() {} },
};
plugin = await context.start({ client, directory: process.cwd() });
await plugin.event({ event: { type: "session.idle", properties: { sessionID: "session-1" } } });
let timeout;
const result = await Promise.race([
  finished,
  new Promise((resolve) => { timeout = setTimeout(() => resolve({ timeout: true }), 15000); }),
]);
clearTimeout(timeout);
await plugin.dispose();
process.stdout.write(JSON.stringify({ result, promptCalls, ackCodes, acknowledgedIDs, watchFailures }) + "\n");
if (!result.complete || promptCalls !== 2 || acknowledgedIDs.length !== 2 || watchFailures.length !== 0) {
  throw new Error("OpenCode did not reclaim its acknowledged receipt and deliver the later Notice");
}
