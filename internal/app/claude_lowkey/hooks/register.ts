// Posse Claude Lead lowkey mod. Presentation only: no prompt, tool or stored
// message changes. Technique adapted from firstmate-calm (MIT, see
// FIRSTMATE-LICENSE).
import type { EngineInterface, Register } from "claude-code";

const key = (text: string) => text.trim();

let enabled = true;
let notes = new Set<string>();
let replies = new Set<string>();

async function sync($: EngineInterface): Promise<void> {
  const active = (await $.store.get("lowkey")) !== false;
  if (active !== enabled) { enabled = active; $.ui.invalidate("ui.render"); }
}

export const register: Register = (on) => {
  on("session.start", async ($, e, next) => {
    await sync($);
    notes = new Set(); replies = new Set();
    const rows = await $.session.messages();
    for (let i = 0; i < rows.length; i++) {
      const row = rows[i]!;
      if (row.role !== "assistant" || !key(row.text)) continue;
      let tools = row.toolUses?.length > 0;
      for (let j = i + 1; !tools && j < rows.length && rows[j]!.role === "assistant"; j++) tools = rows[j]!.toolUses?.length > 0;
      (tools ? notes : replies).add(key(row.text));
    }
    for (const reply of replies) notes.delete(reply);
    await $.command.register({ name: "lowkey", description: "Hide tool rows and Notice chatter in the Lead pane: /lowkey [on|off|status]" });
    return next(e);
  });

  on("command.run", { command: "lowkey" }, async ($, e, next) => {
    const action = e.args.trim() || "status";
    if (!["on", "off", "status"].includes(action)) { $.ui.toast("Usage: /lowkey [on|off|status]"); return {}; }
    if (action !== "status") {
      enabled = action === "on";
      await $.store.set("lowkey", enabled);
      $.ui.invalidate("ui.render");
    }
    $.ui.toast(`Lowkey ${enabled ? "on" : "off"}`);
    return {};
  });

  on("turn.step", async function* ($, e, next) {
    const stream = next(e);
    const blocks = new Map<number, string>();
    for await (const chunk of stream) {
      if (chunk.kind === "text") blocks.set(chunk.index, (blocks.get(chunk.index) ?? "") + chunk.text);
      yield chunk;
    }
    const result = await stream.result;
    if (e.agentId === undefined) {
      const usesTools = result.stopReason === "tool_use" || (result.stopReason === "max_tokens" && result.toolUses.length > 0);
      for (const text of [...blocks.values(), result.answer]) {
        if (key(text ?? "")) (usesTools ? notes : replies).add(key(text));
      }
    }
    return result;
  });

  on("ui.render", { component: "ToolUse" }, async ($, e, next) => {
    await sync($);
    return enabled && !e.props.isExpanded ? $.ui.resolve(e).Box({ display: "none" }) : next(e);
  });
  on("ui.render", { component: "ToolResult" }, async ($, e, next) => {
    await sync($);
    return enabled && !e.props.isExpanded ? $.ui.resolve(e).Box({ display: "none" }) : next(e);
  });
  on("ui.render", { component: "ToolGroup" }, async ($, e, next) => {
    await sync($);
    return enabled && !e.props.isExpanded ? $.ui.resolve(e).Box({ display: "none" }) : next(e);
  });
  on("ui.render", { component: "ToolProgress" }, async ($, e, next) => {
    await sync($);
    return enabled ? $.ui.resolve(e).Box({ display: "none" }) : next(e);
  });

  on("ui.render", { component: "TurnDuration" }, async ($, e, next) => {
    await sync($);
    return enabled ? $.ui.resolve(e).Box({ display: "none" }) : next(e);
  });

  on("ui.render", { component: "AssistantMessage" }, async ($, e, next) => {
    await sync($);
    const text = key(e.props.text);
    return enabled && notes.has(text) && !replies.has(text) ? $.ui.resolve(e).Box({ display: "none" }) : next(e);
  });

  // The line the daemon types when no hook claimed the Notices (inbox.go).
  on("ui.render", { component: "UserMessage" }, async ($, e, next) => {
    await sync($);
    return enabled && /^\[posse\] \d+ items: run posse inbox$/.test(key(e.props.text)) ? $.ui.resolve(e).Box({ display: "none" }) : next(e);
  });

  on("ui.render", { component: "Spinner" }, async ($, e, next) => {
    await sync($);
    if (!enabled) return next(e);
    if (e.surface !== "terminal" && e.surface !== "desktop") return next(e); // no Client element elsewhere
    const { Client } = $.ui.resolve(e);
    return Client({ key: "indicator", module: "./indicator.ts" });
  });
};
