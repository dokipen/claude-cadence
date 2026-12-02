#!/usr/bin/env python3
"""Ticket watcher: launch agentd sessions for new cadence tickets.

  --mode refine : ticket becomes BACKLOG -> session runs `/refine N`
  --mode lead   : ticket becomes REFINED -> session runs `/lead N`

Also auto-approves Claude *permission* prompts in sessions it launched.
Python 3 stdlib only (optional `websockets` for `peek`).
"""
import argparse
import json
import os
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request

# ---------------------------------------------------------------- detection

_JUNK = "".join(chr(c) for c in range(32) if c not in (10, 13)) + " \xa0\r\n"


def _clean_tail(ctx):
    return ctx.rstrip(_JUNK)


def is_idle_box(ctx):
    """True when the screen ends at Claude's input box (footer hint present,
    possibly followed by a prompt-suggestion line)."""
    flat = re.sub(r"\s+", "", _clean_tail(ctx)[-300:]).lower()
    markers = ("automodeon", "?forshortcuts", "accepteditson", "planmodeon",
               "bypasspermissionson", "(shift+tabtocycle)")
    i = max(flat.rfind(m) for m in markers)
    if i < 0:
        return False
    return not any(k in flat[i:] for k in ("entertoselect", "esctocancel"))


def is_permission_dialog(ctx):
    if not ctx or is_idle_box(ctx):
        return False
    flat = re.sub(r"\s+", "", _clean_tail(ctx)[-6000:]).lower()
    i = flat.rfind("doyouwantto")
    if i < 0:
        return False
    after = flat[i:]
    return "1.yes" in after and not any(
        k in after for k in ("entertoselect", "automodeon", "?forshortcuts"))


def snippet(ctx, n=160):
    flat = re.sub(r"\s+", " ", _clean_tail(ctx or "")).strip()
    return flat[-n:]


# ---------------------------------------------------------------- real I/O

def unwrap_session(r):
    """The hub returns {"session": {...}}; tolerate a bare object."""
    if isinstance(r, dict) and isinstance(r.get("session"), dict):
        return r["session"]
    return r


class Hub:
    """Agent-hub REST API (no token needed)."""

    def __init__(self, base):
        self.base = base.rstrip("/")

    def _req(self, method, path, body=None):
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(
            self.base + path, data=data, method=method,
            headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=30) as r:
                raw = r.read()
        except urllib.error.HTTPError as e:
            if e.code == 404:
                return None
            raise
        return json.loads(raw) if raw else {}

    def agents(self):
        return (self._req("GET", "/agents") or {}).get("agents", [])

    def all_sessions(self):
        return (self._req("GET", "/sessions") or {}).get("agents", [])

    def sessions(self, host):
        r = self._req("GET", "/agents/%s/sessions" % host) or {}
        return r.get("sessions", [])

    def session(self, host, sid):
        r = self._req("GET", "/agents/%s/sessions/%s" % (host, sid))
        return unwrap_session(r)

    def create(self, host, profile, name, prompt):
        return self._req("POST", "/agents/%s/sessions" % host, {
            "agent_profile": profile, "session_name": name,
            "extra_args": [prompt]})

    def send(self, host, sid, text):
        return self._req("POST", "/agents/%s/sessions/%s/input" % (host, sid),
                         {"text": text})

    def delete(self, host, sid):
        # 404 -> None -> treated as success
        return self._req("DELETE", "/agents/%s/sessions/%s?force=true"
                         % (host, sid))


class AuthExpired(Exception):
    pass


class Issues:
    """Thin wrapper over the `issues` CLI."""

    def __init__(self, project):
        self.project = project

    def _run(self, *args):
        p = subprocess.run(["issues", *args], capture_output=True, text=True,
                           timeout=60)
        out = (p.stdout or "") + (p.stderr or "")
        if "Authentication required" in out:
            raise AuthExpired()
        if p.returncode != 0:
            raise RuntimeError("issues %s failed: %s" % (args[0], out[-300:]))
        i = min([x for x in (p.stdout.find("{"), p.stdout.find("[")) if x >= 0],
                default=-1)
        if i < 0:
            raise RuntimeError("no JSON in issues output")
        return json.loads(p.stdout[i:])

    def list_state(self, state):
        """Return [{number, state, blockers:[{number,state}]}] for a state."""
        out, after = [], None
        for _ in range(10):
            args = ["ticket", "list", "--project", self.project,
                    "--state", state, "--json", "-l", "100"]
            if after:
                args += ["--after", after]
            d = self._run(*args)
            for e in d.get("edges", []):
                out.append(_norm(e["node"]))
            pi = d.get("pageInfo") or {}
            if not pi.get("hasNextPage"):
                break
            after = pi.get("endCursor")
        return out

    def get(self, number):
        return _norm(self._run("ticket", "get", str(number),
                               "--project", self.project, "--json"))


def _norm(t):
    return {"number": t["number"], "state": t["state"],
            "blockers": [{"number": b.get("number"), "state": b.get("state")}
                         for b in (t.get("blockedBy") or [])]}


# ---------------------------------------------------------------- watcher

IDLE, WORKING, PERMISSION, HUMAN = "idle", "working", "permission", "human"


class Watcher:
    def __init__(self, mode, hub, issues, host, profile, prefix, state_dir,
                 max_sessions=None, include=(), clock=time.time, log=None):
        assert mode in ("refine", "lead")
        self.mode, self.hub, self.issues = mode, hub, issues
        self.host, self.profile, self.prefix = host, profile, prefix
        self.source = "BACKLOG" if mode == "refine" else "REFINED"
        self.max = max_sessions or (3 if mode == "refine" else 5)
        self.include = set(include)
        self.clock = clock
        self.state_dir = state_dir
        self.state_path = os.path.join(state_dir, "state.json")
        self._log = log or self._file_log
        self.auth_logged = False
        self.s = {"seen": [], "queue": [], "tracked": {}, "launches": {},
                  "baselined": False}
        self.load()

    # -- persistence / logging
    def _file_log(self, msg):
        line = "%s %s" % (time.strftime("%Y-%m-%d %H:%M:%S"), msg)
        print(line, flush=True)

    def log(self, msg):
        self._log(msg)

    def load(self):
        try:
            with open(self.state_path) as f:
                self.s.update(json.load(f))
        except FileNotFoundError:
            pass

    def save(self):
        os.makedirs(self.state_dir, exist_ok=True)
        tmp = self.state_path + ".tmp"
        with open(tmp, "w") as f:
            json.dump(self.s, f)
        os.replace(tmp, self.state_path)

    def name(self, n):
        return "%s-%s-%d" % (self.prefix, self.mode, n)

    # -- tick
    def tick(self):
        try:
            self._tick()
        except AuthExpired:
            if not self.auth_logged:
                self.auth_logged = True
                self.log('AUTH EXPIRED: run "issues auth login"')
        except Exception as e:  # never die
            self.log("tick error: %r" % (e,))
        else:
            self.auth_logged = False
        finally:
            try:
                self.save()
            except Exception as e:
                self.log("save error: %r" % (e,))

    def _tick(self):
        src = self.issues.list_state(self.source)
        nums = sorted(t["number"] for t in src)
        seen = set(self.s["seen"])
        if not self.s["baselined"]:
            self.s["baselined"] = True
            self.s["seen"] = sorted(nums)
            self.log("baseline (not launched): %s" % nums)
            seen = set(nums)
            for n in sorted(self.include & set(nums)):
                self._enqueue(n)
        else:
            for n in nums:
                if n not in seen:
                    seen.add(n)
                    self._enqueue(n)
            self.s["seen"] = sorted(seen)
            for n in sorted(self.include & set(nums)):
                if n not in self.s["launches"] and n not in self.s["queue"] \
                        and str(n) not in self.s["tracked"]:
                    self._enqueue(n)
        self.s["src_nums"] = nums
        self._launch_queue(src)
        self._service_tracked()

    def _enqueue(self, n):
        if n not in self.s["queue"]:
            self.s["queue"].append(n)
            self.log("queued #%d" % n)

    # -- launching
    def _counted(self):
        now = self.clock()
        c = 0
        for t in self.s["tracked"].values():
            h = t.get("human_since")
            if h is not None and now - h >= 30 * 60:
                continue
            c += 1
        return c

    def _launch_queue(self, src):
        by_num = {t["number"]: t for t in src}
        existing = None
        for n in list(sorted(self.s["queue"])):
            if self._counted() >= self.max:
                break
            name = self.name(n)
            if existing is None:
                existing = {x["name"] for x in self.hub.sessions(self.host)}
            if name in existing:
                self.log("#%d: session %s already exists, dropping" % (n, name))
                self.s["queue"].remove(n)
                continue
            if self.mode == "lead":
                t = by_num.get(n)
                if t is None:  # left REFINED
                    self.log("#%d left REFINED, dropping" % n)
                    self.s["queue"].remove(n)
                    continue
                if any(b["state"] != "CLOSED" for b in t["blockers"]):
                    continue
                if self.s["launches"].get(str(n), 0) >= 3:
                    self.log("#%d: 3 launches used, giving up" % n)
                    self.s["queue"].remove(n)
                    continue
            r = self.hub.create(self.host, self.profile, name,
                                "/%s %d" % (self.mode, n))
            sid = (r or {}).get("id") or ((r or {}).get("session") or {}).get("id")
            if not sid:
                self.log("#%d: launch returned no id: %r" % (n, r))
                continue
            self.s["queue"].remove(n)
            self.s["launches"][str(n)] = self.s["launches"].get(str(n), 0) + 1
            self.s["tracked"][str(n)] = {
                "sid": sid, "name": name, "launched": self.clock(),
                "last_approve": 0, "human_since": None, "human_logged": False,
                "done_since": None}
            existing.add(name)
            self.log("launched #%d as %s (%s)" % (n, name, sid))

    # -- tracked session servicing
    def _is_done(self, n, ticket_state):
        if self.mode == "refine":
            return ticket_state != "BACKLOG"
        return ticket_state == "CLOSED"

    def _ticket_state(self, n):
        if self.mode == "refine" and n not in self.s.get("src_nums", []):
            pass
        return self.issues.get(n)["state"]

    def _classify(self, sess):
        ctx = sess.get("prompt_context") or ""
        if not sess.get("waiting_for_input"):
            return WORKING
        if is_idle_box(ctx):
            return IDLE
        if is_permission_dialog(ctx):
            return PERMISSION
        return HUMAN

    def _service_tracked(self):
        now = self.clock()
        for key in list(self.s["tracked"]):
            tr = self.s["tracked"][key]
            n = int(key)
            sess = self.hub.session(self.host, tr["sid"])
            if sess is None:
                self.log("#%d: session gone, untracking" % n)
                del self.s["tracked"][key]
                continue
            state = sess.get("state")
            if state in ("stopped", "error"):
                self._handle_stopped(n, key, tr, state, now)
                continue
            kind = self._classify(sess)
            ctx = sess.get("prompt_context") or ""
            if kind == PERMISSION:
                tr["human_since"] = None
                tr["human_logged"] = False
                if now - tr["last_approve"] >= 20:
                    self.hub.send(self.host, tr["sid"], "\r")
                    tr["last_approve"] = now
                    self.log("#%d approved: %s" % (n, snippet(ctx)))
            elif kind == HUMAN:
                if tr["human_since"] is None:
                    tr["human_since"] = now
                if not tr["human_logged"]:
                    tr["human_logged"] = True
                    self.log("#%d needs human: %s" % (n, snippet(ctx)))
            else:
                tr["human_since"] = None
                tr["human_logged"] = False
            # done check
            tstate = self.issues.get(n)["state"]
            if self._is_done(n, tstate):
                if tr["done_since"] is None:
                    tr["done_since"] = now
                if kind == IDLE or now - tr["done_since"] >= 10 * 60:
                    self.hub.delete(self.host, tr["sid"])
                    del self.s["tracked"][key]
                    self.log("#%d done (%s), deleted %s" % (n, tstate, tr["name"]))
            else:
                tr["done_since"] = None

    def _handle_stopped(self, n, key, tr, state, now):
        if self.mode == "refine":
            self.hub.delete(self.host, tr["sid"])
            del self.s["tracked"][key]
            self.log("#%d session %s, deleted and untracked" % (n, state))
            return
        if now - tr["launched"] <= 120 and state == "stopped":
            self.hub.delete(self.host, tr["sid"])
            del self.s["tracked"][key]
            if self.s["launches"].get(key, 0) < 3:
                self.log("#%d stopped early (agentd #704), relaunching" % n)
                self._enqueue(n)
            else:
                self.log("#%d stopped early 3 times, giving up" % n)
            return
        if not tr.get("stopped_logged"):
            tr["stopped_logged"] = True
            self.log("#%d hub reports %s (unreliable), leaving session" % (n, state))


# ---------------------------------------------------------------- startup

def read_claude_md_project(path="CLAUDE.md"):
    with open(path) as f:
        text = f.read()
    # Last block wins: docs may show a sample block earlier in a code fence.
    ms = re.findall(r"^##\s*Ticket Provider\s*\n(.*?)(?=^##\s|\Z)", text,
                    re.S | re.M)
    if not ms:
        return None, None
    blk = ms[-1]
    prov = re.search(r"^provider:\s*(\S+)", blk, re.M)
    proj = re.search(r"^project_id:\s*(\S+)", blk, re.M)
    return (prov.group(1) if prov else "github",
            proj.group(1) if proj else None)


def repo_name():
    url = subprocess.run(["git", "remote", "get-url", "origin"],
                         capture_output=True, text=True).stdout.strip()
    return re.sub(r"\.git$", "", url.rstrip("/")).rsplit("/", 1)[-1].rsplit(":", 1)[-1]


def resolve_host(hub, profile, explicit):
    if explicit:
        return explicit
    sid = os.environ.get("AGENTD_SESSION_ID")
    if sid:
        for a in hub.all_sessions():
            if any(s["id"] == sid for s in a.get("sessions", [])):
                return a["agent_name"]
    cands = [a["name"] for a in hub.agents()
             if a.get("online", True) and profile in (a.get("profiles") or {})]
    if len(cands) == 1:
        return cands[0]
    sys.exit("cannot determine host (%d candidates: %s); pass --host"
             % (len(cands), cands))


def cmd_peek(args):
    try:
        import websockets.sync.client as ws
    except ImportError:
        sys.exit("peek needs the optional `websockets` package (pip install websockets)")
    hub = (args.hub or os.environ.get("CADENCE_API_URL", "").rstrip("/") + "/api/v1")
    base = hub.replace("https://", "wss://").replace("http://", "ws://")
    base = base.rsplit("/api/v1", 1)[0]
    host = args.host or resolve_host(Hub(hub), args.profile or "", None)
    url = "%s/ws/terminal/%s/%s" % (base, host, args.session)
    deadline = time.time() + 3
    with ws.connect(url, subprotocols=["tty"]) as c:  # send nothing
        while time.time() < deadline:
            try:
                m = c.recv(timeout=1)
            except TimeoutError:
                continue
            if isinstance(m, bytes):
                m = m.decode("utf-8", "replace")
            if m.startswith("0"):
                sys.stdout.write(m[1:])


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__)
    sub = ap.add_subparsers(dest="cmd")
    pk = sub.add_parser("peek", help="read-only screen peek of a session")
    pk.add_argument("session")
    pk.add_argument("--host")
    pk.add_argument("--hub")
    pk.add_argument("--profile")
    for p in (ap,):
        p.add_argument("--mode", choices=["refine", "lead"])
        p.add_argument("--state-dir")
        p.add_argument("--project")
        p.add_argument("--hub")
        p.add_argument("--host")
        p.add_argument("--profile")
        p.add_argument("--max", type=int)
        p.add_argument("--poll", type=int, default=30)
        p.add_argument("--include", default="")
    args = ap.parse_args(argv)
    if args.cmd == "peek":
        return cmd_peek(args)
    if not args.mode or not args.state_dir:
        ap.error("--mode and --state-dir are required")

    project = args.project
    if not project:
        prov, project = read_claude_md_project()
        if prov != "issues-api" or not project:
            sys.exit("ticket provider is not issues-api (or project_id missing) "
                     "in CLAUDE.md; this watcher only supports issues-api")
    api = os.environ.get("CADENCE_API_URL", "").rstrip("/")
    hub_url = args.hub or (api + "/api/v1" if api else "")
    if not hub_url:
        sys.exit("set CADENCE_API_URL or pass --hub")
    hub = Hub(hub_url)
    profile = args.profile or repo_name() + "-claude"
    host = resolve_host(hub, profile, args.host)
    agent = next((a for a in hub.agents() if a["name"] == host), None)
    if not agent or profile not in (agent.get("profiles") or {}):
        sys.exit("profile %s not found on host %s" % (profile, host))
    out = subprocess.run(["issues", "project", "list", "--json"],
                         capture_output=True, text=True, timeout=60).stdout
    projects = json.loads(out[out.index("["):])
    prefix = next((p["id"] for p in projects
                   if p["name"] == project or p["id"] == project), None)
    if not prefix:
        sys.exit("project %s not found in `issues project list`" % project)
    inc = [int(x) for x in args.include.split(",") if x.strip()]
    w = Watcher(args.mode, hub, Issues(project), host, profile, prefix,
                args.state_dir, args.max, inc)
    w.log("watching %s mode=%s host=%s profile=%s prefix=%s max=%d poll=%ds"
          % (project, args.mode, host, profile, prefix, w.max, args.poll))
    while True:
        w.tick()
        time.sleep(args.poll)


if __name__ == "__main__":
    main()
