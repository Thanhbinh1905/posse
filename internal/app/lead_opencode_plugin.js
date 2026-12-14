// Generated per Lead start. Loaded only into that OpenCode process through
// OPENCODE_CONFIG_CONTENT; no plugin is installed in the user's config.
// Once the session is idle it runs `posse inbox --wait` and sends the batch of
// Notices it prints as the next prompt.
import { spawn } from "node:child_process";
import { readFile } from "node:fs/promises";

const posse = "posse"; // POSSE_EXECUTABLE
const leadFile = "lead.md"; // POSSE_LEAD_FILE

export const PosseLead = async ({ client, directory }) => {
  const instructions = await readFile(leadFile, "utf8");
  let child;
  let stopped = false;
  const wait = (session) => {
    if (stopped || child) return;
    let output = "";
    child = spawn(posse, ["inbox", "--wait"], { stdio: ["ignore", "pipe", "ignore"] });
    child.stdout.on("data", (chunk) => { output += chunk; });
    child.on("error", () => {});
    child.on("close", (code) => {
      child = undefined;
      if (stopped) return;
      if (code === 0 && /^notices\[[1-9]/m.test(output)) {
        void client.session.prompt({ path: { id: session }, query: { directory }, body: { parts: [{ type: "text", text: output }] } })
          .catch((error) => console.error("Posse OpenCode Notice: session delivery failed", error));
      } else {
        setTimeout(() => wait(session), 5_000).unref?.();
      }
    });
  };
  return {
    "experimental.chat.system.transform": async (_input, output) => {
      // Append to OpenCode's system stack; do not replace its provider prompt.
      output.system.push(instructions);
    },
    event: async ({ event }) => {
      const id = event.properties?.sessionID;
      if (event.type === "session.idle" && id) wait(id);
    },
    dispose: async () => {
      stopped = true;
      child?.kill();
    },
  };
};
