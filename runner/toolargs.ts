// Some models close a parameter with the wrong tag (title with </title>): their endpoint then
// reads on, and the parameters after it arrive inside its value. unswallow puts an artifact
// call's back where they can be read one way only, and refuses the call otherwise.

const FIELDS: Record<string, string[]> = {
  artifact_create: ["title", "kind", "file", "content"],
  artifact_update: ["id", "base_version", "title", "file", "content"],
};

const given = (v: unknown) => v !== undefined && v !== null && !(typeof v === "string" && !v.trim());

// endTag drops the closing tags a value ends with: its own (the wrong one too), and the call's after it.
function endTag(value: string, field: string): string {
  const own = new RegExp(`^</(?:[\\w-]+:)?(?:${field}|parameter)\\s*>$`);
  for (let v = value; ; ) {
    const end = v.trimEnd(), at = end.lastIndexOf("</");
    if (at < 0) return v;
    const tag = end.slice(at);
    if (own.test(tag)) return v.slice(0, at);
    if (!/^<\/(?:[\w-]+:)?(?:invoke|function_calls|tool_call)\s*>$/.test(tag)) return v;
    v = v.slice(0, at);
  }
}

// unswallow changes args in place. note: what to tell the agent; error: why the call is refused.
export function unswallow(tool: string, args: Record<string, unknown>): { note?: string; error?: string } {
  const fields = FIELDS[tool];
  if (!fields) return {};
  // (the wrong closing tag right before is the sign: a title may mention a parameter)
  const next = (v: string, field: string) =>
    new RegExp(`</(?:[\\w-]+:)?(?:${field}|parameter)\\s*>\\s*<(?:[\\w-]+:)?parameter(?:\\s+name\\s*=\\s*|\\s*=\\s*)["']?(${fields.join("|")})["']?(?:\\s[^<>]*)?>`).exec(v);
  const advice = "Nothing was saved. Send the call again with each parameter on its own, closed by its own parameter tag (not by a tag with the parameter's name).";
  const moved: string[] = [];
  let from = "";
  for (const field of fields) {
    // (content is the agent's text: markup in it stays)
    if (field === "content" || typeof args[field] !== "string") continue;
    let name = field, rest = args[field] as string;
    for (let m = next(rest, name); m; m = next(rest, name)) {
      if (name === "content") return { error: `this call is malformed: there is a ${m[1]} parameter inside content, itself inside ${field}. ${advice}` };
      from ||= field;
      args[name] = rest.slice(0, m.index).trim();
      name = m[1];
      if (given(args[name])) return { error: `this call is malformed: it gives ${name} twice, once inside ${field}. ${advice}` };
      rest = rest.slice(m.index + m[0].length);
      moved.push(name);
    }
    if (name !== field) args[name] = name === "content" ? endTag(rest, name) : endTag(rest, name).trim();
  }
  if (!moved.length) return {};
  if (given(args.file) && given(args.content)) return { error: `this call is malformed (${moved.join(", ")} arrived inside ${from}) and gives both file and content. ${advice}` };
  if (tool === "artifact_create" && !given(args.kind)) return { error: `this call is malformed (${moved.join(", ")} arrived inside ${from}) and has no kind. ${advice}` };
  if (typeof args.base_version === "string" && /^\d{1,9}$/.test(args.base_version)) args.base_version = Number(args.base_version);
  return { note: ` Your call was malformed: ${moved.join(", ")} arrived inside ${from} and was put back. Close each parameter with its own parameter tag, not with a tag of its name.` };
}
