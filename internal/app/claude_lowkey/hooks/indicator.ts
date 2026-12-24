// Surface module of the working indicator. The engine redraws a Spinner only
// when its own props change, so the indicator keeps its own frame clock.
import type { ClientSurface } from "claude-code";

const frames = ["░░▒▓", "░▒▓█", "▒▓█▓", "▓█▓▒", "█▓▒░", "▓▒░░", "▒░░░", "░░░▒"];

export default function Indicator(_props: unknown, surface: ClientSurface<number>) {
  let tick = surface.state;
  if (tick === undefined) {
    let next = 0;
    surface.every(80, () => surface.setState(++next));
    surface.setState((tick = 0));
  }
  const { Text } = surface.elements;
  return Text({ color: "suggestion", children: frames[tick % frames.length] });
}
