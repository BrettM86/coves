"""Build the Coves production architecture diagram.

One layout spec, two outputs: an editable draw.io file and an SVG.
Run: python3 build.py <outdir>   (then render the SVG to PNG)
"""
import sys, html
from xml.sax.saxutils import escape

args = [a for a in sys.argv[1:] if not a.startswith("--")]
OUT = args[0] if args else "."
# --public drops the dev/ops machines and backup gaps, for the open-source repo.
PUBLIC = "--public" in sys.argv
W, H = 1910, 1450

STYLE = {
    "host":   dict(fill="#e1e3e8", stroke="#9ea3ab"),
    "panel":  dict(fill="#eef0f3", stroke="#9ea3ab", dash=True),
    "core":   dict(fill="#ff8f8f", stroke="#b65b5b"),
    "tp":     dict(fill="#f8992e", stroke="#b5690f"),
    "db":     dict(fill="#4fc15a", stroke="#2f8a39"),
    "white":  dict(fill="#ffffff", stroke="#7a7f87"),
    "bot":    dict(fill="#ffe23f", stroke="#b39e12"),
    "ops":    dict(fill="#b3b1ff", stroke="#6b68c9"),
    "cloud":  dict(fill="#ffffff", stroke="#7a7f87", cloud=True),
    "cf":     dict(fill="#f9a54f", stroke="#c06a14", cloud=True),
    "cfreg":  dict(fill="#fdf0e2", stroke="#f38020"),
    "title":  dict(fill="none", stroke="none"),
}

N = {}  # id -> node
ORDER = []
def node(i, x, y, w, h, label, kind, fs=14, top=False):
    N[i] = dict(x=x, y=y, w=w, h=h, label=label, kind=kind, fs=fs, top=top)
    ORDER.append(i)

# ---- title / legend ----
node("title", 20, 20, 220, 150, "Coves\nproduction architecture\nas of 6 Dec 2026", "title", fs=20)

# ---- Cloudflare ----
node("cfreg", 250, 20, 1180, 160, "Cloudflare", "cfreg", fs=15, top=True)
node("cf_dns", 262, 42, 245, 130, "DNS\ncoves.social · coves.me · tdpl.io\n(all DNS-only except img)", "cf")
node("cf_cdn", 517, 42, 255, 130, "CDN + CSAM Scanning\nimg.coves.social\n(the only proxied host)", "cf")
node("cf_turn", 782, 42, 205, 130, "Turnstile\nsign-up bot check", "cf")
node("cf_ai", 997, 42, 205, 130, "Workers AI\nClef classifier", "cf")
node("cf_purge", 1212, 42, 205, 130, "Cache purge API\nimage removals", "cf")

# ---- clients ----
node("clients", 20, 545, 210, 125, "Web browsers\nCoves mobile app\n(iOS + Android)\nother atproto clients", "white", fs=14)
node("fedi", 12, 860, 225, 125, "Fediverse\nLemmy · PieFed\ninstances", "cloud")

# ---- prod host ----
node("host", 280, 210, 1150, 975, "", "host")
node("hostlabel", 1065, 220, 355, 72, "prod server · OVH dedicated\nEpyc 16c/32t · 256 GB RAM · NVMe RAID\nDocker Compose · journald logs", "title", fs=16)
node("caddy", 305, 500, 155, 200, "Caddy\nTLS · rate limits\n\ncoves.social\nimg.coves.social\npds.coves.me\ntdpl.io", "white")

node("coves", 500, 245, 545, 530, "coves stack", "panel", fs=13, top=True)
node("frontend", 530, 290, 220, 70, "frontend\nSvelteKit SSR (Node)", "core")
node("pds", 790, 290, 220, 70, "PDS (pds.coves.me)\nuser + community repos", "core")
node("pdsdata", 790, 360, 220, 34, "SQLite repos · signing keys", "db", fs=12)
node("appview", 530, 460, 220, 80, "AppView (Go)\nXRPC API · OAuth · feeds", "core")
node("av_img", 530, 540, 220, 26, "image proxy + 10 GB disk cache", "white", fs=12)
node("av_lab", 530, 566, 220, 26, "labeler (subscribeLabels)", "white", fs=12)
node("av_cls", 530, 592, 220, 26, "classifier + moderation jobs", "white", fs=12)
node("covespg", 530, 680, 220, 70, "Postgres 15\nAppView index", "db")

node("tpstack", 500, 805, 545, 355, "tidepool stack", "panel", fs=13, top=True)
node("tidepool", 530, 845, 220, 95, "Tidepool bridge (Go)\nActivityPub ⇄ atproto\nbridge PDS tdpl.io · handle DNS", "tp")
node("tppg", 530, 1060, 180, 60, "Postgres 16\nbridge state", "db")
node("relay", 790, 845, 220, 60, "relay (indigo)\ncrawls our two PDS hosts", "tp")
node("jetstream", 790, 950, 220, 55, "Jetstream", "tp")

node("agg", 1075, 545, 330, 180, "aggregators (cron containers)", "panel", fs=13, top=True)
node("kagi", 1095, 580, 290, 38, "kagi-news", "bot")
node("bskyt", 1095, 623, 290, 38, "bluesky-topics", "bot")
node("reddit", 1095, 666, 290, 38, "reddit-highlights (kept, idle)", "bot", fs=13)

node("backups", 1075, 760, 330, 125,
     "nightly backups (systemd timers)\nTidepool pg_dump 02:17 · Coves pg_dump 02:47\nPDS SQLite + keys 03:07\n→ /opt/*/backups on the same disk\n(no off-host copy yet)", "white", fs=14)

# ---- external, right ----
node("comail", 1470, 212, 200, 95, "Comail SMTP\nsign-up codes · resets", "cloud")
node("telegram", 1690, 212, 200, 95, "Telegram\noperator alerts", "cloud")
node("bsky", 1465, 370, 320, 150, "Bluesky network\nbsky.network relays + Jetstream\nmicrocosm relay + Jetstream\n(fire.hose.cam)", "cloud")
node("aggext", 1465, 575, 300, 110, "Kagi News · Anthropic API\npublic.api.bsky.app", "cloud")
node("plc", 1465, 965, 260, 120, "PLC directory\nplc.directory\nDID writes: shared budget\n(PDS + Tidepool, 5/min)", "cloud")
node("ovh", 1465, 1085, 260, 110, "OVH Object Storage (S3)\nPDS blobs · Tidepool blobs", "cloud")

# ---- ops row ----
node("legend", 20, 1220, 245, 215, "", "title")
node("cachyos", 290, 1220, 545, 215, "cachyos  ·  home PC (dev + ops)", "host", fs=15, top=True)
for k, (t) in enumerate([
        "dev stack: Caddy :8080 · AppView :8081 · Vite · PDS · PLC",
        "make ci merge gate · Tidepool e2e",
        "coves-scout (daily, 9 AM PT)",
        "daily growth dashboard pipeline",
        "Claude Code Remote Control sessions"]):
    node(f"cy{k}", 305, 1252 + k * 35, 515, 30, t, "ops", fs=13)
node("macbook", 870, 1220, 300, 215, "MacBook", "host", fs=15, top=True)
for k, t in enumerate([
        "Flutter builds · tool/release",
        "Android emulator checks",
        "takedown script (remove_content.py)"]):
    node(f"mb{k}", 885, 1252 + k * 35, 270, 30, t, "ops", fs=13)
node("stores", 1200, 1250, 235, 120, "App Store\nGoogle Play", "cloud")
node("git", 1470, 1220, 300, 215, "source", "host", fs=15, top=True)
for k, t in enumerate([
        "Tangled knot (primary git)",
        "GitHub mirror",
        "GitHub Actions (frontend CI)"]):
    node(f"g{k}", 1485, 1252 + k * 35, 270, 30, t, "white", fs=13)

# ---- edges ----
E = []
def edge(src, dst, pts, kind="normal", both=False, label=None, lpos=None, dashed=False):
    E.append(dict(src=src, dst=dst, pts=pts, kind=kind, both=both, label=label, lpos=lpos, dashed=dashed))

# user traffic
edge("clients", "caddy", [(230, 600), (305, 600)], "thick", label="HTTPS", lpos=(267, 588))
edge("clients", "cf_cdn", [(125, 545), (125, 192), (560, 192), (560, 166)], label="images", lpos=(170, 192))
edge("cf_cdn", "caddy", [(720, 166), (720, 230), (340, 230), (340, 500)], label="img.coves.social", lpos=(600, 230))
edge("caddy", "cf_dns", [(320, 500), (320, 166)], dashed=True, label="ACME DNS-01", lpos=(370, 300))
edge("caddy", "frontend", [(460, 515), (485, 515), (485, 325), (530, 325)], "thick")
edge("caddy", "appview", [(460, 560), (530, 560)], "thick")
edge("caddy", "pds", [(450, 500), (450, 270), (900, 270), (900, 290)], label="pds.coves.me", lpos=(640, 270))
edge("caddy", "tidepool", [(420, 700), (420, 865), (530, 865)], label="/ap · tdpl.io", lpos=(470, 852))
edge("frontend", "appview", [(640, 360), (640, 460)], "thick", label="SSR + /api/proxy", lpos=(640, 410))
edge("appview", "covespg", [(640, 618), (640, 680)], "thick", both=True)
edge("appview", "pds", [(720, 460), (720, 440), (850, 440), (850, 394)], label="repo writes (OAuth)", lpos=(790, 425))
edge("av_lab", "tidepool", [(530, 579), (515, 579), (515, 895), (530, 895)], label="labels", lpos=(488, 740))
# firehose / ingest
edge("pds", "bsky", [(1010, 340), (1045, 340), (1045, 430), (1480, 430)], label="firehose (crawled)", lpos=(1260, 430))
edge("pds", "relay", [(1010, 340), (1045, 340), (1045, 875), (1010, 875)])
edge("tidepool", "relay", [(750, 875), (790, 875)])
edge("relay", "jetstream", [(900, 905), (900, 950)])
edge("jetstream", "appview", [(790, 977), (770, 977), (770, 612), (750, 612)], label="\"self\" feed", lpos=(770, 790))
edge("bsky", "appview", [(1480, 455), (760, 455), (760, 485), (750, 485)], label="\"bsky\" + \"fire\" Jetstream feeds", lpos=(1260, 455))
edge("tidepool", "tppg", [(640, 940), (640, 1060)], "thick", both=True)
edge("tidepool", "fedi", [(530, 925), (235, 925)], both=True, label="ActivityPub fetch + delivery", lpos=(380, 925))
edge("fedi", "caddy", [(125, 862), (125, 780), (350, 780), (350, 700)], label="inbox · webfinger", lpos=(240, 780))
edge("tidepool", "plc", [(720, 940), (720, 1025), (1475, 1025)], label="DID writes", lpos=(1260, 1025))
edge("tidepool", "ovh", [(740, 940), (740, 1135), (1475, 1135)], label="blobs", lpos=(900, 1135))
edge("pds", "ovh", [(1010, 385), (1060, 385), (1060, 1135), (1475, 1135)])
# aggregators
edge("agg", "appview", [(1075, 585), (750, 585)], label="posts via XRPC", lpos=(930, 585))
edge("agg", "aggext", [(1405, 630), (1475, 630)])
# AppView outbound bus
edge("av_cls", "telegram", [(750, 510), (780, 510), (780, 200), (1790, 200), (1790, 222)],
     label="AppView outbound", lpos=(1000, 200))
for x, dst in [(885, "cf_turn"), (1100, "cf_ai"), (1315, "cf_purge")]:
    edge(None, dst, [(x, 200), (x, 168)])
edge(None, "comail", [(1570, 200), (1570, 222)])
edge("pds", "comail", [(1010, 315), (1450, 315), (1450, 260), (1480, 260)], label="PDS email", lpos=(1250, 315))
# ops
edge("cachyos", "host", [(560, 1220), (560, 1185)], dashed=True, label="deploys (SSH + compose)", lpos=(660, 1202))
edge("macbook", "host", [(1020, 1220), (1020, 1185)], dashed=True, label="takedowns (XRPC)", lpos=(1100, 1202))
edge("macbook", "stores", [(1170, 1310), (1212, 1310)], dashed=True)

if PUBLIC:
    OPS = ("cachyos", "macbook", "git", "stores")
    drop = {i for i in N if i.startswith(OPS) or i[:2] in ("cy", "mb") or (i[0] == "g" and i[1:].isdigit())}
    for i in drop:
        del N[i]
    ORDER[:] = [i for i in ORDER if i not in drop]
    E[:] = [e for e in E if e["src"] not in drop and e["dst"] not in drop and e["dst"] != "host"]
    N["backups"]["label"] = "nightly backups (systemd timers)\nCoves + Tidepool pg_dump\nPDS SQLite + signing keys"
    N["legend"]["x"] = 290

LEGEND = [
    ("core", "Coves services"), ("tp", "Tidepool (fediverse bridge)"), ("db", "databases / storage"),
    ("bot", "scheduled bots"), ("ops", "dev + ops tooling"), ("white", "proxy / support"),
]
if PUBLIC:
    LEGEND = [l for l in LEGEND if l[0] != "ops"]

# ================= SVG =================
def cloud_path(x, y, w, h):
    p = lambda fx, fy: f"{x + fx * w:.1f},{y + fy * h:.1f}"
    return ("M" + p(.25, .25) + " C" + p(.05, .25) + " " + p(0, .5) + " " + p(.16, .55) +
            " C" + p(0, .66) + " " + p(.18, .9) + " " + p(.31, .8) +
            " C" + p(.4, 1) + " " + p(.7, 1) + " " + p(.8, .8) +
            " C" + p(1, .8) + " " + p(1, .6) + " " + p(.875, .5) +
            " C" + p(1, .3) + " " + p(.8, .1) + " " + p(.625, .2) +
            " C" + p(.5, .05) + " " + p(.3, .05) + " " + p(.25, .25) + " Z")

FONT = "Helvetica Neue, Helvetica, Arial, sans-serif"
def svg_text(cx, cy, lines, fs, anchor="middle", bold_first=False, color="#1f2329"):
    out = []
    sizes = []
    for k, ln in enumerate(lines):
        sizes.append(fs if (k == 0 or len(lines) == 1) else max(11, fs - 2))
    lh = [s * 1.25 for s in sizes]
    total = sum(lh)
    yy = cy - total / 2
    for ln, s, l in zip(lines, sizes, lh):
        yy += l
        w = "600" if (bold_first and ln is lines[0]) else "400"
        out.append(f'<text x="{cx}" y="{yy - l * 0.28:.1f}" font-size="{s}" font-weight="{w}" '
                   f'text-anchor="{anchor}" fill="{color}" font-family="{FONT}">{escape(ln)}</text>')
    return "\n".join(out)

def render_svg():
    s = [f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{H}" viewBox="0 0 {W} {H}">',
         '<defs><marker id="a" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">'
         '<path d="M0,0 L10,5 L0,10 z" fill="#353b45"/></marker></defs>',
         f'<rect width="{W}" height="{H}" fill="#ffffff"/>']
    for i in ORDER:
        n = N[i]; st = STYLE[n["kind"]]
        x, y, w, h = n["x"], n["y"], n["w"], n["h"]
        if st.get("cloud"):
            s.append(f'<path d="{cloud_path(x, y, w, h)}" fill="{st["fill"]}" stroke="{st["stroke"]}" stroke-width="1.3"/>')
        elif n["kind"] != "title":
            dash = ' stroke-dasharray="5 4"' if st.get("dash") else ""
            s.append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="5" fill="{st["fill"]}" stroke="{st["stroke"]}" stroke-width="1.2"{dash}/>')
        lines = n["label"].split("\n") if n["label"] else []
        if not lines:
            continue
        if n["top"] and n["kind"] == "panel":
            s.append(svg_text(x + 12, y + 14, lines, n["fs"], anchor="start"))
        elif n["top"]:
            s.append(svg_text(x + w / 2, y + 14, lines, n["fs"]))
        elif n["kind"] == "title":
            s.append(svg_text(x + 10, y + h / 2, lines, n["fs"], anchor="start", bold_first=True))
        else:
            cy = y + h / 2 + (h * 0.04 if st.get("cloud") else 0)
            s.append(svg_text(x + w / 2, cy, lines, n["fs"]))
    # legend
    lx, ly = N["legend"]["x"], N["legend"]["y"]
    s.append(svg_text(lx + 5, ly + 10, ["Legend"], 15, anchor="start", bold_first=True))
    for k, (kind, t) in enumerate(LEGEND):
        st = STYLE[kind]; yy = ly + 28 + k * 24
        s.append(f'<rect x="{lx + 5}" y="{yy}" width="26" height="16" rx="3" fill="{st["fill"]}" stroke="{st["stroke"]}"/>')
        s.append(f'<text x="{lx + 40}" y="{yy + 13}" font-size="13" fill="#1f2329" font-family="{FONT}">{escape(t)}</text>')
    yy = ly + 28 + len(LEGEND) * 24 + 8
    s.append(f'<line x1="{lx+5}" y1="{yy}" x2="{lx+31}" y2="{yy}" stroke="#2b313b" stroke-width="3.2"/>')
    s.append(f'<text x="{lx + 40}" y="{yy + 4}" font-size="13" fill="#1f2329" font-family="{FONT}">main request path</text>')
    yy += 22
    s.append(f'<line x1="{lx+5}" y1="{yy}" x2="{lx+31}" y2="{yy}" stroke="#353b45" stroke-width="1.4" stroke-dasharray="6 4"/>')
    s.append(f'<text x="{lx + 40}" y="{yy + 4}" font-size="13" fill="#1f2329" font-family="{FONT}">ops / admin</text>')
    # edges
    for e in E:
        pts = " ".join(f"{x},{y}" for x, y in e["pts"])
        sw = 3.2 if e["kind"] == "thick" else 1.4
        dash = ' stroke-dasharray="6 4"' if e["dashed"] else ""
        ms = ' marker-start="url(#a)"' if e["both"] else ""
        s.append(f'<polyline points="{pts}" fill="none" stroke="#353b45" stroke-width="{sw}" stroke-linejoin="round"{dash}{ms} marker-end="url(#a)"/>')
    for e in E:
        if e["label"]:
            x, y = e["lpos"]; t = e["label"]; tw = len(t) * 6.3 + 10
            s.append(f'<rect x="{x - tw / 2:.1f}" y="{y - 9}" width="{tw:.1f}" height="18" rx="3" fill="#ffffff" fill-opacity="0.92"/>')
            s.append(f'<text x="{x}" y="{y + 4}" font-size="11.5" text-anchor="middle" fill="#30353d" font-family="{FONT}">{escape(t)}</text>')
    s.append("</svg>")
    return "\n".join(s)

# ================= draw.io =================
def render_drawio():
    cells = ['<mxCell id="0"/>', '<mxCell id="1" parent="0"/>']
    for i in ORDER:
        n = N[i]; st = STYLE[n["kind"]]
        if n["kind"] == "title":
            if not n["label"]:
                continue
            style = "text;html=1;align=left;verticalAlign=middle;whiteSpace=wrap;fontSize=%d;" % n["fs"]
        else:
            parts = [f"fillColor={st['fill']}", f"strokeColor={st['stroke']}", "whiteSpace=wrap", "html=1",
                     f"fontSize={n['fs']}", "fontFamily=Helvetica"]
            parts.append("shape=cloud" if st.get("cloud") else "rounded=1;arcSize=4")
            if st.get("dash"): parts += ["dashed=1", "align=left", "spacingLeft=8"]
            if n["top"]: parts += ["verticalAlign=top", "spacingTop=2"]
            style = ";".join(parts) + ";"
        val = html.escape(n["label"]).replace("\n", "&lt;br&gt;")
        val = n["label"].replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;").replace("\n", "&lt;br&gt;")
        cells.append(f'<mxCell id="{i}" value="{val}" style="{style}" vertex="1" parent="1">'
                     f'<mxGeometry x="{n["x"]}" y="{n["y"]}" width="{n["w"]}" height="{n["h"]}" as="geometry"/></mxCell>')
    # legend as cells
    lx, ly = N["legend"]["x"], N["legend"]["y"]
    cells.append(f'<mxCell id="lg_t" value="Legend" style="text;html=1;fontSize=15;fontStyle=1;" vertex="1" parent="1"><mxGeometry x="{lx}" y="{ly}" width="120" height="22" as="geometry"/></mxCell>')
    for k, (kind, t) in enumerate(LEGEND):
        st = STYLE[kind]; yy = ly + 28 + k * 24
        cells.append(f'<mxCell id="lg{k}" value="" style="rounded=1;fillColor={st["fill"]};strokeColor={st["stroke"]};" vertex="1" parent="1"><mxGeometry x="{lx+5}" y="{yy}" width="26" height="16" as="geometry"/></mxCell>')
        cells.append(f'<mxCell id="lgt{k}" value="{escape(t)}" style="text;html=1;fontSize=13;verticalAlign=middle;" vertex="1" parent="1"><mxGeometry x="{lx+38}" y="{yy-3}" width="200" height="22" as="geometry"/></mxCell>')
    for k, e in enumerate(E):
        sw = 3 if e["kind"] == "thick" else 1.4
        style = (f"edgeStyle=none;html=1;rounded=0;strokeColor=#353b45;strokeWidth={sw};endArrow=block;endFill=1;"
                 + ("startArrow=block;startFill=1;" if e["both"] else "")
                 + ("dashed=1;" if e["dashed"] else ""))
        attrs = ""
        geo_pts = ""
        (sx, sy), (tx, ty) = e["pts"][0], e["pts"][-1]
        def rel(nid, px, py):
            n = N[nid]
            return (px - n["x"]) / n["w"], (py - n["y"]) / n["h"]
        if e["src"]:
            ex, ey = rel(e["src"], sx, sy)
            style += f"exitX={ex:.3f};exitY={ey:.3f};exitDx=0;exitDy=0;exitPerimeter=0;"
            attrs += f' source="{e["src"]}"'
        if e["dst"]:
            ex, ey = rel(e["dst"], tx, ty)
            style += f"entryX={ex:.3f};entryY={ey:.3f};entryDx=0;entryDy=0;entryPerimeter=0;"
            attrs += f' target="{e["dst"]}"'
        mids = "".join(f'<mxPoint x="{x}" y="{y}"/>' for x, y in e["pts"][1:-1])
        geo = (f'<mxGeometry relative="1" as="geometry"><mxPoint x="{sx}" y="{sy}" as="sourcePoint"/>'
               f'<mxPoint x="{tx}" y="{ty}" as="targetPoint"/>'
               + (f'<Array as="points">{mids}</Array>' if mids else "") + '</mxGeometry>')
        cells.append(f'<mxCell id="e{k}" value="" style="{style}" edge="1" parent="1"{attrs}>{geo}</mxCell>')
        if e["label"]:
            x, y = e["lpos"]; tw = len(e["label"]) * 6.3 + 10
            cells.append(f'<mxCell id="el{k}" value="{escape(e["label"], {chr(34): '&quot;'})}" style="text;html=1;align=center;verticalAlign=middle;fontSize=11;labelBackgroundColor=#ffffff;" vertex="1" parent="1">'
                         f'<mxGeometry x="{x - tw / 2:.0f}" y="{y - 9}" width="{tw:.0f}" height="18" as="geometry"/></mxCell>')
    model = (f'<mxGraphModel dx="{W}" dy="{H}" grid="1" gridSize="5" page="1" pageWidth="{W}" pageHeight="{H}" background="#ffffff">'
             f'<root>{"".join(cells)}</root></mxGraphModel>')
    return ('<mxfile host="coves-architecture-build.py"><diagram id="coves-arch" name="Coves production">'
            + model + '</diagram></mxfile>')

H = 1450 if not PUBLIC else 1420
open(f"{OUT}/coves-architecture.svg", "w").write(render_svg())
open(f"{OUT}/coves-architecture.drawio", "w").write(render_drawio())
print("ok", len(N), "nodes", len(E), "edges")
