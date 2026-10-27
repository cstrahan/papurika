# /// script
# requires-python = ">=3.11"
# dependencies = ["requests>=2.31"]
# ///
"""What `saltutil.running` actually returns — the raw material `jobs.active` is built from.

`jobs.active` is a *runner*: it fans out `saltutil.running` to the whole fleet
and then does one job-cache read per jid it finds. Its cost is therefore the
master's `timeout + gather_job_timeout` for any minion that does not answer —
measured at 15s here (salt defaults) and ~72s on a production master — and a
client cannot bound it, because `active()` takes no timeout of its own.

The alternative is to run the fan-out ourselves as a normal `local` job, so
papurika's own gather window and liveness model apply and partial answers are
reportable. That needs the per-minion return shape written down, which nothing
in out/ captured: `out/12d_jobs_active_running.json` records the *runner's*
already-inverted view, not what a minion sends.

Four questions a client has to answer before it can replace `jobs.active`:

  1. What does one minion return — a list? a dict keyed by jid? what fields?
  2. Is the job's own `saltutil.running` call present in its own output?
     (It runs as a job, so it may well see itself — a client must not report
     its own probe as fleet activity.)
  3. Is there enough metadata (fun, args, target, user) to render a job
     without the per-jid job-cache reads `active()` pays for?
  4. What does a minion with nothing running return — [] or {}?

Captures verbatim to:
  out/26a_saltutil_running_idle.json    — fleet with nothing running
  out/26b_saltutil_running_busy.json    — fleet with a known job in flight
  out/26c_jobs_active_same_moment.json  — the runner's view at the same moment
"""
import json
import threading
import time

import requests

import _common as c

token = c.login()

c.banner("1. baseline: saltutil.running with nothing in flight")
idle = c.record(
    "26a_saltutil_running_idle",
    [{"client": "local", "tgt": "*", "fun": "saltutil.running"}],
    c.post(token, [{"client": "local", "tgt": "*", "fun": "saltutil.running"}]),
)

# Start something slow enough to still be running when we look.
c.banner("2. publish a 60s cmd.run and leave it running")
started = c.post(
    token,
    [{"client": "local_async", "tgt": "*", "fun": "cmd.run", "arg": ["sleep 60"]}],
)
sleep_jid = started.json()["return"][0]["jid"]
print("published jid:", sleep_jid)
time.sleep(5)  # let both minions pick it up

c.banner("3. saltutil.running WITH that job in flight")
busy_payload = [{"client": "local", "tgt": "*", "fun": "saltutil.running"}]
busy = c.record("26b_saltutil_running_busy", busy_payload, c.post(token, busy_payload))

c.banner("4. the runner's inverted view, same moment, for comparison")
act_payload = [{"client": "runner", "fun": "jobs.active"}]
active = c.record("26c_jobs_active_same_moment", act_payload, c.post(token, act_payload))

# ---------------------------------------------------------------- analysis --
c.banner("ANALYSIS")

ret = busy["return"][0] if isinstance(busy, dict) else {}
print("minions answering:", sorted(ret))
for minion, entries in sorted(ret.items()):
    print(f"\n--- {minion}: {type(entries).__name__}, {len(entries)} entry/entries")
    for e in entries if isinstance(entries, list) else []:
        print("    keys:", sorted(e))
        print("    jid :", e.get("jid"), "| fun:", e.get("fun"), "| pid:", e.get("pid"))
        print("    arg :", json.dumps(e.get("arg"))[:80])
        print("    tgt :", e.get("tgt"), "| user:", e.get("user"))

idle_ret = idle["return"][0] if isinstance(idle, dict) else {}
print("\nQ4 — a minion with nothing running returns:",
      {m: v for m, v in idle_ret.items()})

# Q2: does the probe see itself?
probe_jids = set()
for minion, entries in ret.items():
    for e in entries if isinstance(entries, list) else []:
        if e.get("fun") == "saltutil.running":
            probe_jids.add(e.get("jid"))
print("\nQ2 — saltutil.running entries in its own output:",
      sorted(probe_jids) or "none (the probe does NOT see itself)")

# Q3: can we rebuild the runner's view without any job-cache read?
inverted = {}
for minion, entries in ret.items():
    for e in entries if isinstance(entries, list) else []:
        inverted.setdefault(e["jid"], {})[minion] = e.get("pid")
print("\nQ3 — inverted client-side (jid -> {minion: pid}):")
print(json.dumps(inverted, indent=2))

runner_view = active["return"][0] if isinstance(active, dict) else {}
print("\n     runner jobs.active reported jids:", sorted(runner_view))
print("     client-side inversion reported jids:", sorted(inverted))
same = set(runner_view) == set(inverted)
print("     same jid set:", same)

c.banner("5. cleaning up the 60s job")
c.post(token, [{"client": "local", "tgt": "*", "fun": "saltutil.kill_job",
                "arg": [sleep_jid]}])
print("killed", sleep_jid)
