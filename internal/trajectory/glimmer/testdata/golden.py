"""Renders rows.jsonl with Muse Glimmer 1.5's own chat template into golden.json.

    pip install transformers jinja2
    python golden.py chat_template.jinja      (of meta-models/Muse-Glimmer-1.5-30B, at revision 4bc2b40)
"""
import json
import pathlib
import sys

from transformers.utils.chat_template_utils import render_jinja_template

here = pathlib.Path(__file__).parent
template = pathlib.Path(sys.argv[1]).read_text()
out = []
for line in (here / "rows.jsonl").read_text().splitlines():
    row = json.loads(line)
    messages = []
    for m in row["messages"]:
        x = {"role": m["role"], "content": m["content"]}
        if m.get("reasoning"):
            x["reasoning_content"] = m["reasoning"]
        if m.get("tool_calls"):
            x["tool_calls"] = [{"id": c["id"], "type": "function", "function": {"name": c["name"], "arguments": c["arguments"]}}
                               for c in m["tool_calls"]]
        if m.get("tool_call_id"):
            x["tool_call_id"] = m["tool_call_id"]
        messages.append(x)
    tools = [{"type": "function", "function": t} for t in row.get("tools", [])]
    texts, spans = render_jinja_template(
        conversations=[messages], tools=tools or None, chat_template=template, return_assistant_tokens_mask=True,
        bos_token="<|begin_of_text|>", current_date=row["provenance"]["day"], reasoning_effort=row["effort"])
    merged = []
    for a, b in spans[0]:
        if merged and merged[-1][1] == a:
            merged[-1][1] = b
        elif a < b:
            merged.append([a, b])
    out.append({"attempt_id": row["attempt_id"], "text": texts[0], "train_spans": merged})
(here / "golden.json").write_text(json.dumps(out, ensure_ascii=False, indent=1) + "\n")
