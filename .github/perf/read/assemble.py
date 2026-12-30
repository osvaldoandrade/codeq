"""Writes RESULTS.md from its text and the tables of report.py.

    python3 -I assemble.py <text with {{table}} lines> <directory with the tables> <RESULTS.md> [<NAME>=<text>...]

@@NAME@@ in the text is replaced by the text given for it, or by what report.py counted
(facts.json).
"""
import json
import os
import re
import sys


def main(text, tables, out, *pairs):
    with open(text, encoding="utf-8") as f:
        body = f.read()
    with open(os.path.join(tables, "facts.json"), encoding="utf-8") as f:
        facts = {k: str(v) for k, v in json.load(f).items()}
    facts.update(pair.split("=", 1) for pair in pairs)
    for name, value in facts.items():
        body = body.replace("@@" + name + "@@", value)

    def table(m):
        with open(os.path.join(tables, m.group(1) + ".md"), encoding="utf-8") as f:
            return f.read().rstrip("\n")

    body = re.sub(r"^\{\{([a-z0-9-]+)\}\}$", table, body, flags=re.M)
    left = sorted(set(re.findall(r"@@[A-Z]+@@|\{\{[a-z0-9-]+\}\}", body)))
    if left:
        raise SystemExit("left in the text: " + ", ".join(left))
    with open(out, "w", encoding="utf-8") as f:
        f.write(body)


if __name__ == "__main__":
    main(*sys.argv[1:])
