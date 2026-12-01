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
  let sessionGeneration = 0;
  const idleSessions = new Set();
  let pending;
  let pendingSession;
  let successor;
  let successorSession;
  let watcher;
  let timer;
  let stopped = false;
  let sending = false;
  let prompting = false;
  let failures = 0;
  let blocked = false;
  let failureNotified = false;
  let backoff = 1_000;
  const children = new Map();

  const schedule = (delay) => {
    if (stopped || blocked) return;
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

  const notifyFailure = () => {
    if (failureNotified) return;
    failureNotified = true;
    const message = '[posse | Posse -> Lead project | delivery-error]\nbody: "Notice delivery paused after bounded retries. Run `posse` to inspect open Notices. Repair delivery, then use /posse-notices retry. Held receipts remain unresolved."';
    void client.session.prompt({
      path: { id: session }, query: { directory },
      body: { parts: [{ type: "text", text: message }] },
    }).catch((error) => console.error("Posse OpenCode Notice: could not notify delivery failure", error));
  };

  const retry = () => {
    if (stopped || blocked) return;
    failures++;
    if (failures >= 5) {
      blocked = true;
      clearTimeout(timer);
      notifyFailure();
      return;
    }
    schedule(backoff);
    backoff = Math.min(backoff * 2, maxBackoff);
  };

  const resetHealth = () => {
    failures = 0;
    blocked = false;
    failureNotified = false;
    backoff = 1_000;
  };

  const replaceSession = (id) => {
    if (!session || session === id) return;
    sessionGeneration++;
    resetHealth();
  };

  const hasNoticeBatch = (output) =>
    /^notices\[[1-9]\d*\](?:\{|:)/m.test(output) && /^delivery:/m.test(output);

  const watch = () => {
    if (stopped || blocked || watcher || !session) return;
    if (pending && pendingSession !== session) {
      if (!sending && !prompting && idleSessions.has(pendingSession)) flush();
      return;
    }
    if (pending && !sending && !prompting) {
      if (idleSessions.has(pendingSession)) flush();
      return;
    }
    if (successor) return;
    if (!prompting && (!idleSessions.has(session) || sending)) return;
    const generation = sessionGeneration;
    const watchingSession = session;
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
      const wasCurrent = watcher === current;
      if (wasCurrent) watcher = undefined;
      if (stopped) return;
      const stale = generation !== sessionGeneration || watchingSession !== session;
      if (hasNoticeBatch(output)) {
        if (pending) {
          successor = output;
          successorSession = watchingSession;
        } else {
          pending = output;
          pendingSession = watchingSession;
        }
        if (!stale || idleSessions.has(watchingSession)) flush();
        return;
      }
      if (code !== 0 && !stale) {
        retry();
        return;
      }
      schedule(backoff);
      backoff = Math.min(backoff * 2, maxBackoff);
    });
  };

  const flush = () => {
    if (!pending || !pendingSession || !idleSessions.has(pendingSession) || sending || stopped || blocked) return;
    const generation = sessionGeneration;
    const targetSession = pendingSession;
    const output = pending;
    sending = true;
    prompting = true;
    idleSessions.delete(targetSession);
    let delivered = false;
    void client.session.prompt({
      path: { id: targetSession }, query: { directory },
      body: { parts: [{ type: "text", text: output }] },
    }).then((response) => {
      if (response?.error) throw new Error(String(response.error));
      idleSessions.add(targetSession);
      if (pending === output && pendingSession === targetSession) {
        pending = successor;
        pendingSession = successorSession;
        successor = undefined;
        successorSession = undefined;
      }
      resetHealth();
      delivered = true;
    }).catch((error) => {
      if (stopped) return;
      console.error("Posse OpenCode Notice: session delivery failed", error);
      idleSessions.add(targetSession);
      retry();
    }).finally(() => {
      sending = false;
      prompting = false;
      if (!stopped && idleSessions.has(session) && delivered) {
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
        idleSessions.add(id);
        if (id !== session && (id === pendingSession || id === successorSession)) {
          flush();
          return;
        }
        replaceSession(id);
        session = id;
        flush();
        schedule(0);
      } else if (event.type === "session.status" && event.properties.status?.type === "busy") {
        idleSessions.delete(id);
        if (id !== session && (id === pendingSession || id === successorSession)) return;
        replaceSession(id);
        session = id;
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
      pendingSession = undefined;
      successor = undefined;
      successorSession = undefined;
      watcher = undefined;
    },
  };
};
