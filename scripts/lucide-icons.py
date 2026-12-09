#!/usr/bin/env python3
"""Regenerates the icon paths in runner/graphic/icons.js from Lucide's SVGs.

  npm pack lucide-static@<version>; tar xzf lucide-static-*.tgz
  scripts/lucide-icons.py package/icons

Keeps every icon the file has now (add a name to NAMES for a new one) and rewrites only the
lines between "// <generated>" and "// </generated>". Update the version in the file's header.
"""
import os, re, sys

NAMES = """
rocket upload download cloud-upload server database hard-drive cpu smartphone laptop monitor globe lock key-round
shield-check shield user users user-check bot brain sparkles wand-sparkles git-branch git-pull-request git-merge
git-commit-horizontal code terminal package box layers layout-dashboard file-text file-code folder settings wrench
hammer bug flask-conical test-tube circle-check circle-x triangle-alert clock timer calendar calendar-check hourglass
flag target trophy star heart zap gauge chart-column chart-line trending-up trending-down chart-pie dollar-sign
credit-card wallet shopping-cart store mail message-square bell megaphone send search eye lightbulb palette pen-tool
image camera video mic music map map-pin route workflow network plug link refresh-cw repeat play pause power log-in
log-out inbox list-checks clipboard-check scale gavel book-open graduation-cap building-2 handshake thumbs-up filter
sliders-horizontal puzzle shapes house cloud wifi activity award badge-check tag receipt truck phone headphones
languages leaf sun moon coffee package-check circle-dot arrow-right check x plus minus info circle-help sparkle split
merge git-compare file-check scan-search ticket key fingerprint qr-code app-window hand-coins percent clipboard-list
layout-list notebook-pen message-circle-question circle-play ban eraser chevron-down
""".split()

def main():
    src = sys.argv[1]
    target = os.path.join(os.path.dirname(__file__), "..", "runner", "graphic", "icons.js")
    rows = []
    for n in NAMES:
        svg = open(os.path.join(src, n + ".svg"), encoding="utf-8").read()
        body = re.search(r"<svg[^>]*>(.*)</svg>", svg, re.S).group(1)
        body = re.sub(r"\s+", " ", body).replace(" />", "/>").replace("> <", "><").strip()
        rows.append('  "%s": \'%s\'' % (n, body.replace("'", "\\'")))
    text = open(target, encoding="utf-8").read()
    text = re.sub(r"(// <generated>\n).*?(// </generated>)", lambda m: m.group(1) + ",\n".join(rows) + "\n" + m.group(2), text, flags=re.S)
    open(target, "w", encoding="utf-8").write(text)

if __name__ == "__main__":
    main()
