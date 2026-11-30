// Generated per Lead start. Loaded only into that OpenCode process through
// OPENCODE_CONFIG_CONTENT; no plugin is installed in the user's config.
import { spawn } from "node:child_process";
import { readFile } from "node:fs/promises";

const posse = "posse"; // POSSE_EXECUTABLE
const leadFile = "lead.md"; // POSSE_LEAD_FILE
const maxBackoff = 60_000;

export const PosseLead = async ({ client, directory }) => {
  const instructions = await readFile(leadFile, "utf8");
  let session;
  let idle = false;
  let pending;
  let watcher;
  let timer;
  let stopped = false;
  let sending = false;
  let prompting = false;
  let backoff = 1_000;
  const children = new Map();

  const schedule = (delay) => {
    if (stopped) return;
    clearTimeout(timer);
    timer = setTimeout(watch, delay);
    timer.unref?.();
  };

  const spawnOwned = (args, options) => {
    const current = spawn(posse, args, options);
    let retire;
    const closed = new Promise((resolve) => {
      let retired = false;
      retire = () => {
        if (retired) return;
        retired = true;
        children.delete(current);
        resolve();
      };
    });
    children.set(current, { closed, retire });
    current.once("error", retire);
    current.once("close", retire);
    return current;
  };

  const retry = () => {
    schedule(backoff);
    backoff = Math.min(backoff * 2, maxBackoff);
  };

  const hasNoticeBatch = (output) =>
    /^notices\[[1-9]\d*\](?:\{|:)/m.test(output) && /^delivery:/m.test(output);

  const watch = () => {
    if (stopped || watcher || !session) return;
    if (pending) {
      if (idle && !sending) flush();
      return;
    }
    if (!prompting && (!idle || sending)) return;
    let current;
    try {
      current = spawnOwned(["watch", "--quiet-routine", "--handoff", "--destination", `opencode:${session}`], {
        stdio: ["ignore", "pipe", "ignore"],
      });
    } catch (error) {
      console.error("Posse OpenCode Notice: could not start watch", error);
      retry();
      return;
    }
    watcher = current;
    let output = "";
    current.stdout.on("data", (chunk) => { output += chunk; });
    current.on("error", () => {});
    current.on("close", (code) => {
      if (watcher === current) watcher = undefined;
      if (stopped) return;
      if (code !== 0 || !hasNoticeBatch(output)) {
        retry();
        return;
      }
      pending = output;
      flush();
    });
  };

  const flush = () => {
    if (!pending || !session || !idle || sending || stopped) return;
    const output = pending;
    pending = undefined;
    sending = true;
    prompting = true;
    idle = false;
    void client.session.prompt({
      path: { id: session }, query: { directory },
      body: { parts: [{ type: "text", text: output }] },
    }).then((response) => {
      if (response?.error) throw new Error(String(response.error));
      backoff = 1_000;
    }).catch((error) => {
      if (stopped) return;
      console.error("Posse OpenCode Notice: session delivery failed", error);
      pending = output;
      idle = true;
      retry();
    }).finally(() => {
      sending = false;
      prompting = false;
      if (!stopped && idle && !pending) {
        flush();
        schedule(0);
      }
    });
    schedule(0);
  };

  schedule(0);
  return {
    "experimental.chat.system.transform": async (_input, output) => {
      // Append to OpenCode's system stack; do not replace its provider prompt.
      output.system.push(instructions);
    },
    event: async ({ event }) => {
      if (stopped) return;
      const id = event.properties?.sessionID;
      if (!id) return;
      if (event.type === "session.idle") {
        session = id;
        idle = true;
        flush();
        schedule(0);
      } else if (event.type === "session.status" && event.properties.status?.type === "busy") {
        session = id;
        idle = false;
        schedule(0);
      }
    },
    dispose: async () => {
      stopped = true;
      clearTimeout(timer);
      const owned = [...children.entries()];
      for (const [child] of owned) child.kill();
      await Promise.all(owned.map(([, state]) => state.closed));
      pending = undefined;
      watcher = undefined;
    },
  };
};
