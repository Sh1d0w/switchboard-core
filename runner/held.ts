// Commands the runner holds while a turn runs, for its end: the user's /compact and /clear.

// holdAfterTurn keeps one of a kind: a clear drops a compaction waiting (it would summarise
// what is thrown away), and a compaction after a clear has nothing to summarise.
export function holdAfterTurn(held: { type: string }[], cmd: { type: string }) {
  if (cmd.type === "clear") {
    for (let i = held.length - 1; i >= 0; i--) if (held[i].type === "compact") held.splice(i, 1);
  } else if (cmd.type === "compact" && held.some((c) => c.type === "clear")) return;
  if (!held.some((c) => c.type === cmd.type)) held.push(cmd);
}
