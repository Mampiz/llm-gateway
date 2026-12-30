#!/usr/bin/env python3
"""Draws architecture-light.svg and architecture-dark.svg.

One drawing and two palettes, because GitHub shows the README in both themes.
The logos are from Simple Icons (CC0).
"""
import re
from pathlib import Path

HERE = Path(__file__).parent
THEMES = {
    "light": dict(bg="#ffffff", ink="#1f2328", soft="#59636e", card="#ffffff", line="#d1d9e0", zone="#f6f8fa",
                  ok="#1a7f37", no="#cf222e", accent="#7b42bc", warm="#bc4c00", k8s="#326ce5", k8szone="#eef4ff"),
    "dark": dict(bg="#0d1117", ink="#f0f6fc", soft="#9198a1", card="#151b23", line="#3d444d", zone="#10151c",
                 ok="#4ac26b", no="#ff7b72", accent="#b48aef", warm="#f0a35e", k8s="#79a7ff", k8szone="#111a2b"),
}
FONT = "-apple-system,BlinkMacSystemFont,'Segoe UI','Noto Sans',Helvetica,Arial,sans-serif"


def draw(c):
    out = []

    def text(x, y, words, size=13, color="ink", weight=400, anchor="start"):
        out.append(f'<text x="{x}" y="{y}" font-size="{size}" font-weight="{weight}" fill="{c[color]}" '
                   f'text-anchor="{anchor}">{words}</text>')

    def rect(x, y, w, h, fill="card", stroke="line", dash="", radius=10, width=1.2):
        dashes = f' stroke-dasharray="{dash}"' if dash else ""
        out.append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="{radius}" fill="{c[fill]}" '
                   f'stroke="{c[stroke]}" stroke-width="{width}"{dashes}/>')

    def icon(name, x, y, size, color):
        path = re.search(r'<path d="([^"]+)"', (HERE / "icons" / f"{name}.svg").read_text()).group(1)
        out.append(f'<path transform="translate({x} {y}) scale({size / 24})" fill="{c[color]}" d="{path}"/>')

    def card(x, y, w, h, title, detail, logo=None, color="ink"):
        rect(x, y, w, h)
        left = x + 14
        if logo:
            icon(logo, x + 14, y + h / 2 - 11, 22, color)
            left = x + 48
        lines = detail if isinstance(detail, list) else [detail]
        top = y + h / 2 - 8 * len(lines) + 4
        text(left, top, title, 14, weight=600)
        for i, line in enumerate(lines):
            text(left, top + 18 + 16 * i, line, 12, "soft")

    def arrow(points, color, label=None, at=None, anchor="middle", dash=""):
        path = "M" + " L".join(f"{x} {y}" for x, y in points)
        dashes = f' stroke-dasharray="{dash}"' if dash else ""
        out.append(f'<path d="{path}" fill="none" stroke="{c[color]}" stroke-width="2"{dashes} '
                   f'marker-end="url(#{color})"/>')
        if label:
            text(*at, label, 12, color, 600, anchor)

    # Clients
    text(24, 100, "YOUR APPLICATIONS", 11, "soft", 700)
    for i, (title, detail) in enumerate([("A web backend", "OpenAI SDK, any language"), ("A batch job", "its own key and limit"),
                                         ("A notebook", "only the address changes")]):
        card(24, 112 + i * 76, 210, 60, title, detail)
    arrow([(234, 218), (312, 218)], "accent", "one format", (274, 206))

    # The gateway
    rect(320, 24, 500, 392, "k8szone", "k8s", "", 12, 1.6)
    text(344, 56, "llm-gateway", 16, "k8s", 700)
    steps = [("1", "Key", "who is asking. Vendor keys stay here"), ("2", "Rate limit", "so many requests per second for each caller"),
             ("3", "Cache", "optional: the same question is paid for once"), ("4", "Route", "the model name chooses the vendor"),
             ("5", "Retry and fail over", "a broken vendor is taken out for a while")]
    for i, (n, title, detail) in enumerate(steps):
        y = 76 + i * 66
        rect(344, y, 452, 52)
        text(368, y + 32, n, 15, "k8s", 700, "middle")
        text(394, y + 23, title, 14, weight=600)
        text(394, y + 40, detail, 12, "soft")

    # Vendors
    text(940, 40, "MODELS", 11, "soft", 700)
    vendors = [("OpenAI", "gpt-, o1-, o3-, o4-", "ok", ""), ("Anthropic", "claude-, translated both ways", "ok", ""),
               ("Your own models", "anything that speaks OpenAI", "ok", "")]
    for i, (title, detail, color, dash) in enumerate(vendors):
        y = 52 + i * 84
        card(940, y, 236, 64, title, detail)
        arrow([(796, 300), (880, 300), (880, y + 32), (932, y + 32)], color, dash=dash)
    card(940, 340, 236, 64, "Prometheus", "tokens, latency, errors", "prometheus", "warm")
    arrow([(820, 372), (932, 372)], "warm", dash="5 4")

    markers = "".join(
        f'<marker id="{k}" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto">'
        f'<path d="M0 0L10 5L0 10z" fill="{c[k]}"/></marker>' for k in ("accent", "ok", "warm"))
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1200 440" font-family="{FONT}">'
            f'<defs>{markers}</defs><rect width="1200" height="440" fill="{c["bg"]}"/>' + "".join(out) + "</svg>\n")


for theme, colors in THEMES.items():
    (HERE / f"architecture-{theme}.svg").write_text(draw(colors))
