import os
import sys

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

    def set(self, n, state, blockers=()):
        self.tickets[n] = {"number": n, "state": state,
                           "blockers": [{"number": b, "state": s} for b, s in blockers]}

    def list_state(self, state):
        if self.auth:
            raise w.AuthExpired()
        return [t for t in self.tickets.values() if t["state"] == state]

    def get(self, n):
        if self.auth:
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


def make(tmp_path, mode="refine", **kw):
    iss, hub, clk, logs = FakeIssues(), FakeHub(), Clock(), []

    def mk():
        return w.Watcher(mode, hub, iss, "mac", "p-claude", "PID",
                         str(tmp_path), clock=clk, log=logs.append, **kw)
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
        clk.t += 10
        wt.tick()
    assert len(hub.created) == 3


def test_auth_expired_logged_once(tmp_path):
    mk, iss, hub, clk, logs = make(tmp_path)
    wt = mk()
    iss.auth = True
    wt.tick()
    wt.tick()
    auth = [m for m in logs if "AUTH EXPIRED" in m]
    assert len(auth) == 1 and "issues auth login" in auth[0]


def test_idle_box_accept_edits_variant():
    ctx = "stuff\n⏵⏵ accept edits on (shift+tab to cycle)"
    assert w.is_idle_box(ctx) and not w.is_permission_dialog(PERM + "\n" + ctx)


def test_unwrap_session():
    assert w.unwrap_session({"session": {"id": "a"}}) == {"id": "a"}
    assert w.unwrap_session({"id": "a"}) == {"id": "a"}
    assert w.unwrap_session(None) is None
