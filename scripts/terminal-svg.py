#!/usr/bin/env python3
"""Draw terminal text from stdin as an SVG, for the README.

  (echo '$ preamend --dir examples/shop --first stage';
   preamend --dir examples/shop --first stage) | scripts/terminal-svg.py > art/terminal.svg
"""
import html
import re
import sys

CW, LH, PAD, TOP = 8.43, 22, 24, 52
WARN = r"(\d+ of your settings? stops? working|\S+ → \S+ can break \(0\.x chart\))"


def paint(line, first):
    if line.startswith("$ "):
        return [("#7ee787", "$ "), ("#f0f6fc", line[2:])]
    if re.match(r"CHART\s", line):
        return [("#8b949e", line)]
    if re.match(r"(Up to date|Not checked|Read one)", line):
        return [("#8b949e", line)]
    return [("#ffa657" if i % 2 else "#e6edf3", s) for i, s in enumerate(re.split(WARN, line)) if s]


lines = sys.stdin.read().rstrip("\n").split("\n")
w = max(map(len, lines)) * CW + 2 * PAD
h = len(lines) * LH + TOP + PAD - 6
print(f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w:.0f} {h}" width="{w:.0f}" height="{h}" role="img" aria-label="preamend output in a terminal">')
print(f'<rect width="{w:.0f}" height="{h}" rx="10" fill="#0d1117" stroke="#30363d"/>')
for i, c in enumerate(("#ff5f57", "#febc2e", "#28c840")):
    print(f'<circle cx="{PAD + i * 20}" cy="22" r="6" fill="{c}"/>')
print('<g font-family="ui-monospace,SFMono-Regular,Menlo,Consolas,monospace" font-size="14" xml:space="preserve">')
for i, l in enumerate(lines):
    if not l:
        continue
    # textLength keeps the columns aligned whatever font the viewer has.
    col = 0
    for color, s in paint(l, i == 0):
        body = html.escape(s.replace(" ", " "))
        print(f'<text x="{PAD + col * CW:.1f}" y="{TOP + 14 + i * LH}" fill="{color}" textLength="{len(s) * CW:.1f}">{body}</text>')
        col += len(s)
print("</g>\n</svg>")
