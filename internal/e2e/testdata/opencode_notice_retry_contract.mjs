import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import { readFile } from "node:fs/promises";
import vm from "node:vm";

const pluginPath = `${process.env.NOTICE_RETRY_SOURCE}/internal/app/lead_opencode_plugin.js`;
const leadFile = process.env.NOTICE_RETRY_LEAD_FILE;
const source = (await readFile(pluginPath, "utf8"))
  .replace(/^import .*;\n/gm, "")
  .replace('const leadFile = "lead.md";', `const leadFile = ${JSON.stringify(leadFile)};`)
  .replace("export const PosseLead =", "globalThis.start =");
const fastTimeout = (callback, delay, ...args) => setTimeout(callback, Math.min(delay, 5), ...args);

async function loadPlugin(mode) {
  const watches = [];
  const prompts = [];
  const children = [];
  let plugin;
  let rejectFirst;
  const context = vm.createContext({
    spawn(_command, args) {
      const child = new EventEmitter();
      child.stdout = new PassThrough();
      child.kill = () => {};
      children.push(child);
      if (mode === "stale-session") {
        watches.push(args);
      } else if (mode === "bounded") {
        watches.push(args);
        queueMicrotask(() => {
          child.stdout.once("end", () => child.emit("close", 1));
          child.stdout.end("");
        });
      } else if (mode === "prompt-bounded") {
        watches.push(args);
        queueMicrotask(() => {
          child.stdout.once("end", () => child.emit("close", 0));
          child.stdout.end("project: shop\nnotices[1]{id}:\n  1\ndelivery:\n  delivery_id: batch-1\n");
        });
      } else {
        const index = watches.length;
        watches.push(args);
        const payload = index < 2
          ? `project: shop\nnotices[1]{id}:\n  ${index + 1}\ndelivery:\n  delivery_id: batch-${index + 1}\n`
          : "state: timeout\n";
        queueMicrotask(() => {
          child.stdout.once("end", () => child.emit("close", 0));
          child.stdout.end(payload);
          if (index === 1) setTimeout(() => rejectFirst(new Error("prompt rejected")), 10);
        });
      }
      return child;
    },
    readFile,
    console: { error() {} },
    setTimeout: fastTimeout,
    clearTimeout,
  });
  vm.runInContext(source, context);
  const client = {
    session: {
      prompt: ({ body }) => {
        const text = body.parts[0].text;
        prompts.push(text);
        if (text.includes("delivery-error")) return Promise.resolve({ data: {} });
        if (mode === "prompt-bounded") return Promise.reject(new Error("prompt rejected"));
        if (prompts.length === 1) return new Promise((_resolve, reject) => { rejectFirst = reject; });
        return Promise.resolve({ data: {} }).then(async (result) => {
          await plugin.event({ event: { type: "session.idle", properties: { sessionID: "test-session" } } });
          return result;
        });
      },
    },
  };
  plugin = await context.start({ client, directory: process.cwd() });
  await plugin.event({ event: { type: "session.idle", properties: { sessionID: "test-session" } } });
  return { plugin, watches, prompts, children };
}

const bounded = await loadPlugin("bounded");
const boundedDeadline = Date.now() + 500;
while (bounded.prompts.length === 0 && Date.now() < boundedDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
await new Promise((resolve) => setTimeout(resolve, 30));
const deliveryError = '[posse | Posse -> Lead project | delivery-error]\nbody: "Notice delivery paused after bounded retries. Run `posse` to inspect open Notices. Repair delivery, then use /posse-notices retry. Held receipts remain unresolved."';
if (bounded.watches.length !== 5 || bounded.prompts.length !== 1 || bounded.prompts[0] !== deliveryError) {
  throw new Error(`Watch failures were not capped at five with one queued delivery-error: attempts=${bounded.watches.length} messages=${bounded.prompts.length}`);
}
await bounded.plugin.event({ event: { type: "session.idle", properties: { sessionID: "next-session" } } });
const nextSessionDeadline = Date.now() + 500;
while (bounded.watches.length < 10 && Date.now() < nextSessionDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
if (bounded.watches.length !== 10 || bounded.prompts.length !== 2) throw new Error(`a new session did not reset the bounded Watch retry episode: attempts=${bounded.watches.length} messages=${bounded.prompts.length}`);
await bounded.plugin.dispose();

const promptBounded = await loadPlugin("prompt-bounded");
const promptDeadline = Date.now() + 500;
while (promptBounded.prompts.length < 6 && Date.now() < promptDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
await promptBounded.plugin.dispose();
if (promptBounded.prompts.length !== 6 || promptBounded.prompts.slice(0, 5).some((text) => !text.includes("batch-1")) || promptBounded.prompts[5] !== deliveryError || new Set(promptBounded.prompts.slice(0, 5)).size !== 1) {
  throw new Error(`Prompt failures were not capped at five with one queued delivery-error and a stable batch: messages=${promptBounded.prompts.length}`);
}

const successor = await loadPlugin("successor");
const successorDeadline = Date.now() + 500;
while (successor.prompts.length < 3 && Date.now() < successorDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
await successor.plugin.dispose();
if (successor.prompts.length !== 3 || successor.prompts[0] !== successor.prompts[1] || !successor.prompts[2].includes("batch-2")) {
  throw new Error(`failed batch was not retried before its successor: ${successor.prompts.map((text) => text.match(/delivery_id: batch-\d+/)?.[0])}`);
}
const stale = await loadPlugin("stale-session");
const staleWatchDeadline = Date.now() + 500;
while (stale.watches.length < 1 && Date.now() < staleWatchDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
await stale.plugin.event({ event: { type: "session.idle", properties: { sessionID: "replacement-session" } } });
const oldWatch = stale.children[0];
oldWatch.stdout.emit("data", Buffer.from("project: shop\nnotices[1]{id}:\n  99\ndelivery:\n  delivery_id: stale-batch\n"));
oldWatch.stdout.end();
oldWatch.emit("close", 0);
const replacementWatchDeadline = Date.now() + 100;
while (stale.watches.length < 2 && Date.now() < replacementWatchDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
await new Promise((resolve) => setTimeout(resolve, 20));
const staleWatchCount = stale.watches.length;
const disposingStalePlugin = stale.plugin.dispose();
stale.children[1]?.emit("close", 0);
await disposingStalePlugin;
if (staleWatchCount !== 2 || !stale.watches[1].includes("opencode:replacement-session") || stale.prompts.some((text) => text.includes("stale-batch"))) throw new Error(`stale Watch result crossed session generations: watches=${staleWatchCount} prompts=${stale.prompts}`);
process.stdout.write(JSON.stringify({ boundedAttempts: bounded.watches.length, promptAttempts: promptBounded.prompts.length, deliveryErrors: [bounded.prompts.length, promptBounded.prompts.length - 5], staleWatchCount, promptBatches: successor.prompts.map((text) => text.match(/delivery_id: batch-\d+/)?.[0]) }) + "\n");
