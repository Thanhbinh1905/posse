import { readFile } from "node:fs/promises";
import { execFileSync, spawn as realSpawn } from "node:child_process";
import vm from "node:vm";

const binary = process.env.NOTICE_REJECT_BIN;
const pluginPath = `${process.env.NOTICE_REJECT_SOURCE}/internal/app/lead_opencode_plugin.js`;
const leadFile = process.env.NOTICE_REJECT_LEAD_FILE;
const noticeID = process.env.NOTICE_REJECT_ID;
const calls = [];
const watchArgs = [];
let plugin;
let resolveFinished;
const finished = new Promise((resolve) => { resolveFinished = resolve; });

const source = (await readFile(pluginPath, "utf8"))
  .replace(/^import .*;\n/gm, "")
  .replace('const posse = "posse";', `const posse = ${JSON.stringify(binary)};`)
  .replace('const leadFile = "lead.md";', `const leadFile = ${JSON.stringify(leadFile)};`)
  .replace("export const PosseLead =", "globalThis.start =");

function spawn(command, args, options) {
  if (args[0] === "watch") watchArgs.push(args);
  return realSpawn(command, args, options);
}

const context = vm.createContext({
  spawn,
  readFile,
  console: { error() {} },
  setTimeout,
  clearTimeout,
});
vm.runInContext(source, context);
const client = {
  session: {
    prompt: async (request) => {
      calls.push(request.body.parts[0].text);
      if (calls.length === 1) throw new Error("definite prompt rejection");
      execFileSync(binary, ["ack", noticeID], { cwd: process.cwd(), env: process.env });
      await plugin.event({ event: { type: "session.idle", properties: { sessionID: "ack-session" } } });
      resolveFinished({ complete: true });
      return { data: {} };
    },
  },
  tui: { showToast() {} },
};
plugin = await context.start({ client, directory: process.cwd() });
await plugin.event({ event: { type: "session.idle", properties: { sessionID: "ack-session" } } });
let timeout;
const result = await Promise.race([
  finished,
  new Promise((resolve) => { timeout = setTimeout(() => resolve({ timeout: true }), 15000); }),
]);
clearTimeout(timeout);
await plugin.dispose();
process.stdout.write(JSON.stringify({ result, calls, watchArgs }) + "\n");
if (!result.complete || calls.length !== 2 || !calls[0].includes("notices[") || calls[0] !== calls[1] || !watchArgs.every((args) => args.includes("opencode:ack-session"))) {
  throw new Error("OpenCode did not retry the exact AXI batch after a definite prompt rejection");
}
