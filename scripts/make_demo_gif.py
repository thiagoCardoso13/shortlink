"""Renders docs/demo.gif from the real output of a running service (BASE_URL=http://localhost:8088 docker compose up -d --wait app)
and the committed benchmark results. Nothing in the GIF is typed by hand."""
import json
import subprocess

from PIL import Image, ImageDraw, ImageFont

FONT = ImageFont.truetype("/System/Library/Fonts/Menlo.ttc", 16)
W, H, PAD, LH = 1000, 560, 22, 23
BG, FG, DIM, OK, BAD, PROMPT = (22, 25, 30), (230, 232, 235), (150, 158, 168), (76, 194, 122), (255, 123, 114), (122, 162, 255)
HOST = "http://localhost:8088"


def sh(cmd):
    return subprocess.run(cmd, shell=True, capture_output=True, text=True).stdout.strip()


def bench_lines():
    rows = {}
    for line in open("docs/bench/results.jsonl"):
        r = json.loads(line)
        rows.setdefault(r["label"], []).append(r)
    def med(label, key):
        v = sorted(x[key] for x in rows[label]); return v[len(v) // 2]
    out = ["config                                  req/s     p50     p99"]
    for label in ["no cache, database 5 ms away", "Redis, database 5 ms away", "in-process LRU, database 5 ms away"]:
        out.append(f"{label:<36}{med(label, 'rps'):>9.0f}{med(label, 'p50_us') / 1000:>7.2f}ms{med(label, 'p99_us') / 1000:>7.2f}ms")
    return out


def steps():
    created = json.loads(sh(f"curl -s -X POST {HOST}/api/links -d '{{\"url\":\"https://example.com/docs/getting-started?ref=newsletter\",\"alias\":\"demo\"}}'") or "{}")
    code = created.get("code", "demo")
    token = created.get("delete_token", "")
    steps = [
        ("curl -s -X POST /api/links -d '{\"url\": \"https://example.com/docs/getting-started?ref=newsletter\", \"alias\": \"demo\"}'",
         [json.dumps(created)[:96], json.dumps(created)[96:190]]),
        (f"curl -sI /{code}", [l for l in sh(f"curl -sI {HOST}/{code}").splitlines() if l.startswith(("HTTP", "Location", "Cache"))]),
        ("curl -s /nope", [sh(f"curl -s {HOST}/nope")]),
        (f"curl -s /api/links/{code}", [sh(f"curl -s {HOST}/api/links/{code}")[:100]]),
        (f"curl -s -X DELETE -H 'Authorization: Bearer wrong' /api/links/{code}", [sh(f"curl -s -X DELETE -H 'Authorization: Bearer wrong' {HOST}/api/links/{code}")]),
        (f"curl -s -X DELETE -H 'Authorization: Bearer <token>' -w '%{{http_code}}' /api/links/{code}",
         ["HTTP " + sh(f"curl -s -o /dev/null -w '%{{http_code}}' -X DELETE -H 'Authorization: Bearer {token}' {HOST}/api/links/{code}")]),
        ("scripts/bench.sh   # 64 connections, 10,000 links, Zipf traffic, database 5 ms away", bench_lines()),
    ]
    return steps


def frame(done, typing=None):
    img = Image.new("RGB", (W, H), BG)
    d = ImageDraw.Draw(img)
    y = PAD
    for cmd, lines in done:
        d.text((PAD, y), "$ ", font=FONT, fill=PROMPT)
        d.text((PAD + 22, y), cmd[:100], font=FONT, fill=FG)
        y += LH
        for ln in lines:
            col = BAD if ("error" in ln or "403" in ln or "404" in ln) else OK if ("302" in ln or "HTTP 204" in ln) else FG
            if ln.startswith("config"):
                col = DIM
            d.text((PAD, y), ln[:108], font=FONT, fill=col)
            y += LH
        y += LH * 0.5
    if typing is not None:
        d.text((PAD, y), "$ ", font=FONT, fill=PROMPT)
        d.text((PAD + 22, y), typing[:100] + "▌", font=FONT, fill=FG)
    return img


frames, durs, done = [], [], []
for cmd, lines in steps():
    if sum(len(c[1]) + 1.5 for c in done) + len(lines) + 2 > (H - 2 * PAD) / LH:
        done = []  # clear the screen like a terminal would
    for i in range(0, len(cmd) + 1, 6):
        frames.append(frame(done, cmd[:i]))
        durs.append(35)
    done = done + [(cmd, lines)]
    frames.append(frame(done))
    durs.append(2600 if cmd.startswith("scripts/") else 1800)
frames[-1] = frames[-1]
durs[-1] = 5000
frames[0].save("docs/demo.gif", save_all=True, append_images=frames[1:], duration=durs, loop=0, optimize=True)
print(len(frames), "frames")
