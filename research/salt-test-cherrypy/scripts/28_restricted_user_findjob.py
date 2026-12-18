# /// script
# requires-python = ">=3.11"
# dependencies = ["requests>=2.31"]
# ///
"""What a RESTRICTED eauth user can do for liveness — the evidence behind the
gather NOT requiring GET /jobs/<check-jid> (design/async.md §B).

`saltguest` (config/zz-papurika.conf) may run only test.ping and grains.*. It
does not exist in the image, so this creates the OS user (pam) first.

  A. local_async saltutil.find_job as saltguest -> accepted: the master
     whitelists find_job for every authenticated user (salt/master.py,
     salt/daemons/masterapi.py: `whitelist=["saltutil.find_job"]`).
  B. local_async cmd.run as saltguest -> 401 "Authorization error occurred."
     (control: the user really is restricted).
  C. GET /jobs/<jid> as saltguest -> 401: the job cache needs @jobs.
  D. GET /events as saltguest -> 200, and it carries the check's events.
  E. Contrast: an UNKNOWN token on GET /jobs/<jid> and POST / -> 401 with
     cherrypy's "No permission -- see authorization schemes". The saltguest
     401 in C instead says 'Authentication failure of type "token" occurred
     FOR USER saltguest' -- salt emits that only from runner_check/wheel_check,
     after the token authenticated. It is a permission refusal (re-login cannot
     help); the "for user" is what tells the two apart.

So a restricted user can send liveness checks and hear their answers on the
event stream, but cannot read them back from the job cache.
"""
import subprocess
import threading
import time

import requests

import _common as c

subprocess.run(["docker", "exec", "-u", "root", c.CONTAINER, "sh", "-c",
                "id saltguest >/dev/null 2>&1 || useradd -M saltguest; echo saltguest:saltguest | chpasswd"],
               check=True)
time.sleep(1)
r = requests.post(f"{c.BASE}/login", json={"username": "saltguest", "password": "saltguest", "eauth": "pam"},
                  headers={"Accept": "application/json"}, timeout=30, verify=c.VERIFY)
r.raise_for_status()
tok = r.json()["return"][0]["token"]

seen = []
def listen():
    with requests.get(f"{c.BASE}/events", headers={"X-Auth-Token": tok, "Accept": "text/event-stream"},
                      stream=True, timeout=10, verify=c.VERIFY) as ev:
        seen.append({"status": ev.status_code})
        try:
            for line in ev.iter_lines(decode_unicode=True):
                if line.startswith("tag: "):
                    seen.append(line[5:])
        except Exception:
            pass
t = threading.Thread(target=listen, daemon=True)
t.start()
time.sleep(2)

c.banner("A. find_job as a restricted user")
ls = [{"client": "local_async", "tgt": ["builtin.minion"], "tgt_type": "list",
       "fun": "saltutil.find_job", "arg": ["20000101000000000000"]}]
a = c.record("28a_restricted_findjob_submit", ls, c.post(tok, ls))
jid = a["return"][0]["jid"]

c.banner("B. cmd.run as a restricted user (control)")
ls = [{"client": "local_async", "tgt": ["builtin.minion"], "tgt_type": "list",
       "fun": "cmd.run", "arg": ["true"]}]
c.record("28b_restricted_cmdrun_submit", ls, c.post(tok, ls))

c.banner("C. GET /jobs/<jid> as a restricted user")
c.record("28c_restricted_jobs_lookup", None, c.get(tok, f"/jobs/{jid}"))

time.sleep(3)
c.banner("D. /events as a restricted user")
import json
(c.OUT / "28d_restricted_events.json").write_text(json.dumps({
    "note": "GET /events as saltguest: HTTP status, then every tag seen in ~5s",
    "check_jid": jid, "seen": seen}, indent=2))
print(json.dumps(seen, indent=2))

c.banner("E. an unknown token, for contrast")
bogus = "0" * 40
c.record("28e_unknown_token_jobs_lookup", None, c.get(bogus, f"/jobs/{jid}"))
ls = [{"client": "local_async", "tgt": "*", "fun": "test.ping"}]
c.record("28f_unknown_token_submit", ls, c.post(bogus, ls))
