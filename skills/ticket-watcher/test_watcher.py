import json
import os
import subprocess
import sys

import pytest

sys.path.insert(0, os.path.dirname(__file__))
import watcher as w  # noqa: E402

IDLE_BOX = "... ⏵⏵ auto mode on (shift+tab to cycle)  \x0f"
PERM = "Bash command\n  rm x\nDo you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel"


# ------------------------------------------------------- prompt detection

def test_permission_normal():
    assert w.is_permission_dialog(PERM)


def test_permission_space_stripped_padded():
    ctx = "Doyouwanttocreateshots.mjs?\n❯1.Yes\n2.No" + " " * 3000 + "Esc to cancel   \x0f"
    assert w.is_permission_dialog(ctx)


def test_question_menu_not_permission():
    ctx = "Do you want to pick?\n❯ 1. Yes\n  2. No\nEnter to select · ↑/↓ to navigate"
    assert not w.is_permission_dialog(ctx)


def test_idle_box_not_permission_even_with_old_prompt():
    assert not w.is_permission_dialog(PERM + "\n\n" + IDLE_BOX)
    assert w.is_idle_box(PERM + "\n\n" + IDLE_BOX)


def test_empty_not_permission():
    assert not w.is_permission_dialog("")
    assert not w.is_permission_dialog(None)


# ------------------------------------------------------------- fakes

class FakeIssues:
    def __init__(self):
        self.tickets = {}
        self.auth = False
        self.auth_get = False

    def set(self, n, state, blockers=()):
        bl = []
        for b in blockers:
            if isinstance(b, dict):
                bl.append(b)
            else:
                bl.append({"number": b[0], "state": b[1]})
        self.tickets[n] = {"number": n, "state": state, "blockers": bl}

    def list_state(self, state):
        if self.auth:
            raise w.AuthExpired()
        return [t for t in self.tickets.values() if t["state"] == state]

    def get(self, n):
        if self.auth or self.auth_get:
            raise w.AuthExpired()
        return self.tickets[n]


class FakeHub:
    def __init__(self):
        self.sess = {}
        self.created, self.sent, self.deleted = [], [], []
        self.n = 0

    def add(self, name, **kw):
        self.n += 1
        sid = "s%d" % self.n
        self.sess[sid] = dict(id=sid, name=name, state="running",
                              waiting_for_input=False, prompt_context="", **kw)
        return sid

    def sessions(self, host):
        return list(self.sess.values())

    def session(self, host, sid):
        return self.sess.get(sid)

    def create(self, host, profile, name, prompt):
        self.created.append((name, prompt))
        return {"id": self.add(name)}

    def send(self, host, sid, text):
        self.sent.append((sid, text))

    def delete(self, host, sid):
        self.deleted.append(sid)
        self.sess.pop(sid, None)


class Clock:
    t = 1000.0

    def __call__(self):
        return self.t


class FakePeek:
    """Stub for the websocket peek: screens by session id (default blank)."""

    def __init__(self):
        self.screens = {}
        self.calls = []
        self.unavailable = False

    def __call__(self, host, sid):
        self.calls.append(sid)
        if self.unavailable:
            raise w.PeekUnavailable()
        return self.screens.get(sid, "")


def make(tmp_path, mode="refine", **kw):
    iss, hub, clk, logs = FakeIssues(), FakeHub(), Clock(), []
    peek = FakePeek()

    def mk():
        return w.Watcher(mode, hub, iss, "mac", "p-claude", "PID",
                         str(tmp_path), clock=clk, log=logs.append,
                         peek=peek, **kw)
    mk.peek = peek
    return mk, iss, hub, clk, logs


# ------------------------------------------------------------- tick logic

def test_baseline_not_launched_and_new_launches_once(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    iss.set(1, "BACKLOG")
    wt = mk()
    wt.tick()
    assert hub.created == []
    iss.set(2, "BACKLOG")
    wt.tick()
    assert hub.created == [("PID-refine-2", "/refine 2")]
    mk().tick()  # restart reloads state
    assert len(hub.created) == 1


def test_include_queues_baseline(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, include=[1])
    iss.set(1, "BACKLOG")
    iss.set(2, "BACKLOG")
    mk().tick()
    assert hub.created == [("PID-refine-1", "/refine 1")]


def test_cap_queues_extras(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, max_sessions=2)
    wt = mk()
    wt.tick()
    for n in (1, 2, 3):
        iss.set(n, "BACKLOG")
    wt.tick()
    assert [c[1] for c in hub.created] == ["/refine 1", "/refine 2"]
    assert wt.s["queue"] == [3]


def test_lead_blocker_defers_launch(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, mode="lead")
    wt = mk()
    wt.tick()
    iss.set(5, "REFINED", blockers=[(9, "IN_PROGRESS")])
    wt.tick()
    assert hub.created == []
    iss.set(5, "REFINED", blockers=[(9, "CLOSED")])
    wt.tick()
    assert hub.created == [("PID-lead-5", "/lead 5")]


def test_refine_done_deletes_only_when_idle_or_after_10min(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    wt.tick()
    sid = wt.s["tracked"]["1"]["sid"]
    iss.set(1, "REFINED")
    wt.tick()
    assert hub.deleted == []
    hub.sess[sid].update(waiting_for_input=True, prompt_context=IDLE_BOX)
    wt.tick()
    assert hub.deleted == [sid]
    iss.set(2, "BACKLOG")
    wt.tick()
    sid2 = wt.s["tracked"]["2"]["sid"]
    iss.set(2, "REFINED")
    wt.tick()
    assert sid2 not in hub.deleted
    clk.t += 11 * 60
    wt.tick()
    assert sid2 in hub.deleted


def test_foreign_session_with_matching_name_untouched(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    foreign = hub.add("PID-refine-1")
    hub.sess[foreign].update(waiting_for_input=True, prompt_context=PERM)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    wt.tick()
    assert hub.created == []
    iss.set(1, "REFINED")
    wt.tick()
    assert hub.sent == [] and hub.deleted == []
    assert foreign in hub.sess


def test_permission_approved_rate_limited_and_human_logged_once(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    wt.tick()
    sid = wt.s["tracked"]["1"]["sid"]
    hub.sess[sid].update(waiting_for_input=True, prompt_context=PERM)
    wt.tick()
    wt.tick()
    assert hub.sent == [(sid, "\r")]
    clk.t += 21
    wt.tick()
    assert len(hub.sent) == 2
    hub.sess[sid]["prompt_context"] = "Pick one?\n❯ 1. Yes\nEnter to select"
    wt.tick()
    wt.tick()
    assert len(hub.sent) == 2
    assert sum("needs human" in m for m in logs) == 1


def test_human_wait_stops_counting_toward_cap_after_30min(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, max_sessions=1)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    wt.tick()
    sid = wt.s["tracked"]["1"]["sid"]
    hub.sess[sid].update(waiting_for_input=True,
                         prompt_context="Name?\n> \nEnter to select")
    iss.set(2, "BACKLOG")
    wt.tick()
    assert len(hub.created) == 1
    clk.t += 31 * 60
    wt.tick()
    assert len(hub.created) == 2


def test_lead_early_stop_relaunches_max_three(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, mode="lead")
    wt = mk()
    wt.tick()
    iss.set(5, "REFINED")
    for _ in range(6):
        wt.tick()
        for s in hub.sess.values():
            s["state"] = "stopped"
            mk.peek.screens[s["id"]] = "user@host:~/repo $"
        clk.t += 10
        wt.tick()
    assert len(hub.created) == 3
    assert wt.s["queue"] == []
    assert any("stopped early 3 times, giving up" in m for m in logs)


def test_auth_expired_logged_once(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()
    iss.auth = True
    wt.tick()
    wt.tick()
    auth = [m for m in logs if "AUTH EXPIRED" in m]
    assert len(auth) == 1
    assert auth[0] == 'AUTH EXPIRED: run "gh auth token | issues auth login --pat -"'


def test_idle_box_accept_edits_variant():
    ctx = "stuff\n⏵⏵ accept edits on (shift+tab to cycle)"
    assert w.is_idle_box(ctx) and not w.is_permission_dialog(PERM + "\n" + ctx)


def test_unwrap_session():
    assert w.unwrap_session({"session": {"id": "a"}}) == {"id": "a"}
    assert w.unwrap_session({"id": "a"}) == {"id": "a"}
    assert w.unwrap_session(None) is None


# ------------------------------------------------- idle box markers

@pytest.mark.parametrize("marker", [
    "auto mode on", "? for shortcuts", "accept edits on", "plan mode on",
    "bypass permissions on", "(shift+tab to cycle)"])
def test_idle_marker(marker):
    ctx = "output\n❯ \n⏵⏵ " + marker + "  \x0f"
    assert w.is_idle_box(ctx)
    assert w.is_idle_box(ctx.replace(" ", ""))  # whitespace-insensitive
    assert not w.is_idle_box(ctx + "\nEsc to cancel")
    assert not w.is_idle_box(ctx + "\nEnter to select")


def test_idle_marker_outside_300_chars_not_idle():
    ctx = "⏵⏵ auto mode on" + "x" * 400
    assert not w.is_idle_box(ctx)


def test_idle_footer_followed_by_suggestion_line():
    ctx = ("done\n❯ \n  ⏵⏵ accept edits on (shift+tab to cycle) · /tasks to "
           "see subagents split it into the three tickets")
    assert w.is_idle_box(ctx)
    assert not w.is_permission_dialog(PERM + "\n" + ctx)


# ------------------------------------------------- ANSI / variants

def test_strip_ansi_and_osc8():
    raw = ("\x1b[2K\x1b[1;32mDo you want\x1b[0m \x1b]8;id=7;http://x/y\x1b\\"
           "to\x1b]8;;\x1b\\ proceed?\x1b]0;title\x07\n\x1b[?25l❯ 1. Yes\n  2. No\n"
           "Esc to cancel")
    clean = w.strip_ansi(raw)
    assert "\x1b" not in clean and "http" not in clean
    assert w.is_permission_dialog(clean)


@pytest.mark.parametrize("why", [
    "Multiple directory changes in one command require approval for clarity",
    "Compound command contains cd with write operation - manual approval "
    "required to prevent path resolution bypass",
    "This command requires approval"])
def test_permission_variants(why):
    ctx = "Bash command\n  cd a && rm b\n%s\nDo you want to proceed?\n" \
          "❯ 1. Yes\n  2. Yes, and don't ask again\n  3. No\nEsc to cancel" % why
    assert w.is_permission_dialog(ctx)


def test_option3_switch_to_auto_mode_only_sends_enter(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    wt.tick()
    sid = wt.s["tracked"]["1"]["sid"]
    ctx = ("Do you want to proceed?\n❯ 1. Yes\n  2. Yes, allow all edits\n"
           "  3. Yes, and switch to auto mode\n  4. No\nEsc to cancel")
    hub.sess[sid].update(waiting_for_input=True, prompt_context=ctx)
    wt.tick()
    assert hub.sent == [(sid, "\r")]


# ------------------------------------------------- peek fallback

def _tracked(mk, iss, mode="refine", n=1):
    wt = mk()
    wt.tick()
    iss.set(n, "BACKLOG" if mode == "refine" else "REFINED")
    wt.tick()
    return wt, wt.s["tracked"][str(n)]["sid"]


def test_peek_fallback_approves_with_noise(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    mk.peek.screens[sid] = ("\x1b[1mDo you want to proceed?\x1b]8;id=1;http://x\x1b\\\n"
                            "❯ 1. Yes\n  2. No\nEsc to cancel")
    hub.sess[sid].update(waiting_for_input=True, prompt_context="")
    wt.tick()
    assert hub.sent == [(sid, "\r")]


def test_peek_fallback_human_only_when_waiting(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    mk.peek.screens[sid] = "Name?\n> \nEnter to select"
    hub.sess[sid].update(waiting_for_input=True, prompt_context="")
    wt.tick()
    assert sum("needs human" in m for m in logs) == 1 and hub.sent == []


def test_peek_unavailable_logged_once_no_crash(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    mk.peek.unavailable = True
    wt, sid = _tracked(mk, iss)
    hub.sess[sid].update(waiting_for_input=True, prompt_context="")
    wt.tick()
    wt.tick()
    assert sum("cannot see prompts for sessions with empty prompt_context" in m
               for m in logs) == 1
    assert not any("needs human" in m for m in logs) and hub.sent == []


def test_peek_cap_per_tick(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, max_sessions=12)
    wt = mk()
    wt.tick()
    for n in range(1, 13):
        iss.set(n, "BACKLOG")
    wt.tick()
    for s in hub.sess.values():
        s.update(waiting_for_input=True, prompt_context="")
    mk.peek.calls.clear()
    wt.tick()
    assert len(mk.peek.calls) == 10


def test_no_peek_when_prompt_context_present(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid].update(waiting_for_input=True, prompt_context=PERM)
    wt.tick()
    assert mk.peek.calls == []


# ------------------------------------------------- stopped handling

def test_refine_stopped_dead_screen_deleted(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = "stopped"
    mk.peek.screens[sid] = "user@host:~/repo $"
    wt.tick()
    assert hub.deleted == [sid] and "1" not in wt.s["tracked"]


def test_refine_error_deleted(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = "error"
    mk.peek.screens[sid] = "user@host:~/repo $"
    wt.tick()
    assert hub.deleted == [sid] and "1" not in wt.s["tracked"]


def test_stopped_but_alive_never_deleted_and_no_false_human(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = "stopped"
    mk.peek.screens[sid] = "⠋ Working… (esc to interrupt)"
    iss.set(1, "REFINED")  # done
    wt.tick()
    clk.t += 20 * 60
    wt.tick()
    assert hub.deleted == [] and "1" in wt.s["tracked"]
    assert not any("needs human" in m for m in logs)


def test_stopped_without_peek_not_deleted(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    mk.peek.unavailable = True
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = "stopped"
    wt.tick()
    assert hub.deleted == []


def test_stopped_alive_permission_approved(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = "stopped"
    mk.peek.screens[sid] = PERM
    wt.tick()
    assert hub.sent == [(sid, "\r")] and hub.deleted == []


def test_lead_stopped_beyond_window_logged_once_left_alone(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, mode="lead")
    wt, sid = _tracked(mk, iss, "lead", 5)
    clk.t += 300
    hub.sess[sid]["state"] = "stopped"
    mk.peek.screens[sid] = "⠋ Working"
    for _ in range(3):
        wt.tick()
    assert sum("stopped (unreliable), left alone" in m for m in logs) == 1
    assert hub.deleted == [] and "5" in wt.s["tracked"]


def test_lead_early_stop_alive_not_relaunched(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, mode="lead")
    wt, sid = _tracked(mk, iss, "lead", 5)
    hub.sess[sid]["state"] = "stopped"
    mk.peek.screens[sid] = "⠋ Working"
    clk.t += 10
    wt.tick()
    assert hub.deleted == [] and len(hub.created) == 1


# ------------------------------------------------- misc robustness

def test_idle_with_unsent_text_needs_human_not_deleted(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    iss.set(1, "REFINED")
    ctx = "──────\n❯ run the browser QA and then merge\n──────\n  ⏵⏵ auto mode on (shift+tab to cycle)"
    hub.sess[sid].update(waiting_for_input=True, prompt_context=ctx)
    wt.tick()
    wt.tick()
    assert hub.deleted == []
    assert sum("needs human: unsent text" in m for m in logs) == 1
    clk.t += 11 * 60
    wt.tick()
    assert hub.deleted == [sid]


def test_empty_input_box_idle_is_deleted(tmp_path):
    assert w.idle_input_text("──\n❯ \n──\n  ⏵⏵ auto mode on") == ""
    assert w.idle_input_text(PERM + "\n\n" + IDLE_BOX) == ""


def test_single_404_does_not_untrack(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    saved = hub.sess.pop(sid)
    wt.tick()
    assert "1" in wt.s["tracked"]
    hub.sess[sid] = saved
    wt.tick()
    hub.sess.pop(sid)
    wt.tick()
    wt.tick()
    assert "1" not in wt.s["tracked"]


def test_name_mismatch_never_touched(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid].update(name="someone-elses", waiting_for_input=True,
                         prompt_context=PERM)
    iss.set(1, "REFINED")
    wt.tick()
    assert hub.sent == [] and hub.deleted == [] and "1" not in wt.s["tracked"]


def test_launch_persisted_when_auth_fails_later_in_tick(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    iss.auth_get = True
    wt.tick()
    wt.tick()
    assert len(hub.created) == 1
    assert "1" in mk().s["tracked"]
    assert sum("AUTH EXPIRED" in m for m in logs) == 1


def test_one_launch_failure_does_not_abort_tick(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    iss.set(2, "BACKLOG")
    real = hub.create

    def create(host, profile, name, prompt):
        if name.endswith("-1"):
            raise RuntimeError("boom")
        return real(host, profile, name, prompt)
    hub.create = create
    wt.tick()
    assert [c[0] for c in hub.created] == ["PID-refine-2"]
    assert any("#1 launch error" in m for m in logs)


def test_service_error_isolated(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, max_sessions=3)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    iss.set(2, "BACKLOG")
    wt.tick()
    sid1 = wt.s["tracked"]["1"]["sid"]
    sid2 = wt.s["tracked"]["2"]["sid"]
    hub.sess[sid2].update(waiting_for_input=True, prompt_context=PERM)
    real = hub.session

    def session(host, sid):
        if sid == sid1:
            raise RuntimeError("boom")
        return real(host, sid)
    hub.session = session
    wt.tick()
    assert hub.sent == [(sid2, "\r")]


# ------------------------------------------------- blockers / baseline logs

def test_blocker_logged_once_and_on_change(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, mode="lead")
    wt = mk()
    wt.tick()
    blk = {"number": None, "state": "IN_PROGRESS", "id": "cid1", "title": "Fix X"}
    iss.set(5, "REFINED", blockers=[blk])
    for _ in range(3):
        wt.tick()
    msgs = [m for m in logs if "waiting on blockers" in m]
    assert len(msgs) == 1 and "Fix X" in msgs[0] and msgs[0].startswith("#5 ")
    iss.set(5, "REFINED", blockers=[blk, {"number": 9, "state": "OPEN"}])
    wt.tick()
    assert len([m for m in logs if "waiting on blockers" in m]) == 2


def test_cap_skip_logged_once(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, max_sessions=1)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    iss.set(2, "BACKLOG")
    for _ in range(3):
        wt.tick()
    assert sum("#2 queued: cap" in m for m in logs) == 1


def test_baseline_notice_and_include_all(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    iss.set(3, "BACKLOG")
    iss.set(4, "BACKLOG")
    mk().tick()
    assert any("2 existing BACKLOG tickets NOT launched; restart with "
               "--include 3,4" in m for m in logs)
    assert hub.created == []
    mk2, iss2, hub2, clk2, logs2 = make(tmp_path / "b", include_all=True)
    iss2.set(3, "BACKLOG")
    iss2.set(4, "BACKLOG")
    mk2().tick()
    assert len(hub2.created) == 2


# ------------------------------------------------- real-shape hub / issues

def test_wrapped_real_hub_response_through_tick(tmp_path):
    calls = []
    sess = {"id": "sx", "name": "PID-refine-2", "state": "running",
            "waiting_for_input": True, "prompt_context": PERM}

    class StubHub(w.Hub):
        def _req(self, method, path, body=None):
            calls.append((method, path, body))
            if method == "GET" and path.endswith("/sessions"):
                return {"sessions": []}
            if method == "POST" and path.endswith("/sessions"):
                return {"id": "sx"}
            if method == "GET":
                return {"session": sess}
            return {}

    iss, logs = FakeIssues(), []
    wt = w.Watcher("refine", StubHub("https://h.example/api/v1"), iss, "mac",
                   "p", "PID", str(tmp_path), log=logs.append)
    wt.tick()
    iss.set(2, "BACKLOG")
    wt.tick()
    assert ("POST", "/agents/mac/sessions/sx/input", {"text": "\r"}) in calls


def test_hub_url_validation_and_quoting():
    with pytest.raises(ValueError):
        w.Hub("ftp://x")
    with pytest.raises(ValueError):
        w.Hub("")
    paths = []

    class H(w.Hub):
        def _req(self, method, path, body=None):
            paths.append(path)
            return {}
    H("http://h/api/v1").session("a/b", "c d?")
    assert paths == ["/agents/a%2Fb/sessions/c%20d%3F"]


def _cp(stdout, rc=0, stderr=""):
    return subprocess.CompletedProcess([], rc, stdout, stderr)


def test_issues_pagination_and_spinner_prefix(monkeypatch):
    pages = []

    def node(n):
        return {"node": {"number": n, "state": "BACKLOG", "blockedBy": []}}

    def fake_run(cmd, **kw):
        pages.append(cmd)
        if "--after" in cmd:
            d = {"edges": [node(2)], "pageInfo": {"hasNextPage": False}}
        else:
            d = {"edges": [node(1)], "pageInfo": {"hasNextPage": True,
                                                 "endCursor": "c1"}}
        return _cp("⠋ Loading...\n" + json.dumps(d))
    monkeypatch.setattr(w.subprocess, "run", fake_run)
    out = w.Issues("proj").list_state("BACKLOG")
    assert [t["number"] for t in out] == [1, 2]
    assert pages[1][pages[1].index("--after") + 1] == "c1"


def test_issues_auth_and_errors(monkeypatch):
    monkeypatch.setattr(w.subprocess, "run",
                        lambda *a, **k: _cp("", 1, "Authentication required"))
    with pytest.raises(w.AuthExpired):
        w.issues_json(["project", "list", "--json"], opener="[")
    monkeypatch.setattr(w.subprocess, "run", lambda *a, **k: _cp("", 2, "bad"))
    with pytest.raises(w.IssuesError):
        w.issues_json(["x"])
    monkeypatch.setattr(w.subprocess, "run", lambda *a, **k: _cp("⠋ spin\n"))
    with pytest.raises(w.IssuesError):
        w.issues_json(["x"])
    monkeypatch.setattr(w.subprocess, "run", lambda *a, **k: _cp("[oops"))
    with pytest.raises(w.IssuesError):
        w.issues_json(["x"], opener="[")


def test_project_list_parses_from_first_bracket(monkeypatch):
    monkeypatch.setattr(w.subprocess, "run", lambda *a, **k: _cp(
        '⠙ {loading}\n[{"id": "c1", "name": "p"}]'))
    assert w.issues_json(["project", "list", "--json"], opener="[") == \
        [{"id": "c1", "name": "p"}]


# ------------------------------------------------- CLAUDE.md / host

def test_claude_md_last_block_wins(tmp_path):
    p = tmp_path / "CLAUDE.md"
    p.write_text("# X\n\n## Project Integration\n\n```markdown\n"
                 "## Ticket Provider\nprovider: github\n"
                 "project_id: <name>\n```\n\n"
                 "### Ticket Provider\nprovider: nope\n\n"
                 "## Ticket Provider\nprovider: issues-api\n"
                 "api_url: http://x\nproject_id: claude-cadence\n")
    assert w.read_claude_md_project(str(p)) == ("issues-api", "claude-cadence")
    p.write_text("# nothing\n")
    assert w.read_claude_md_project(str(p)) == (None, None)


class HostHub:
    def __init__(self, agents):
        self._agents = agents

    def all_sessions(self):
        return [{"agent_name": "mac", "sessions": [{"id": "me"}]},
                {"agent_name": "box", "sessions": [{"id": "other"}]}]

    def agents(self):
        return self._agents


def test_resolve_host(monkeypatch):
    agents = [{"name": "mac", "online": True, "profiles": {"p": {}}},
              {"name": "box", "online": True, "profiles": {"p": {}, "q": {}}}]
    hub = HostHub(agents)
    monkeypatch.delenv("AGENTD_SESSION_ID", raising=False)
    assert w.resolve_host(hub, "p", "explicit") == "explicit"
    with pytest.raises(SystemExit):
        w.resolve_host(hub, "p", None)
    assert w.resolve_host(hub, "q", None) == "box"
    monkeypatch.setenv("AGENTD_SESSION_ID", "me")
    assert w.resolve_host(hub, "p", None) == "mac"
    monkeypatch.delenv("AGENTD_SESSION_ID")
    agents[1]["online"] = False
    assert w.resolve_host(HostHub(agents), None, None) == "mac"


def test_state_dir_private(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path / "newdir")
    mk().tick()
    assert os.stat(str(tmp_path / "newdir")).st_mode & 0o777 == 0o700


# ------------------------------------------------- review-finding fixes

def test_screen_is_dead_blank_is_unknown():
    assert not w.screen_is_dead("")
    assert not w.screen_is_dead("  \n ")
    assert w.screen_is_dead("user@host:~/repo $")


@pytest.mark.parametrize("mode", ["refine", "lead"])
@pytest.mark.parametrize("blank", ["", None, "boom"])
def test_blank_or_failed_peek_never_deletes_or_relaunches(tmp_path, mode, blank):
    mk, iss, hub, clk, logs = make(tmp_path, mode=mode)
    wt, sid = _tracked(mk, iss, mode, 5)
    key = "5"
    hub.sess[sid]["state"] = "stopped"
    if blank == "boom":
        def boom(h, s):
            raise OSError("boom")
        wt.peek = boom
    elif blank is None:
        wt.peek = None
    else:
        mk.peek.screens[sid] = blank
    clk.t += 10
    wt.tick()
    wt.tick()
    assert hub.deleted == [] and key in wt.s["tracked"]
    assert len(hub.created) == 1


@pytest.mark.parametrize("state", ["stopped", "error"])
@pytest.mark.parametrize("blank", ["", None])
def test_done_stopped_blank_peek_never_deleted(tmp_path, state, blank):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = state
    hub.sess[sid]["prompt_context"] = IDLE_BOX  # stale hub ctx must be ignored
    hub.sess[sid]["waiting_for_input"] = True
    if blank is None:
        wt.peek = None
    iss.set(1, "REFINED")
    wt.tick()
    clk.t += 20 * 60
    wt.tick()
    assert hub.deleted == [] and "1" in wt.s["tracked"]


def test_refine_error_without_peek_not_deleted(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    mk.peek.unavailable = True
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = "error"
    wt.tick()
    assert hub.deleted == [] and "1" in wt.s["tracked"]


def test_stopped_stale_hub_prompt_not_approved_without_peek(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid].update(state="stopped", waiting_for_input=True,
                         prompt_context=PERM)
    wt.peek = None
    wt.tick()
    assert hub.sent == []


def test_stale_dialog_followed_by_working_screen_not_approved(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = "stopped"
    mk.peek.screens[sid] = PERM + "\n\n⠋ Working… (esc to interrupt)"
    wt.tick()
    assert hub.sent == []
    hub.sess[sid].update(state="running", waiting_for_input=True,
                         prompt_context="")
    wt.tick()
    assert hub.sent == []


def test_dialog_at_tail():
    assert w.dialog_at_tail(PERM)
    assert w.dialog_at_tail("Do you want to x?\n❯ 1. Yes\n  2. No")
    assert not w.dialog_at_tail(PERM + "\nworking")


def test_auth_expired_in_done_check_keeps_approving(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, max_sessions=5)
    wt = mk()
    wt.tick()
    iss.set(1, "BACKLOG")
    iss.set(2, "BACKLOG")
    wt.tick()
    sids = [wt.s["tracked"][k]["sid"] for k in ("1", "2")]
    for sid in sids:
        hub.sess[sid].update(waiting_for_input=True, prompt_context=PERM)
    iss.auth_get = True
    wt.tick()
    wt.tick()
    assert sorted(x[0] for x in hub.sent) == sorted(sids)
    assert sum("AUTH EXPIRED" in m for m in logs) == 1


def test_tick_error_logged_once(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()

    def bad(state):
        raise RuntimeError("x")
    iss.list_state = bad
    wt.tick()
    wt.tick()
    assert sum("tick error" in m for m in logs) == 1


def test_no_websockets_logs_704_workaround_disabled_once(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, mode="lead")
    mk.peek.unavailable = True
    wt, sid = _tracked(mk, iss, "lead", 5)
    hub.sess[sid]["state"] = "stopped"
    wt.tick()
    wt.tick()
    assert sum("#704" in m and "disabled" in m for m in logs) == 1


def test_drop_checks_before_cap(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, mode="lead", max_sessions=1)
    wt = mk()
    wt.tick()
    iss.set(1, "REFINED")
    wt.tick()  # tracked, cap full
    iss.set(2, "REFINED")
    wt.tick()
    assert wt.s["queue"] == [2]
    del iss.tickets[2]  # left REFINED while capped
    wt.tick()
    assert wt.s["queue"] == []
    assert any("#2 left REFINED" in m for m in logs)


def test_stuck_done_stopped_session_logged_and_uncounted(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path, max_sessions=1)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid]["state"] = "stopped"
    mk.peek.screens[sid] = "⠋ Working…"
    iss.set(1, "REFINED")
    wt.tick()
    clk.t += 11 * 60
    wt.tick()
    wt.tick()
    assert sum("human cleanup needed" in m for m in logs) == 1
    assert wt._counted() == 1
    clk.t += 31 * 60
    assert wt._counted() == 0


def test_repo_name_empty_exits(monkeypatch):
    class R:
        stdout = ""
    monkeypatch.setattr(w.subprocess, "run", lambda *a, **k: R())
    with pytest.raises(SystemExit):
        w.repo_name()


# ------------------------------------------------- peek_screen / cmd_peek

def _stub_ws(monkeypatch, msgs, urls):
    class Conn:
        def __enter__(self):
            return self

        def __exit__(self, *a):
            return False

        def recv(self, timeout=None):
            if not msgs:
                raise ConnectionError("closed")
            return msgs.pop(0)

    def connect(url, **kw):
        urls.append((url, kw))
        return Conn()
    import types
    client = types.ModuleType("websockets.sync.client")
    client.connect = connect
    sync = types.ModuleType("websockets.sync")
    sync.client = client
    top = types.ModuleType("websockets")
    top.sync = sync
    monkeypatch.setitem(sys.modules, "websockets", top)
    monkeypatch.setitem(sys.modules, "websockets.sync", sync)
    monkeypatch.setitem(sys.modules, "websockets.sync.client", client)


def test_peek_screen_collects_screen_frames(monkeypatch):
    urls = []
    _stub_ws(monkeypatch, ["0hello ", "1ignored", b"0world", "2x"], urls)
    out = w.peek_screen("https://hub.example/api/v1", "mac", "s 1")
    assert out == "hello world"
    assert urls[0][0] == "wss://hub.example/ws/terminal/mac/s%201"
    assert urls[0][1]["subprotocols"] == ["tty"]


def test_peek_screen_unavailable(monkeypatch):
    monkeypatch.setitem(sys.modules, "websockets.sync.client", None)
    with pytest.raises(w.PeekUnavailable):
        w.peek_screen("http://h/api/v1", "mac", "s1")


def test_peek_screen_blank_when_no_frames(monkeypatch):
    _stub_ws(monkeypatch, [], [])
    assert w.peek_screen("http://h/api/v1", "mac", "s1") == ""


class _Args:
    session = "s1"
    host = None
    hub = "http://h/api/v1"


def test_cmd_peek_prints_stripped(monkeypatch, capsys):
    monkeypatch.setattr(w, "find_session_host", lambda hub, sid: "mac")
    got = []
    monkeypatch.setattr(w, "peek_screen",
                        lambda url, host, sid: got.append((url, host, sid))
                        or "\x1b[1mhi\x1b[0m")
    w.cmd_peek(_Args())
    assert capsys.readouterr().out == "hi"
    assert got == [("http://h/api/v1", "mac", "s1")]


def test_cmd_peek_unavailable_exits(monkeypatch):
    monkeypatch.setattr(w, "find_session_host", lambda hub, sid: "mac")

    def raiser(*a):
        raise w.PeekUnavailable()
    monkeypatch.setattr(w, "peek_screen", raiser)
    with pytest.raises(SystemExit) as e:
        w.cmd_peek(_Args())
    assert "websockets" in str(e.value)


def test_cmd_peek_bad_url_exits(monkeypatch):
    a = _Args()
    a.hub = "nope"
    with pytest.raises(SystemExit):
        w.cmd_peek(a)


# ------------------------------------- completion line + prefilled suggestion

# Real tails from #713 / #714 (hub-flattened, spaces partly stripped).
DONE_TAILS = [
    "… ✻ Brewed for 21s · done 1:51 AM ❯ /refine 712",
    "… ✻ Churned for 12s· done 1:53 AM ❯ /lead 714",
]


@pytest.mark.parametrize("ctx", DONE_TAILS)
def test_done_line_with_prefilled_suggestion_is_idle(ctx):
    assert w.is_idle_box(ctx)
    assert not w.is_permission_dialog(ctx)
    assert not w.is_permission_dialog(PERM + "\n" + ctx)


@pytest.mark.parametrize("ctx", DONE_TAILS)
def test_done_line_followed_by_menu_or_dialog_not_idle(ctx):
    assert not w.is_idle_box(ctx + "\nEnter to select · ↑/↓ to navigate")
    assert not w.is_idle_box(ctx + "\nEsc to cancel")
    assert not w.is_idle_box(ctx + "\n" + PERM)
    assert w.is_permission_dialog(ctx + "\n" + PERM)


def test_done_line_without_suggestion_not_idle():
    assert not w.is_idle_box("… ✻ Brewed for 21s · done 1:51 AM")
    assert not w.is_idle_box("✻ Brewed for 21s · done 1:51 AM\nmore output")


def test_done_line_multi_unit_duration():
    assert w.is_idle_box("x\n✻ Cooked for 1m 5s · done 13:02 ❯ /lead 9")


@pytest.mark.parametrize("ctx", [
    "✻ Sautéed for 5s · done 1:51 AM ❯ /x",            # accented verb
    "✻ Baked for 1h 2m 3s · done 1:51 pm ❯ /lead 3",   # hours, lowercase pm
    "✻ Baked for 1d 2h · done 9:05 ❯ /lead 3",         # days, no AM/PM
    "✻ Baked for 3s · done 9:05 AM\n────────\n❯ /lead 3",  # box border
])
def test_done_line_variants_idle(ctx):
    assert w.is_idle_box(ctx)


def test_done_line_followed_by_numbered_menu_not_idle():
    ctx = "✻ Baked for 3s · done 1:51 AM ❯ 1. Yes 2. No"
    assert not w.is_idle_box(ctx)


def test_done_line_menu_marker_before_prompt_not_idle():
    ctx = "✻ Baked for 3s · done 1:51 AM\n☐ Pick one\n❯ 1. A\n  2. B"
    assert not w.is_idle_box(ctx)


def test_stale_done_line_then_more_output_not_idle():
    ctx = ("✻ Baked for 3s · done 1:51 AM ❯ /lead 3\n"
           "⏺ Running more work…\n✶ Thinking… (esc to interrupt)")
    assert not w.is_idle_box(ctx)


def test_footer_path_takes_precedence_over_done_line():
    ctx = "✻ Baked for 3s · done 1:51 AM\n❯ \n⏵⏵ auto mode on"
    assert w.is_idle_box(ctx)
    assert not w.is_idle_box(ctx + "\nEsc to cancel")
# ------------------------------------------------------------- network down

NET_ERR = ("issues ticket failed: - Fetching tickets...\n"
           "✖ Failed to list tickets\nError: fetch failed\n")


def _net_watcher(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()
    wt.tick()  # baseline while healthy
    real = iss.list_state
    state = {"down": False, "n": 0}

    def list_state(s):
        if state["down"]:
            state["n"] += 1
            # vary the text per tick, like a spinner frame would
            raise w.IssuesError(NET_ERR + " " * state["n"])
        return real(s)
    iss.list_state = list_state
    return wt, state, logs


def test_network_down_logged_once_after_three_ticks(tmp_path):
    wt, state, logs = _net_watcher(tmp_path)
    state["down"] = True
    wt.tick()
    wt.tick()
    assert not any("NETWORK DOWN" in m for m in logs)
    for _ in range(5):
        wt.tick()
    assert sum(m.startswith("NETWORK DOWN") for m in logs) == 1
    assert sum("tick error" in m for m in logs) == 1


def test_network_restored_logged_once_and_rearms(tmp_path):
    wt, state, logs = _net_watcher(tmp_path)
    state["down"] = True
    for _ in range(3):
        wt.tick()
    state["down"] = False
    wt.tick()
    wt.tick()
    assert sum(m == "network restored" for m in logs) == 1
    # a second outage is reported again
    state["down"] = True
    for _ in range(3):
        wt.tick()
    assert sum(m.startswith("NETWORK DOWN") for m in logs) == 2
    assert sum("tick error" in m for m in logs) == 2


def test_short_network_blip_not_reported(tmp_path):
    wt, state, logs = _net_watcher(tmp_path)
    state["down"] = True
    wt.tick()
    wt.tick()
    state["down"] = False
    wt.tick()
    state["down"] = True
    wt.tick()
    wt.tick()
    assert not any("NETWORK DOWN" in m or "restored" in m for m in logs)


def test_non_network_error_not_network_down(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()

    def bad(state):
        raise RuntimeError("x")
    iss.list_state = bad
    for _ in range(5):
        wt.tick()
    assert not any("NETWORK DOWN" in m for m in logs)


def test_hub_network_error_in_service_counts(tmp_path):
    import urllib.error
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)

    def boom(*a, **k):
        raise urllib.error.URLError(ConnectionRefusedError(61, "refused"))
    hub.session = boom
    hub.sessions = boom
    for _ in range(3):
        wt.tick()
    assert sum(m.startswith("NETWORK DOWN") for m in logs) == 1


@pytest.mark.parametrize("e,net", [
    (w.IssuesError(NET_ERR), True),
    (w.IssuesError("issues ticket: Command timed out after 60 seconds"), True),
    (ConnectionRefusedError(), True),
    (RuntimeError("ECONNREFUSED 127.0.0.1:443"), True),
    (RuntimeError("KeyError 'state'"), False),
    (w.IssuesError("bad JSON from `issues ticket`: x"), False),
])
def test_is_network_error(e, net):
    assert w.is_network_error(e) is net


def test_failed_non_network_tick_does_not_restore(tmp_path):
    wt, state, logs = _net_watcher(tmp_path)
    state["down"] = True
    for _ in range(3):
        wt.tick()
    state["down"] = False
    real = wt.issues.list_state

    def bad(s):
        raise RuntimeError("x")
    wt.issues.list_state = bad
    wt.tick()
    assert not any(m == "network restored" for m in logs)
    wt.issues.list_state = real
    wt.tick()
    assert sum(m == "network restored" for m in logs) == 1


def test_peek_timeouts_do_not_mark_network_down(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt, sid = _tracked(mk, iss)
    hub.sess[sid].update(waiting_for_input=True, prompt_context="")

    def slow(host, s):
        raise TimeoutError("timed out during opening handshake")
    wt.peek = slow
    for _ in range(4):
        wt.tick()
    assert not any("NETWORK DOWN" in m for m in logs)


def test_timed_out_word_alone_not_network():
    assert not w.is_network_error(RuntimeError("ticket 'job timed out' bad"))
