# /// script
# requires-python = ">=3.11"
# dependencies = ["requests>=2.31"]
# ///
"""The ASYNC saltutil.find_job liveness probe — the evidence behind papurika's
gather sending its probe as local_async (design/async.md §B), and behind Kill
targeting a list asynchronously (§C).

Why it exists: script 24 established find_job as the liveness oracle, sent
SYNCHRONOUSLY with timeout=2/gather_job_timeout=2. That 2s bound produced false
"no response" verdicts on a loaded production master (2026-12-18). The fix sends
the probe as local_async under a client-minted jid and reads its answers off the
event bus, so the answer window is the client's, not a hard-coded server bound.
This captures the shapes that design relies on:

  A. local_async find_job under a client jid targeting a minion RUNNING the
     job and a DOWN-but-accepted minion: the submit response, every
     salt/job/<probe-jid>/* event, and /jobs/<probe-jid> afterwards.
  B. the same against a jid nobody runs: the up-but-idle answer ({}).
  C. saltutil.kill_job sent local_async with tgt_type list.

Precondition (set up here): builtin.minion UP, builtin.minion2 key-accepted but
DEAD. minion2 is relaunched at the end so the harness is left healthy.
"""
import json
import subprocess
import threading
import time
import random
from datetime import datetime, timezone
from pathlib import Path

import requests

import _common as c

HERE = Path(__file__).resolve().parent
UP, DOWN = "builtin.minion", "builtin.minion2"


def dsh(cmd):
    subprocess.run(["docker", "exec", "-u", "root", c.CONTAINER, "sh", "-c", cmd],
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)


def mint_jid():
    ts = datetime.now(timezone.utc).strftime("%Y%m%d%H%M%S%f")
    return f"{ts}_{random.getrandbits(40):010x}"


class Listener:
    def __init__(self, token):
        self.frames, self.stop = [], threading.Event()
        self.t = threading.Thread(target=self.run, args=(token,), daemon=True)
        self.t.start()
        time.sleep(2)

    def run(self, token):
        r = requests.get(f"{c.BASE}/events", headers={"X-Auth-Token": token,
                         "Accept": "text/event-stream"}, stream=True, timeout=120,
                         verify=c.VERIFY)
        cur = {}
        for raw in r.iter_lines(decode_unicode=True):
            if self.stop.is_set():
                break
            if raw == "":
                if "data" in cur:
                    try:
                        data = json.loads(cur["data"])
                    except ValueError:
                        data = cur["data"]
                    self.frames.append({"t": time.time(), "tag": cur.get("tag"), "data": data})
                cur = {}
            elif raw.startswith("tag: "):
                cur["tag"] = raw[5:]
            elif raw.startswith("data: "):
                cur["data"] = raw[6:]

    def for_jid(self, jid):
        return [f for f in self.frames if f["tag"] and f"/{jid}/" in f["tag"] + "/"]


token = c.login()
if True:  # make minion2 down-but-accepted
    for _ in range(3):
        dsh("pkill -9 -f minion2; true")
        time.sleep(3)
lis = Listener(token)

c.banner("A. async find_job: one minion running the job, one down")
long_jid = c.post(token, [{"client": "local_async", "tgt": UP, "fun": "test.sleep",
                           "arg": [40]}]).json()["return"][0]["jid"]
time.sleep(3)
probe = mint_jid()
ls = [{"client": "local_async", "tgt": [UP, DOWN], "tgt_type": "list",
       "fun": "saltutil.find_job", "arg": [long_jid], "jid": probe}]
t0 = time.time()
c.record("27a_findjob_async_submit", ls, c.post(token, ls))
time.sleep(12)
c.record("27b_findjob_async_jobs_lookup", None, c.get(token, f"/jobs/{probe}"))
evs = lis.for_jid(probe)
(c.OUT / "27c_findjob_async_events.json").write_text(json.dumps({
    "note": "every salt/job/<probe-jid>/ event for 12s after submit; 't' is seconds "
            "after submit. The DOWN minion never produces a ret event.",
    "probe_jid": probe, "running_jid": long_jid,
    "events": [{**f, "t": round(f["t"] - t0, 3)} for f in evs]}, indent=2))
print(json.dumps([{"t": round(f["t"] - t0, 3), "tag": f["tag"]} for f in evs], indent=2))

c.banner("B. async find_job for a jid nobody runs (up-but-idle)")
probe2 = mint_jid()
ls = [{"client": "local_async", "tgt": [UP], "tgt_type": "list",
       "fun": "saltutil.find_job", "arg": ["20000101000000000000"], "jid": probe2}]
t0 = time.time()
c.post(token, ls)
time.sleep(4)
(c.OUT / "27d_findjob_async_idle_events.json").write_text(json.dumps({
    "probe_jid": probe2,
    "events": [{**f, "t": round(f["t"] - t0, 3)} for f in lis.for_jid(probe2)]}, indent=2))

c.banner("C. async kill_job with a list target")
kj = mint_jid()
ls = [{"client": "local_async", "tgt": [UP], "tgt_type": "list",
       "fun": "saltutil.kill_job", "arg": [long_jid], "jid": kj}]
t0 = time.time()
c.record("27e_killjob_async_submit", ls, c.post(token, ls))
time.sleep(4)
(c.OUT / "27f_killjob_async_events.json").write_text(json.dumps({
    "kill_jid": kj, "killed_jid": long_jid,
    "kill_events": [{**f, "t": round(f["t"] - t0, 3)} for f in lis.for_jid(kj)],
    "killed_job_events": [{**f, "t": round(f["t"] - t0, 3)} for f in lis.for_jid(long_jid)]},
    indent=2))
lis.stop.set()

subprocess.run(["bash", str(HERE.parent / "add-second-minion.sh"), c.CONTAINER],
               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
print("done; minion2 relaunched")
