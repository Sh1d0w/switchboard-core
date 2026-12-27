// turnEnd is a turn's stop reason: a cancel the runner didn't cause (cutShort) is the agent's plugin ending a reply with no text.
export function turnEnd(stopReason: string | undefined, cutShort: boolean): string {
  if (stopReason === "cancelled" && !cutShort) return "end_turn";
  return stopReason ?? "end_turn";
}
