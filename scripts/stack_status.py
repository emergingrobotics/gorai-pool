#!/usr/bin/env python3
"""Summarize what the gorai-pool stack is recording.

Prints recorder health and the latest value of every pool series. Uses
VictoriaMetrics' export API, which (unlike /api/v1/query) has no 30s latency
offset, so fresh data shows at once.

Usage: stack_status.py [VM base URL]   (default http://localhost:8428)
"""
import json
import sys
import time
import urllib.parse
import urllib.request

VM = sys.argv[1] if len(sys.argv) > 1 else "http://localhost:8428"
WINDOW = "-24h"
NOW = time.time()


def export(match):
    q = urllib.parse.urlencode({"match[]": match, "start": WINDOW})
    try:
        with urllib.request.urlopen(f"{VM}/api/v1/export?{q}", timeout=10) as r:
            return [json.loads(line) for line in r if line.strip()]
    except OSError as e:
        sys.exit(f"cannot reach VictoriaMetrics at {VM}: {e}")


def ago(ts_ms):
    s = int(NOW - ts_ms / 1000)
    if s < 120:
        return f"{s}s ago"
    if s < 7200:
        return f"{s // 60}m ago"
    return f"{s / 3600:.1f}h ago"


def show(series, name_of):
    for s in sorted(series, key=name_of):
        print(f"  {name_of(s):46} {s['values'][-1]:>14g}   {ago(s['timestamps'][-1])}")


print(f"== recorder (last {WINDOW[1:]})")
rec = export('{__name__=~"gorai_recorder_.*"}')
if rec:
    show(rec, lambda s: s["metric"]["__name__"].removeprefix("gorai_recorder_")
         + (f"{{{s['metric']['source']}}}" if "source" in s["metric"] else ""))
else:
    print("  no recorder data yet (it flushes every 15s)")

for src in ("pool_pump", "heat_pump"):
    print(f"\n== {src} (last {WINDOW[1:]})")
    data = [s for s in export(f'{{__name__=~"{src}_.*"}}')
            if not s["metric"]["__name__"].endswith("_events_total")]
    if data:
        first = min(s["timestamps"][0] for s in data)
        last = max(s["timestamps"][-1] for s in data)
        points = max(len(s["values"]) for s in data)
        print(f"  {len(data)} series, up to {points} points each, from {ago(first)} to {ago(last)}")
        show(data, lambda s: s["metric"]["__name__"])
    else:
        print("  no data yet")
    events = export(f"{src}_events_total")
    show(events, lambda s: f"events_total{{kind={s['metric'].get('kind')}}}")

print(f"\nvmui: {VM}/vmui")
