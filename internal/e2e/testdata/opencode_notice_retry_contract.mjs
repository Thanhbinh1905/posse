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
  const toasts = [];
  let plugin;
  let rejectFirst;
  const context = vm.createContext({
    spawn(_command, args) {
      const child = new EventEmitter();
      child.stdout = new PassThrough();
      child.kill = () => {};
      if (mode === "bounded") {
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
        if (mode === "prompt-bounded") return Promise.reject(new Error("prompt rejected"));
        if (prompts.length === 1) return new Promise((_resolve, reject) => { rejectFirst = reject; });
        return Promise.resolve({ data: {} }).then(async (result) => {
          await plugin.event({ event: { type: "session.idle", properties: { sessionID: "test-session" } } });
          return result;
        });
      },
    },
    tui: { showToast: (toast) => { toasts.push(toast); return Promise.resolve({ data: {} }); } },
  };
  plugin = await context.start({ client, directory: process.cwd() });
  await plugin.event({ event: { type: "session.idle", properties: { sessionID: "test-session" } } });
  return { plugin, watches, prompts, toasts };
}

const bounded = await loadPlugin("bounded");
const boundedDeadline = Date.now() + 500;
while (bounded.toasts.length === 0 && Date.now() < boundedDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
await new Promise((resolve) => setTimeout(resolve, 30));
if (bounded.watches.length !== 5 || bounded.toasts.length !== 1 || bounded.toasts[0]?.body?.variant !== "error" || !bounded.toasts[0]?.body?.title.includes("delivery paused")) {
  throw new Error(`Watch failures were not capped at five with one notification: attempts=${bounded.watches.length} notifications=${bounded.toasts.length}`);
}
await bounded.plugin.event({ event: { type: "session.idle", properties: { sessionID: "next-session" } } });
const nextSessionDeadline = Date.now() + 500;
while (bounded.watches.length < 10 && Date.now() < nextSessionDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
if (bounded.watches.length !== 10 || bounded.toasts.length !== 2) throw new Error(`a new session did not reset the bounded Watch retry episode: attempts=${bounded.watches.length} notifications=${bounded.toasts.length}`);
await bounded.plugin.dispose();

const promptBounded = await loadPlugin("prompt-bounded");
const promptDeadline = Date.now() + 500;
while (promptBounded.toasts.length === 0 && Date.now() < promptDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
await promptBounded.plugin.dispose();
if (promptBounded.prompts.length !== 5 || promptBounded.toasts.length !== 1 || promptBounded.toasts[0]?.body?.variant !== "error" || new Set(promptBounded.prompts).size !== 1) {
  throw new Error(`Prompt failures were not capped at five with one notification and a stable batch: attempts=${promptBounded.prompts.length} notifications=${promptBounded.toasts.length}`);
}

const successor = await loadPlugin("successor");
const successorDeadline = Date.now() + 500;
while (successor.prompts.length < 3 && Date.now() < successorDeadline) await new Promise((resolve) => setTimeout(resolve, 5));
await successor.plugin.dispose();
if (successor.prompts.length !== 3 || successor.prompts[0] !== successor.prompts[1] || !successor.prompts[2].includes("batch-2")) {
  throw new Error(`failed batch was not retried before its successor: ${successor.prompts.map((text) => text.match(/delivery_id: batch-\d+/)?.[0])}`);
}
process.stdout.write(JSON.stringify({ boundedAttempts: bounded.watches.length, promptAttempts: promptBounded.prompts.length, notifications: [bounded.toasts.length, promptBounded.toasts.length], promptBatches: successor.prompts.map((text) => text.match(/delivery_id: batch-\d+/)?.[0]) }) + "\n");
