#!/usr/bin/env python3
"""Ticket watcher: launch agentd sessions for new cadence tickets.

  --mode refine : ticket becomes BACKLOG -> session runs `/refine N`
  --mode lead   : ticket becomes REFINED -> session runs `/lead N`

Also auto-approves Claude *permission* prompts in sessions it launched.
Python 3 stdlib only (optional `websockets` for `peek`).
"""
import argparse
import codecs
import collections
import datetime
import hashlib
import ipaddress
import itertools
import json
import os
import re
import shlex
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

# ---------------------------------------------------------------- detection

_JUNK = "".join(chr(c) for c in range(32) if c not in (10, 13)) + " \xa0\r\n"


def _clean_tail(ctx):
    return ctx.rstrip(_JUNK)


# "✻ Brewed for 1m 21s · done 1:51 AM" with whitespace removed, lowercased.
_DONE_LINE = re.compile(
    r"✻[^\W\d_]+for(?:\d+[dhms])+·?done\d{1,2}:\d{2}(?:am|pm)?")
# A background-agent notice printed after the turn finished, flattened like
# _DONE_LINE: '⏺ Agent "Refine ticket #776" finished · 32s' (#781).
_AGENT_NOTICE = re.compile(
    r'⏺agent"[^"]*"(?:finished|completed)(?:·[^❯⏺"]*)?')


def is_idle_box(ctx):
    """True when the screen ends at Claude's input box: a footer hint is
    present (possibly followed by a prompt-suggestion line), or a finished
    turn's completion line is followed only by a prefilled `❯ <suggestion>`
    with no footer at all (background-agent "finished" notices may sit
    between the two)."""
    flat = re.sub(r"\s+", "", _clean_tail(ctx)[-300:]).lower()
    markers = ("automodeon", "?forshortcuts", "accepteditson", "planmodeon",
               "bypasspermissionson", "(shift+tabtocycle)")
    i = max(flat.rfind(m) for m in markers)
    if i < 0:
        done = list(_DONE_LINE.finditer(flat))
        if not done:
            return False
        rest = flat[done[-1].end():].lstrip("─│")
        m = _AGENT_NOTICE.match(rest)
        while m:
            rest = rest[m.end():].lstrip("─│")
            m = _AGENT_NOTICE.match(rest)
        # A prefilled suggestion, not a numbered menu/dialog option.
        if not rest.startswith("❯") or re.match(r"❯\d+\.", rest):
            return False
        # Stale done line: more output/activity followed the suggestion.
        if any(k in rest[1:] for k in ("❯", "⏺", "esctointerrupt")):
            return False
        # A live spinner must not hide in a skipped notice's tail.
        if "esctointerrupt" in flat[done[-1].end():]:
            return False
        i = done[-1].start()
    return not any(k in flat[i:] for k in ("entertoselect", "esctocancel"))


_ANSI = re.compile(
    r"\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)"      # OSC (incl. OSC-8 hyperlinks)
    r"|\x1b\][^\x07\x1b]*$"                      # unterminated trailing OSC
    r"|\x1b\[[0-9;?<>=!]*[ -/]*[@-~]"             # CSI
    r"|\x1b[()][A-Za-z0-9]|\x1b[=>78MDEHc]", re.M)


def strip_ansi(text):
    """Remove ANSI CSI and OSC (incl. OSC-8) sequences from a peeked screen."""
    return _ANSI.sub("", text or "").replace("\x07", "")


# Claude's prompt suggestion ("ghost" text) is drawn dim (SGR 2) right after
# the input marker, e.g. '❯\xa0\x1b[2mkeep monitoring...\x1b[22m'. Drop it
# before ANSI is stripped so it is never read as unsent human text.
_GHOST = re.compile(
    r"([❯>][ \t\xa0]*(?:\x1b\[[0-9;]*m)*)\x1b\[2m[^\x1b\r\n]*")


def drop_ghost(text):
    """Remove dim prompt-suggestion text that follows the input marker."""
    return _GHOST.sub(r"\1", text or "")


_FOOTER = re.compile(
    r"auto\s*mode\s*on|\?\s*for\s*shortcuts|accept\s*edits\s*on|"
    r"plan\s*mode\s*on|bypass\s*permissions\s*on|\(shift\+tab\s*to\s*cycle\)",
    re.I)
_AUTO_ON = re.compile(r"auto\s*mode\s*on", re.I)
_INPUT_LINE = re.compile(r"^[ \t]*[❯>][ \t\xa0]?(.*)$", re.M)
# agy's placeholder in an empty input box after a mode change or an `-i`
# turn (#831): `Auto mode: edits & safe commands auto-approved (shift+tab to
# cycle)`. It is drawn grey, not dim, so drop_ghost keeps it.
_AGY_MODE_HINT = re.compile(
    r"(?:auto|plan|accept-edits|default) mode: [^\n]*"
    r"\(shift\+tab to cycle\)", re.I)


def idle_input_text(ctx):
    """Unsent text sitting in the input box of an idle screen ('' if none)."""
    # TUIs redraw with CR + cursor moves; a bare CR starts a new screen line.
    t = _clean_tail(ctx or "").replace("\r\n", "\n").replace("\r", "\n")[-600:]
    ms = list(_FOOTER.finditer(t))
    if not ms:
        return ""
    lines = _INPUT_LINE.findall(t[:ms[-1].start()])
    if not lines:
        return ""
    txt = lines[-1].strip(" \t\xa0─│")
    if not txt or txt.startswith('Try "') or re.match(r"\d+\.\s", txt) \
            or _AGY_MODE_HINT.fullmatch(txt):
        return ""
    return txt


def is_workflow_suggestion(text, n):
    """Input-box text that is exactly the next workflow command for ticket
    `n` (`/lead N`, `/refine N`, optionally `cadence:`-prefixed). Claude
    proposes it as its prompt suggestion when a watcher-launched turn ends.
    The hub context is ANSI-stripped and a peek may carry no redraw (#781),
    so the dim styling cannot always be checked: such text is treated as a
    suggestion, never as unsent human text."""
    return bool(re.fullmatch(r"/(?:cadence:)?(?:lead|refine)\s+#?%d" % n,
                             (text or "").strip(" \t\xa0"), re.I))


def _has_input_box(ctx):
    """The idle screen shows a readable input line followed by the footer."""
    t = _clean_tail(ctx or "").replace("\r\n", "\n").replace("\r", "\n")[-600:]
    ms = list(_FOOTER.finditer(t))
    return bool(ms) and bool(_INPUT_LINE.search(t[:ms[-1].start()]))


def screen_is_dead(screen):
    """Peeked screen positively shows a shell prompt (session really gone).
    A blank screen is UNKNOWN (quiet live session / no frames), never dead."""
    t = strip_ansi(screen).strip()
    if not t:
        return False
    if is_idle_box(t):
        return False
    last = t.splitlines()[-1].strip()
    return bool(re.search(r"[@:~/]", last)) and len(last) < 200 \
        and last[-1] in "$%#"


_CLAUDE_UI = ("\u276f", "forshortcuts", "esctointerrupt", "automodeon",
              "accepteditson", "planmodeon", "bypasspermissionson",
              "doyouwantto", "entertoselect", "\u256d", "\u2570", "\u2500",
              "\u2502")
_EXIT_CUE = ("resumethissessionwith", "claude--resume", "claude-r")
_PROMPT_LINE = re.compile(
    r"^(?:\([^)\s]*\)\s*)?\[?[\w.-]+@[\w.-]+(?::|\s)[^\s]*\]?\s?[$%#]$"
    r"|^(?:\([^)\s]*\)\s*)?[~/][^\s]*\s?[$%#]$")


def _has_claude_ui(lines):
    flat = re.sub(r"\s+", "", "".join(lines)).lower()
    return any(m in flat for m in _CLAUDE_UI)


def screen_is_shell_prompt(screen):
    """True only when a session's screen positively shows a shell, for
    deleting a session the watcher did not launch. Stricter than
    screen_is_dead and independent of is_idle_box (which also matches
    Claude's last frame left above a shell after exit).

    - the last line looks like a prompt (`user@host:path$`, `user@host dir
      %`, `[user@host dir]$`, `~/path $`);
    - neither it nor the line above holds Claude UI (incl. the input box
      rules), so a PS1-style statusline under a live input box is rejected;
    - and either Claude's exit cue ("Resume this session with" / `claude
      --resume`) is in the last 6 lines, or the last 3 lines hold no
      Claude UI at all."""
    t = strip_ansi(screen or "").replace("\r\n", "\n").strip()
    lines = [x for x in t.splitlines() if x.strip()]
    if not lines or not _PROMPT_LINE.match(lines[-1].strip()):
        return False
    if _has_claude_ui(lines[-2:]):
        return False
    tail = re.sub(r"\s+", "", "".join(lines[-6:-1])).lower()
    return any(c in tail for c in _EXIT_CUE) or not _has_claude_ui(lines[-3:])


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


def dialog_at_tail(ctx):
    """True when a permission dialog is the LAST thing on the screen (nothing
    after 'Esc to cancel' / the options list), so it is not a stale one."""
    t = _clean_tail(ctx or "")
    flat = re.sub(r"\s+", "", t).lower()
    j = flat.rfind("esctocancel")
    if j >= 0:
        return flat[j + len("esctocancel"):] == ""
    lines = [x for x in t.splitlines() if x.strip()]
    return bool(lines) and bool(re.match(r"^[\s❯>]*\d+\.", lines[-1]))


# `/lead` ends its turn with this marker when Claude Code's auto-mode safety
# check denied (or gave no verdict on) a Write/Edit (#736).
# The line must start the message: `⏺ ` (or `● `) or at most 2 spaces, so an
# indented example (e.g. a `cat` of the docs) does not match.
_BLOCKED = re.compile(
    r"^(?:[⏺●][ \t\xa0]+|[ \xa0]{0,2})BLOCKED-BY-PERMISSION:[ \t\xa0]*(.*)$")
_BLOCKED_TAIL = 40  # lines; an earlier mention scrolled up does not count
_BLOCKED_MAX = 300  # chars of the file list kept/logged
# Lines that start Claude's input box / footer / done-line area.
_BOX_START = ("❯", ">", "─", "│", "╭", "╰", "✻", "⏵")
_WRAP_STOP = _BOX_START + ("⏺", "●", "⎿")
_PATH = re.compile(r"^[\w./@+~-]+$")


def blocked_files(ctx):
    """The file list of a `BLOCKED-BY-PERMISSION: <files>` line that is the
    session's final output: within the last 40 screen lines and followed
    only by wrapped continuation lines, blank lines, and then the input box,
    footer or done-line. A marker followed by any other output is stale (the
    lead moved on) and does not count. Only path-like comma-separated entries
    are kept (whitespace collapsed, max 300 chars); none left (empty,
    `<files>`, prose) means None."""
    t = _clean_tail(ctx or "").replace("\r\n", "\n").replace("\r", "\n")
    lines = t.split("\n")[-_BLOCKED_TAIL:]
    for i in range(len(lines) - 1, -1, -1):
        m = _BLOCKED.match(lines[i])
        if not m:
            continue
        parts = [m.group(1)]
        j = i + 1
        while j < len(lines):  # a long list wraps onto indented lines
            s = lines[j].strip(" \t\xa0")
            if not s or s.startswith(_WRAP_STOP) or _FOOTER.search(s):
                break
            parts.append(s)
            j += 1
        # Only blank lines may sit between the list and the input box area.
        rest = [x.strip(" \t\xa0") for x in lines[j:]]
        nxt = next((x for x in rest if x), None)
        if nxt is not None and not (nxt.startswith(_BOX_START)
                                    or _FOOTER.search(nxt)):
            return None
        # Any later assistant output (e.g. after a human `> continue`)
        # means the lead moved on.
        if any(x.startswith(("⏺", "●")) for x in rest):
            return None
        joined = " ".join(" ".join(parts).split())
        entries = [e.strip() for e in joined.split(",")]
        good = [e for e in entries if _PATH.match(e)]
        if not good:
            return None
        return ", ".join(good)[:_BLOCKED_MAX]


# Sensitive permission prompts are HELD for a human, never approved (#725).
# Matched (case-sensitively) against the dialog body returned by
# prompt_dialog() (and its joins of hard-wrapped lines): the command/file
# shown and the question line, never the PreToolUse hook hint ("...
# settings.json to update hooks"). Command patterns match a command word
# (`_cmd`; `_cmdpos` for words common in prose) and flags as whole tokens
# (`(?<!\S)`). Code-execution config paths (hooks, MCP, shell rc, CI
# workflows) are held when a Bash command writes them and in any file
# edit/create dialog; `.ssh` and the settings files on any mention. Body
# lines are capped at MAX_LINE_LEN chars so matching time stays bounded; a
# capped dialog is held. Best effort: a deny-list on screen text cannot see
# through quoting, variables or scripts.
#
# Matching time: the dialog text is ONE whitespace-joined line (up to 60
# lines of MAX_LINE_LEN chars). Every pattern starts with a literal, so
# `re` finds candidate starts with its fast prefix search (a leading
# lookbehind made it test every position, ~100x slower); the
# start-of-word check is a lookbehind placed after the literal.
#
# The rest of a simple command is scanned by _run(word): chars that are not
# a command separator (`|;&`; the `\n` in the stop sets never fires, since
# the text and joins are single lines: line breaks are NOT separators, as a
# terminal wrap is indistinguishable from one and could hide a flag), one
# run per lookahead (two in sequence was cubic),
# with no length cap (a cap lost flags at the end of long or wrapped
# commands). A run stops where the same command word starts again
# (`rm -r x rm -f`, `x/rm`, a bare `git` argument): exactly where the regex
# will start its next attempt, so each char is scanned from one start only
# and "rm -r rm -r ..." stays linear. The stop drops nothing: a pattern
# needing a single thing after the word finds it from the last start
# before it. A pattern needing two things (`rm` -r and -f, `git` push and
# -f) has a branch per order in _pairs(): the first need must be found
# before the stop; the second before it, or past up to _HOPS more stops,
# and reaching the stop after the last hop is enough (fail closed). From
# the last start before the earlier of the two needles, that holds
# whenever the unstopped scan would match. No alternation inside a repeat
# may let two branches match the same char (see _run, _WRAP): that made a
# failing match exponential.
MAX_LINE_LEN = 1000  # chars of one dialog line matched; longer is held
# Stops a second need may look past before failing closed: a commit message
# naming `git` again ("git commit -m 'push the git fix'") is not held.
_HOPS = 3
# A path that is the whole name, or a directory followed by "/...".
_DIR = r"(?:/|(?![\w.-]))"


def _cmd(word):
    """Literal `word` at the start of a command word: not preceded by
    [\\w.-], so after a separator, a space or a path ("/usr/bin/sudo")."""
    return r"%s(?<![\w.-]%s)" % (re.escape(word), "." * len(word))


def _path(name):
    """Literal `name` (".ssh", ".mcp.json") at the start of a path
    component ("~/.ssh", "x/.bashrc"), not inside a name ("foo.profile")."""
    return r"%s(?<![\w.-]%s)" % (re.escape(name), "." * len(name))


def _tok(lit, quote=False):
    """Literal `lit` at the start of a whitespace-separated token (after an
    opening quote too, if `quote`); literal first, see above."""
    e = re.escape(lit)
    if quote:
        return r"%s(?:(?<=\s%s)|(?<=\s['\"]%s))" % (e, e, e)
    return r"%s(?<=\s%s)" % (e, e)


def _word(lit):
    """Literal `lit` as a whole word (like \\blit\\b), literal first."""
    return r"%s(?<!\w%s)\b" % (re.escape(lit), "." * len(lit))


_GID = itertools.count()


def _run(word, need, first, tail=r"\s", stop=r"|;&\n"):
    """Rest of the simple command after command word `word`, up to the
    first place `need` (which can only start with a char in `first`)
    matches, or else up to a `stop` char or where `word` + `tail` starts
    again as a command word (see above); follow it with `need` or with
    the stop test.

    Linear by construction: the run is an unrolled loop
    `[^F..]*(?:X[^F..]*)*`, F the word's first letter and X one char (an F
    that does not start the word again, or a `first` char where `need`
    does not match), whose parts are disjoint, so no char can be matched
    two ways (an overlapping alternation here was exponential in the count
    of F letters). It is also atomic (a lookahead captures it and a backref
    takes it, so nothing backtracks into it): `need` is tried once per
    `first` char, not at every char."""
    f = word[0]
    assert f not in first
    plain = r"[^%s%s%s]*" % (f, stop, re.escape(first))
    step = r"(?:(?<=[\w.-])%s|(?<![\w.-])%s(?!%s%s)|(?!%s)[%s])" % (
        f, f, re.escape(word[1:]), tail, need, re.escape(first))
    g = "r%d" % next(_GID)
    return r"(?=(?P<%s>%s(?:%s%s)*))(?P=%s)" % (g, plain, step, plain, g)


def _after(word, need, first, tail=r"\s", stop=r"|;&\n"):
    """Command word `word` (+ `tail`) followed, in the same simple command,
    by text matching `need`, which can only start with a char in
    `first`."""
    return r"%s%s(?=%s%s)" % (_cmd(word), tail,
                              _run(word, need, first, tail, stop), need)


def _pairs(word, *pairs, fail_closed=True, hops=_HOPS):
    """Command word `word` followed, in the same simple command, by both
    needs of any one of `pairs` ((a, first_a), (b, first_b)), in either
    order. Each order is a branch (see above): the first need found before
    the stop; the second before it or past up to `hops` stops, and reaching
    the stop after the last hop fails closed (unless not `fail_closed`). A
    guard first requires any need at all before the stop, so a command
    with none costs one run, not two per branch."""
    head = _cmd(word) + r"\s"
    needs = [n for p in pairs for n in p]
    anyneed = r"(?:%s)" % "|".join(n for n, _ in needs)
    anyfirst = "".join(sorted(set("".join(f for _, f in needs))))
    last = r"(?=%s)" % head if fail_closed else r"(?!)"

    def second(y, fy, left=hops):
        nxt = last if not left else head + second(y, fy, left - 1)
        return r"%s(?:%s|%s)" % (_run(word, y, fy), y, nxt)

    branches = [r"(?=%s%s)(?=%s)" % (_run(word, x, fx), x, second(y, fy))
                for a, b in pairs for (x, fx), (y, fy) in ((a, b), (b, a))]
    return r"%s(?=%s%s)(?:%s)" % (
        head, _run(word, anyneed, anyfirst), anyneed, "|".join(branches))


# Command position, for words that are common in prose (`eval`, `su`, `dd`):
# the start of a line, after a separator `; & | ( { !` (so `$(`, `<(`, a
# backtick, `&&`, `||` too) and one optional space, a path ("/bin/su"),
# `-c "` (`sh -c "eval ..."`), or a prefix command such as `sudo`. Not
# after `then`/`do`/`else`/`time`: as English words they made prose holds
# ("refactor: do eval later"). The dialog text is whitespace-joined, so
# line starts are seen in `joins`, which hold each body line on its own.
_PREFIX = ("sudo", "doas", "env", "xargs", "exec", "nohup", "command",
           "builtin")
_CTX = ([r"^", r"[;&|(`{!]", r"[;&|(`{!]\s", r"/", r"-c\s['\"]"]
        + [r"(?<![\w.-])%s\s" % p for p in _PREFIX])


def _cmdpos(word, after=r"(?![\w.-])"):
    """Literal `word` in command position (see _CTX)."""
    e = re.escape(word)
    return r"%s%s(?:%s)" % (e, after, "|".join(
        r"(?<=%s%s)" % (c, e) for c in _CTX))


_FLAG = _tok("-")
# Optional `\` and path before a command name ("\sh", "/usr/bin/curl").
_PFX = r"\\?(?:[^\s|;&()<>`'\"]*/)?"
# Wrapper commands before the real one, each with its -flags / VAR=x args
# (`sudo -E`, `/usr/bin/env FOO=1`, `xargs`, `command`, `busybox`, ...).
# Each part starts with a distinct char class, so the repeats cannot split
# the same text two ways.
_WRAP = (_PFX + r"(?:sudo|doas|env|xargs|nohup|exec|command|builtin|busybox"
         r"|time)(?:\s+(?:-\S*|\w+=\S*))*\s+")
_WRAPS = r"(?:%s)*" % _WRAP
_SH = ("sh", "bash", "zsh", "dash", "ksh", "fish", "tcsh", "csh")
_INTERP = ("perl", "ruby", "node", "deno", "php", "pwsh")
# What a remote script must not be piped into (`|` or `|&`): a shell, an
# interpreter (which can read and run its stdin even with -c/-e: `python3
# -c 'exec(input())'`; only `python -m json.tool` is exempt), `source` or
# `.` of /dev/stdin, or `awk -f -`.
_INTO = (r"\|&?\s*" + _WRAPS + _PFX + r"(?:(?:%s)(?![\w.-])" % "|".join(
    _SH + _INTERP)
    # (no \b after json.tool: a no-space join glues the next line on)
    + r"|(?:python|pypy)[\d.]*(?![\w.-])(?!\s+-m\s*json\.tool)"
    r"|(?:source|\.)\s+/dev/stdin\b|awk\s+-f\s*-(?!\S))")
# A download run as code by command substitution: $(curl u), `curl u`,
# <(curl u), with spaces, a path or wrappers (`<(command /usr/bin/curl`).
_FETCH = _WRAPS + _PFX + r"(?:curl|wget)\b"
_SUBST = r"(?:\$\(|`)\s*" + _FETCH
_CH_PATH = r"(?:%s)" % "|".join(
    _tok(p, quote=True) for p in ("/", "~", "$", ".."))
_CH_REC = _FLAG + r"(?:[a-zA-Z]*R|-recursive\b)"
# Config that runs code (hooks, MCP servers, shell rc, CI workflows).
# Held in Bash dialogs only when the command writes it (_CFG_WRITE), and
# always in file edit/create dialogs (_CFG_FILE). `.ssh` and the settings
# files are held on any mention.
_RC = (".bashrc", ".bash_profile", ".bash_login", ".zshrc", ".zshenv",
       ".zprofile", ".zlogin", ".profile")
_CFG = r"(?:%s)" % "|".join(
    [r"\.claude/hooks" + _DIR, r"\.git/hooks" + _DIR,
     r"\.github/workflows" + _DIR, _path(".mcp.json") + r"(?![\w.])"]
    + [_path(rc) + r"(?![\w.-])" for rc in _RC])
_CFG_WRITE = (
    # redirect target: > x, >> x, >| x, &> x, 2> x
    r">[>|]?\s*['\"]?[^\s'\"<>|;&]*" + _CFG,
) + tuple(_after(c, _CFG, ".") for c in (
    "cp", "mv", "ln", "install", "rsync", "tee", "touch", "truncate", "rm",
    "chmod", "chown", "vi", "vim", "nvim", "nano", "emacs", "code")) + (
    # -i and the path between two `sed`s, not fail closed: a script of many
    # `sed -i` lines (joined into one line in the text) is common
    _pairs("sed", ((_FLAG + r"(?:[a-zA-Z]*i|-in-place\b)", "-"),
                   (_CFG, ".")), fail_closed=False, hops=0),
    # downloads and extractions into it
    _pairs("curl", ((_FLAG + r"(?:[a-zA-Z]*[oO]|-output\b|-remote-name)",
                     "-"), (_CFG, "."))),
    _pairs("wget", ((_FLAG + r"(?:[a-zA-Z]*[OP]|-output-document\b"
                     r"|-directory-prefix\b)", "-"), (_CFG, "."))),
    _pairs("tar", ((_FLAG + r"(?:[a-zA-Z]*C|-directory\b)", "-"),
                   (_CFG, "."))),
    _pairs("unzip", ((_FLAG + r"d\b", "-"), (_CFG, "."))),
    # git checkout/restore of it; git settings that run code
    _pairs("git", ((_word("checkout"), "c"), (_CFG, ".")),
           ((_word("restore"), "r"), (_CFG, ".")),
           ((_word("init"), "i"), (_FLAG + r"-template\b", "-"))),
    r"(?i:hookspath)(?<!\w.{9})\b",
    r"(?i:core\.(?:fsmonitor|sshcommand))\b",
) + tuple(
    # an interpreter command naming it (`python3 -c "open('.zshrc','a')"`)
    _after(c, _CFG, ".") for c in ("node", "perl", "ruby")) + tuple(
    _after(c, _CFG, ".", tail=r"[\d.]*\s") for c in ("python", "pypy"))
_CFG_FILE = (r"^(?i:(?:edit|create|write|overwrite) file|notebook edit)\b"
             r"(?=.{0,%d}?%s)" % (3 * MAX_LINE_LEN, _CFG))

# Concurrent sessions per mode when --max is not given (#863). Lead mode
# stays low: parallel leads compete for CI runners and device locks.
DEFAULT_MAX = {"refine": 3, "lead": 2}

DEFAULT_HOLD = (
    _cmd("sudo") + r"\b",
    _cmd("doas") + r"\b",
    # rm with -r/-R/--recursive and -f, in one flag cluster (-rf) or apart
    _pairs("rm", ((_FLAG + r"(?:[a-zA-Z]*[rR]|-recursive\b)", "-"),
                  (_FLAG + r"[a-zA-Z]*f", "-"))),
    # force push (-f, +ref, src:+dst), remote ref deletion (--delete,
    # :ref), reset --hard, clean -f
    _pairs("git",
           ((_word("push"), "p"),
            (r"(?:%s(?:f|d|-delete|-mirror)\b|%s\S|%s\S|:\+\S)"
             % (_FLAG, _tok("+"), _tok(":")), "-+:")),
           ((_word("reset"), "r"), (_FLAG + r"-hard\b", "-")),
           ((_word("clean"), "c"), (_FLAG + r"[a-zA-Z]*f", "-"))),
    r"--force\b(?<!\S--force)",
    # recursive chmod/chown on a path outside the repo (absolute, ~, $VAR, ..)
    _pairs("chmod", ((_CH_REC, "-"), (_CH_PATH, "/~$."))),
    _pairs("chown", ((_CH_REC, "-"), (_CH_PATH, "/~$."))),
    _after("find", _FLAG + r"delete\b", "-"),
    # common in prose, so only in command position (`x; su -`, `sudo dd`)
    _cmdpos("dd"),
    _cmdpos("su"),
    _cmdpos("eval"),
    _cmd("shred") + r"(?![\w.-])",
    _cmd("mkfs") + r"(?:\.\w+)?(?![\w.-])",
    # remote script run as code: curl u | sh, wget -qO- u | sudo bash,
    # curl u |& python3 -c ..., bash <(curl u), sh -c "$(curl u)"
    _after("curl", _INTO, "|", tail=r"\b", stop=r";\n"),
    _after("wget", _INTO, "|", tail=r"\b", stop=r";\n"),
    r"<\(\s*" + _FETCH,
) + tuple(_after(s, _SUBST, "$`") for s in _SH + _INTERP) + tuple(
    _after(s, _SUBST, "$`", tail=r"[\d.]*\s") for s in ("python", "pypy")) + (
    r"settings\.local\.json(?![\w.])",
    r"\.claude/settings[\w.-]*\.json(?![\w.])",
    _CFG_FILE,
) + _CFG_WRITE + (
    _path(".ssh") + _DIR,
    _cmd("launchctl") + r"\b",
    _cmd("systemctl") + r"\b",
    _cmd("kill") + r"(?![\w-])",
    _cmd("pkill") + r"(?![\w-])",
    _cmd("killall") + r"(?![\w-])",
)
# A line that is ONLY the hook hint ("[settings] settings.json to update
# hooks" or "Edit .claude/settings.json to update hooks"); a command that
# merely contains the phrase is still matched. The only prefixes allowed are
# a bracketed tag and the word "Edit", so the hint cannot hide a command.
_HOOK_HINT = re.compile(
    r"^\s*(?:\[\w+\]\s*)?(?:Edit\s+)?[\w./~-]*settings\.json\s+to\s+update"
    r"\s+hooks\.?\s*$", re.I)
# The dialog's top border: a long horizontal rule (or a rounded/boxed top
# edge, as older Claude Code versions draw it), then a tool header.
_RULE = re.compile(r"^\s*[╭┌]?[─━═]{10,}[╮┐]?\s*$")
_HEADER = re.compile(
    r"^\s*[│┃]?\s*(?:Bash command|Edit file|Create file|Write file|"
    r"Overwrite file|Read file|Fetch|Web ?search|Tool use|Notebook edit|"
    r"Hook)\b", re.I)
_FILE_HEADER = re.compile(
    r"^\s*[│┃]?\s*(?:Edit file|Create file|Write file|Overwrite file|"
    r"Notebook edit)\b", re.I)


# Chars of each side of a line wrap kept in joins: at least a run, so a
# join sees as much of a wrapped command as the text does.
_JOIN_SPAN = MAX_LINE_LEN
_LINE_HEAD = 80  # chars of each body line also matched alone (see joins)
_BOX_EDGE = re.compile(r"^([ \t\xa0]*)[│┃][ \t\xa0]*")

# truncated: the dialog itself cut the command short (agy ends a long one
# with `...`, #831); the caller must hold it like a too-long line.
Dialog = collections.namedtuple(
    "Dialog", "text top_found joins too_long truncated",
    defaults=(False, False))


def _indent(line):
    """Leading whitespace width, after stripping one leading box char and
    the whitespace that follows it."""
    s = _BOX_EDGE.sub(r"\1", line, count=1)
    return len(s) - len(s.lstrip(" \t\xa0"))


def prompt_dialog(ctx, max_lines=60):
    """Dialog(text, top_found, joins, too_long) for the last permission
    dialog. `text` is what the hold list is matched against,
    whitespace-collapsed: from the dialog's top (a long rule line followed
    by a tool header such as 'Bash command', nearest above the question and
    indented at most one column deeper than the question line) through the
    'Do you want to …' question. The indentation check stops a command body
    (drawn two or more columns deeper than the question) that contains a
    rule + header line from moving the top below its own first lines; the
    one column of slack accepts layouts with the header at col 1 and the
    question at col 0. Lines that are only the hook hint are
    dropped. For file edit/create dialogs only the header, the path line and
    the question are used, not the diff. When no top is found within
    `max_lines` above the question, `top_found` is False and `text` is those
    `max_lines` lines: the start of the command may be cut off (the hub's
    prompt context is only the last lines of the screen), so the caller must
    not approve on it alone. `joins` holds each pair of adjacent body lines
    (the last/first _JOIN_SPAN chars) concatenated without a space, so a
    token the terminal hard-wrapped (".claude/sett" + "ings.json") can
    still be matched; the head of each body line on its own (whole tokens
    up to about _LINE_HEAD chars), so its start and end are seen as word
    boundaries (command-position patterns: `su` alone on a line); and, for a file dialog whose path wrapped onto a second bare
    path-like line, the header + " " + the path line joined with it
    (file-dialog patterns are anchored on the header). Body lines longer
    than MAX_LINE_LEN are cut to it and
    `too_long` is True: the caller must not approve on the cut text."""
    lines = _clean_tail(ctx or "").replace("\r\n", "\n").replace(
        "\r", "\n").split("\n")
    q = None
    for i in range(len(lines) - 1, -1, -1):
        if "doyouwantto" in re.sub(r"\s+", "", lines[i]).lower():
            q = i
            break
    if q is None:
        return Dialog("", False, [])
    start = max(0, q - max_lines)
    qind = _indent(lines[q])
    top = None
    for i in range(q - 1, start - 1, -1):
        if _HEADER.match(lines[i]) and i > 0 and _RULE.match(lines[i - 1]) \
                and _indent(lines[i]) <= qind + 1:
            top = i
            break
    window = lines[(start if top is None else top):q + 1]
    extra = []
    if top is not None and _FILE_HEADER.match(lines[top]):
        rest = [x for x in lines[top + 1:q] if x.strip()]
        window = [lines[top]] + rest[:1] + [lines[q]]
        if len(rest) >= 2:
            cont = rest[1].strip(" │┃\t\xa0")
            if _PATH.match(cont[:MAX_LINE_LEN]):
                # Keep the header in front: file-dialog-only patterns
                # (_CFG_FILE) are anchored on it.
                extra.append(lines[top].strip(" │┃\t\xa0") + " "
                             + rest[0].strip(" │┃\t\xa0") + cont)
    body = [x.strip(" │┃\t") for x in window if not _HOOK_HINT.match(x)]
    return _dialog(body, extra, top is not None)


def _dialog(body, extra, top_found, truncated=False):
    """Dialog from the body lines a hold list is matched against (and the
    `extra` strings: joined wrapped file paths)."""
    body = [x for x in body if x]
    too_long = any(len(x) > MAX_LINE_LEN for x in body + extra)
    body = [x[:MAX_LINE_LEN] for x in body]
    extra = [x[:2 * MAX_LINE_LEN] for x in extra]
    # Only the ends meet at a wrap: keep matching time bounded.
    # Plus each line's head alone (up to the first space past col 80, so
    # whole tokens): its start and end are word boundaries there (`su`
    # alone on a line), which neither the space-joined text nor a no-space
    # join shows. Only command-position patterns need it, at a line start.
    heads = []
    for x in body:
        cut = x.find(" ", _LINE_HEAD)
        heads.append(x if cut < 0 else x[:cut])
    joins = [a[-_JOIN_SPAN:] + b[:_JOIN_SPAN]
             for a, b in zip(body, body[1:])] + heads + extra
    return Dialog(re.sub(r"\s+", " ", " ".join(body)).strip(),
                  top_found, joins, too_long, truncated)


def prompt_command(ctx, max_lines=60):
    """The text of prompt_dialog(): what the hold list is matched against."""
    return prompt_dialog(ctx, max_lines).text


def held_match(command, patterns, extra=()):
    """The first hold pattern that matches `command` or any of the `extra`
    strings (e.g. Dialog.joins), or None."""
    for p in patterns:
        if p.search(command) or any(p.search(x) for x in extra):
            return p.pattern
    return None


# ---------------------------------------------------- Antigravity (agy)
# agy (Antigravity CLI, captured live from 1.5.23, #831) draws its own TUI:
#   idle    `>` input line between `────` rules, footer `? for shortcuts
#           <mode> · <model> · <effort>` (is_idle_box already matches it).
#           After a mode change or an `-i` turn the `>` line shows a grey
#           mode hint (_AGY_MODE_HINT), not typed text.
#   busy    spinner `⣯  Running command... 8s`, footer `esc to cancel ...`.
#   dialog  `<Header>` / `────` / body / `<Question>?` / `> 1. Yes, ...` /
#           ... / `↑/↓ Navigate · ...` / `esc to cancel ...`. Headers:
#           `Command` (body: `Requesting permission for:` + the command,
#           cut to about 7 lines and ended with `...` when longer),
#           `Create file` and `Pending edit` (path line, then the diff).
#           Enter picks the highlighted option (`>`), 1 by default.
#   question tool: `Question` / `────` / `Question 1/1: ...` / options /
#           `↑/↓ Navigate · enter Select · esc Skip` / `esc to cancel ...`.
# agentd never sets waiting_for_input for agy (its last line is the
# footer, not a prompt), so every agy state comes from the #765 peek.
AGY, CLAUDE = "agy", "claude"
_AGY_NAV = re.compile(r"^\s*↑/↓\s*Navigate\b")
_AGY_FOOTER = re.compile(r"^\s*esc\s*to\s*cancel", re.I)
_AGY_OPT1 = re.compile(r"^\s*(>)?\s*1\.\s+(\S.*)$")
_AGY_OPT_SCAN = 40  # lines above the hint searched for option 1
# agy file dialog header -> the Claude header the file patterns expect.
_AGY_FILE_HEADERS = {"create file": "Create file", "pending edit": "Edit file",
                     "edit file": "Edit file", "write file": "Write file",
                     "overwrite file": "Overwrite file"}
_AGY_TRUNCATED = re.compile(r"(?:\.\.\.|…)\s*$")
# Headers a dialog top may have; any other line is never a top.
_AGY_HEADERS = frozenset(["command"]) | frozenset(_AGY_FILE_HEADERS)
# A file dialog's path line: `/repo/x.md  +1 -1` (the +/- counts optional).
_AGY_PATH_LINE = re.compile(r"^[\w./@+~-]+(?:\s+\+\d+)?(?:\s+-\d+)?$")
_AGY_REQUEST = re.compile(r"^\s*Requesting permission for:", re.I)
_AGY_FORGE_SCAN = 12  # lines above a top searched for a forged one

AgyMenu = collections.namedtuple(
    "AgyMenu", "question option1 selected nav q lines")


def harness_of(profile):
    """The TUI a profile runs: AGY for a profile named `agy` or ending in
    `-agy` (`claude-cadence-agy`), else CLAUDE (#831)."""
    p = (profile or "").strip().lower()
    return AGY if p == "agy" or p.endswith("-agy") else CLAUDE


def _screen_lines(ctx):
    return _clean_tail(ctx or "").replace("\r\n", "\n").replace(
        "\r", "\n").split("\n")


def agy_menu(ctx):
    """The agy menu (dialog or question) that ends the screen, or None.
    The last non-blank line must be the `esc to cancel` footer and the one
    above it the `↑/↓ Navigate` hint, so a stale menu followed by more
    output never counts. Option 1 is the nearest `1.` line above the hint;
    the question is the nearest non-blank line above option 1."""
    lines = _screen_lines(ctx)
    idx = [i for i, x in enumerate(lines) if x.strip()]
    if len(idx) < 4 or not _AGY_FOOTER.match(lines[idx[-1]]) \
            or not _AGY_NAV.match(lines[idx[-2]]):
        return None
    nav = idx[-2]
    for o in range(nav - 1, max(-1, nav - 1 - _AGY_OPT_SCAN), -1):
        m = _AGY_OPT1.match(lines[o])
        if m:
            break
    else:
        return None
    q = next((i for i in range(o - 1, -1, -1) if lines[i].strip()), None)
    if q is None:
        return None
    return AgyMenu(lines[q].strip(), m.group(2).strip(), bool(m.group(1)),
                   lines[nav].strip(), q, lines)


def is_agy_permission(ctx):
    """An agy approval dialog at the screen's tail: a `...?` question, a
    highlighted `> 1. Yes...` and no question-tool `Select`/`Skip` hint.
    Enter then approves option 1."""
    m = agy_menu(ctx)
    if m is None or not m.question.endswith("?") or not m.selected:
        return False
    if re.match(r"question\s+\d+/\d+", m.question, re.I):
        return False
    nav = m.nav.lower()
    if "select" in nav or "skip" in nav:
        return False
    return m.option1.lower().startswith("yes")


def agy_prompt_dialog(ctx, max_lines=60):
    """Dialog for the agy approval dialog at the screen's tail, in the shape
    prompt_dialog() returns, for the hold list. The top is the nearest
    known header (`Command`, `Create file`, `Pending edit`, ...) at column 0
    right above a `────` rule within `max_lines` above the question (none:
    `top_found` is False and the caller holds the dialog), widened upward
    past any other top or `Requesting permission for:` line close above it,
    which only a command posing as a dialog can put there. A command dialog yields header, body and question;
    a file dialog yields its header mapped to Claude's (`Pending edit` ->
    `Edit file`, so the file patterns apply), the path line and the
    question, never the diff. A command whose last line ends in `...` was
    cut short by agy: `truncated` is set and the caller must hold it."""
    m = agy_menu(ctx)
    if m is None:
        return Dialog("", False, [])
    lines, q = m.lines, m.q
    lo = max(0, q - max_lines)

    def is_top(i):  # a known header at column 0 right above a rule
        return lines[i].strip().lower() in _AGY_HEADERS \
            and _indent(lines[i]) == 0 and i + 1 < q \
            and _RULE.match(lines[i + 1]) is not None

    # Nearest known header + rule above the question. Unknown headers are
    # never a top, so an unknown dialog is held, not approved.
    top = next((i for i in range(q - 2, lo - 1, -1) if is_top(i)), None)
    if top is None:
        return _dialog([x.strip() for x in lines[lo:q + 1]], [], False)
    # agy draws a command's continuation lines at column 0, so a command can
    # carry its own `Command` + `────` lines and pose as the top, hiding its
    # real first lines (#923 review). A real top has no other top and no
    # `Requesting permission for:` line within _AGY_FORGE_SCAN lines above
    # it (a shown command is at most ~8 lines). If one is there, widen to
    # it, repeatedly: the hold list then sees the whole command (only more
    # text is matched, never less).
    outer = top
    while True:
        hits = [i for i in range(max(lo, outer - _AGY_FORGE_SCAN), outer)
                if is_top(i) or _AGY_REQUEST.match(lines[i])]
        if not hits:
            break
        outer = min(hits)
    # A file diff is never cut short, and a long diff line wraps to column 0,
    # so a forged top can sit any distance below a real file header. The
    # agent picks the path and can pad it (`/./././`, a ` 1 ` directory) to
    # wrap onto many lines that look like anything, diff lines included, so
    # where the path ends cannot be told. Every file header in the window,
    # whatever the distance, therefore adds `<Header> <line>` for every
    # line from its rule to the question, and `<Header> <a><b>` /
    # `<Header> <a> <b>` for every adjacent pair, to the extra strings the
    # hold list is matched against (#923 review). A config token has no
    # spaces, so a wrap splits it over at most two lines; per-line strings
    # keep it near the anchored header however long the padded path is.
    # A header padded out of the window is caught by the question check
    # below (#845). Cost (fail closed): a diff that mentions a config path
    # is held too.
    paths = []
    for i in range(lo, q):
        fh = _AGY_FILE_HEADERS.get(lines[i].strip().lower())
        if fh and is_top(i):
            block = [x.strip()[:MAX_LINE_LEN] for x in lines[i + 2:q]
                     if x.strip()]
            paths += [fh + " " + x for x in block]
            for a, b in zip(block, block[1:]):
                paths += [fh + " " + a + b, fh + " " + a + " " + b]
    header = lines[top].strip()
    rest = [x for x in lines[top + 2:q] if x.strip()]
    file_header = _AGY_FILE_HEADERS.get(header.lower())
    # agy draws the question below the body, so the agent cannot forge it.
    # A file question (`Accept this file edit?`) with no file header in the
    # window means a padded path pushed the real header above the window (or
    # off the screen), and a `Command` + `────` forged in the diff became
    # the nearest top (#845). The file-header extras above never saw the
    # real path: hold, however far up the header is.
    if "file" in m.question.lower() and not paths:
        return _dialog([x.strip() for x in lines[lo:q + 1]], paths, False)
    # A file dialog asks about a file and starts with a path line; anything
    # else is matched in full, diff included (fails closed).
    if outer == top and file_header and "file" in m.question.lower() \
            and rest and _AGY_PATH_LINE.match(rest[0].strip()):
        return _dialog([file_header, rest[0].strip(), m.question], paths,
                       True)
    if outer != top:
        # Map a file header, so the file patterns (anchored on Claude's
        # header names) still apply to the widened text.
        header = lines[outer].strip()
        header = _AGY_FILE_HEADERS.get(header.lower(), header)
        rest = [x for x in lines[outer + 2:q] if x.strip()]
    truncated = bool(rest) and bool(_AGY_TRUNCATED.search(rest[-1]))
    return _dialog([header] + [x.strip() for x in rest] + [m.question],
                   paths, True, truncated)


def snippet(ctx, n=160):
    flat = re.sub(r"\s+", " ", _clean_tail(ctx or "")).strip()
    return flat[-n:]


# ---------------------------------------------------------------- real I/O

def unwrap_session(r):
    """The hub returns {"session": {...}}; tolerate a bare object."""
    if isinstance(r, dict) and isinstance(r.get("session"), dict):
        return r["session"]
    return r


def validate_hub_url(url):
    u = urllib.parse.urlsplit(url or "")
    if u.scheme not in ("http", "https") or not u.netloc:
        raise ValueError("hub URL must be http(s)://host[/api/v1], got %r" % url)
    return url.rstrip("/")


def _q(x):
    return urllib.parse.quote(str(x), safe="")


class Hub:
    """Agent-hub REST API (no token needed)."""

    def __init__(self, base):
        self.base = validate_hub_url(base)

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
        r = self._req("GET", "/agents/%s/sessions" % _q(host)) or {}
        return r.get("sessions", [])

    def sessions_strict(self, host):
        """Like sessions() but never maps a 404 / malformed reply to "no
        sessions": raises instead (used for orphan decisions)."""
        r = self._req("GET", "/agents/%s/sessions" % _q(host))
        if not isinstance(r, dict) or not isinstance(r.get("sessions"), list):
            raise RuntimeError("hub sessions unavailable for host %r" % host)
        return r["sessions"]

    def session(self, host, sid):
        r = self._req("GET", "/agents/%s/sessions/%s" % (_q(host), _q(sid)))
        return unwrap_session(r)

    def create(self, host, profile, name, prompt, flags=None):
        """flags: extra CLI args before the prompt, e.g. ["--model", "opus"]
        (#822). The prompt stays last."""
        return self._req("POST", "/agents/%s/sessions" % _q(host), {
            "agent_profile": profile, "session_name": name,
            "extra_args": list(flags or []) + [prompt]})

    def send(self, host, sid, text):
        return self._req("POST", "/agents/%s/sessions/%s/input"
                         % (_q(host), _q(sid)), {"text": text})

    def delete(self, host, sid):
        # 404 -> None -> treated as success
        return self._req("DELETE", "/agents/%s/sessions/%s?force=true"
                         % (_q(host), _q(sid)))


class PeekUnavailable(Exception):
    """The optional `websockets` package is not installed."""


def peek_screen(hub_url, host, sid, seconds=3.0):
    """Read-only terminal peek: returns raw screen text (frames starting '0').
    Sends nothing, not even a resize."""
    try:
        import websockets.sync.client as ws
    except ImportError:
        raise PeekUnavailable()
    base = validate_hub_url(hub_url)
    base = base.replace("https://", "wss://", 1).replace("http://", "ws://", 1)
    base = base.rsplit("/api/v1", 1)[0]
    url = "%s/ws/terminal/%s/%s" % (base, _q(host), _q(sid))
    out, deadline = [], time.time() + seconds
    # One decoder across binary frames: the PTY stream is cut at arbitrary
    # bytes, so a multi-byte char (a `─` of a rule line) can span two
    # frames; decoding each frame alone turned it into U+FFFD (#831).
    dec = codecs.getincrementaldecoder("utf-8")("replace")
    with ws.connect(url, subprotocols=["tty"], open_timeout=seconds) as c:
        while time.time() < deadline:
            try:
                m = c.recv(timeout=1)
            except TimeoutError:
                continue
            except Exception:  # connection closed
                break
            if isinstance(m, bytes):
                if m[:1] == b"0":
                    out.append(dec.decode(m[1:]))
            elif m.startswith("0"):
                out.append(m[1:])
    out.append(dec.decode(b"", final=True))
    return "".join(out)


class AuthExpired(Exception):
    pass


class IssuesError(RuntimeError):
    pass


AUTH_MSG = 'AUTH EXPIRED: run "gh auth token | issues auth login --pat -"'
AUTH_REPEAT_TICKS = 20  # while auth stays expired, repeat it every N ticks
AUTH_RESTORED_MSG = "auth restored"
# A slow `issues` call (#812): SIGTERM to its process group after
# ISSUES_TIMEOUT, SIGKILL ISSUES_TERM_GRACE later if it is still running,
# then at most ISSUES_REAP_WAIT to collect its output. Worst case for one
# call: 60 + 15 + 3 = 78 s. A watcher stopped mid-call waits up to 18 s.
ISSUES_TIMEOUT = 60
ISSUES_TERM_GRACE = 15
ISSUES_REAP_WAIT = 3
ISSUES_STDERR_MAX = 200  # chars of a killed call's stderr that are logged


def auth_still_message(ticks):
    """AUTH_MSG, repeated while auth stays expired, with the tick count."""
    head, _, fix = AUTH_MSG.partition(": ")
    return "%s (still, %d ticks): %s" % (head, ticks, fix)


NET_RESTART = "kill the saved PID, relaunch with the same --state-dir"
NET_RESTORED_MSG = "network restored"
# The issues CLI's cause suffix (services/issues-cli/src/errors.ts):
# `fetch failed (EHOSTUNREACH 192.168.86.28:443)`,
# `(ECONNREFUSED [::1]:4000)`, `(ENOTFOUND issues.example)`,
# `(UND_ERR_CONNECT_TIMEOUT host:443)`. Only failed calls' stderr is
# scanned (issues_json), so ticket text cannot supply a cause. Codes are
# errno-style (E..., but not ERROR or Node's ERR_*) or undici's UND_ERR_*.
_NET_CAUSE_RE = re.compile(
    r"\(((?:E(?!RR)[A-Z][A-Z0-9_]+|UND_ERR_[A-Z0-9_]+)(?: [^()\s]+)?)\)")
# Bare codes without the CLI's parentheses: known network codes only.
_NET_CODE_RE = re.compile(
    r"\b(?:ECONNREFUSED|ECONNRESET|ENOTFOUND|ETIMEDOUT|EAI_AGAIN|ENETUNREACH"
    r"|EHOSTUNREACH|UND_ERR_[A-Z0-9_]+)\b")
_URLERROR_RE = re.compile(r"<urlopen error (.+)>", re.S)
_CTRL_RE = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
NET_CAUSE_MAX = 120


def _clean_cause(cause):
    """One line, no control characters, at most NET_CAUSE_MAX chars: the
    cause goes into a log line (no log forging)."""
    cause = " ".join(_CTRL_RE.sub("", cause).split())
    if len(cause) > NET_CAUSE_MAX:
        cause = cause[:NET_CAUSE_MAX - 3] + "..."
    return cause or None


# Characters a log line must not carry: C0/C1 controls (ESC, the 8-bit CSI
# \x9b, ...), zero-width characters, bidi marks, overrides and isolates, and
# Unicode tags, which hide text or make it read differently than it is.
# Whitespace controls are left to split(). Written as \U escapes: no
# invisible characters in this source (Trojan Source).
_LOG_UNSAFE_RE = re.compile(
    r"[\x00-\x08\x0e-\x1b\x7f-\x84\x86-\x9f"
    r"\U0000200b-\U0000200f\U0000202a-\U0000202e\U00002060-\U00002069"
    r"\U0000feff\U000e0000-\U000e007f]")
_JWT_RE = re.compile(r"\beyJ[\w-]*\.[\w-]+\.[\w-]*", re.A)
_GITHUB_TOKEN_RE = re.compile(r"\b(?:gh[pousr]_|github_pat_)\w+", re.A)
_BEARER_RE = re.compile(r"\b(bearer) \S+", re.I)
# Monitor events (#812): CLI text must not pass for the watcher's own.
_EVENT_WORDS_RE = re.compile(r"\b(?:auth expired|network down)\b", re.I)


def _log_safe(text):
    """`text` as one log-safe line: no ANSI, control (C0, DEL, C1),
    zero-width, bidi or tag characters, whitespace (CR/LF/TAB too)
    collapsed to one space, JWTs and GitHub and bearer tokens redacted.

    Only the words a Monitor reacts to are defused: `AUTH EXPIRED` and
    `NETWORK DOWN` (any case) become `auth-expired` / `network-down`, and
    any other uppercase `AUTH` (the Monitor filter matches it anywhere)
    becomes `auth`. Text from outside (CLI output, ticket fields) must not
    forge log lines or Monitor events, nor leak a token."""
    text = " ".join(_LOG_UNSAFE_RE.sub("", strip_ansi(str(text))).split())
    text = _JWT_RE.sub("<redacted>", text)
    text = _GITHUB_TOKEN_RE.sub("<redacted>", text)
    text = _BEARER_RE.sub(r"\1 <redacted>", text)
    text = _EVENT_WORDS_RE.sub(
        lambda m: m.group(0).lower().replace(" ", "-"), text)
    return text.replace("AUTH", "auth")


def _log_tail(text, limit):
    """The end of `text` as one _log_safe() line of at most `limit` chars.
    The filter's other words are harmless here, as the line always starts
    with `issues <cmd> killed with`."""
    text = _log_safe(text)
    if len(text) > limit:
        text = "..." + text[-(limit - 3):]
    return text


def _net_cause(text):
    """The cause named in a network error's text, or None."""
    # urllib's text first: its reason is free text and must not be read
    # as the CLI's `(CODE addr)` suffix.
    m = _URLERROR_RE.search(text)
    if m:
        return _clean_cause(m.group(1))
    causes = _NET_CAUSE_RE.findall(text)
    if causes:
        return _clean_cause(causes[-1])
    codes = _NET_CODE_RE.findall(text)
    return _clean_cause(codes[-1]) if codes else None


def _addr_host_candidates(addr):
    """Possible IP strings in `addr`: `[v6]:port`, `a.b.c.d:port`, a bare
    IP, or the legacy unbracketed `fd00::1:443` form."""
    m = re.fullmatch(r"\[([^\]]+)\](?::\d+)?", addr)
    if m:
        return [m.group(1)]
    if addr.count(":") == 1:
        return [addr.split(":", 1)[0]]
    if ":" in addr:
        # Port first: "fd00::1:443" also parses as a bare IPv6 address.
        return [addr.rsplit(":", 1)[0], addr]
    return [addr]


def _is_private_addr(addr):
    """True if `addr` (IPv4/IPv6, optional port) is a private LAN address.
    Loopback and unspecified addresses are not: EHOSTUNREACH to them is
    not a macOS Local Network permission problem."""
    for c in _addr_host_candidates(addr):
        try:
            ip = ipaddress.ip_address(c)
        except ValueError:
            continue
        # Judge an IPv4-mapped IPv6 address (::ffff:a.b.c.d) by its IPv4
        # address: older Pythons call the whole ::ffff:0:0/96 range private.
        if ip.version == 6 and ip.ipv4_mapped is not None:
            ip = ip.ipv4_mapped
        return ip.is_private and not (ip.is_loopback or ip.is_unspecified)
    return False


# A macOS session that survived an agentd restart on its PTY holder loses
# node's Local Network access for good (#835).
STALE_SESSION_HINT = ("If this session was created before the latest agentd "
                      "restart, recreate it (the hub session list marks it "
                      "stale_network / \"lost LAN\")")


def net_down_message(text):
    """The NETWORK DOWN log line for the latest network error text (#808).
    EHOSTUNREACH to a private address is agentd's macOS Local Network
    permission (#805), which a restart does not fix, or a session that
    outlived an agentd restart (#835, STALE_SESSION_HINT); other causes are
    usually the launching session's dead network proxy (#715)."""
    cause = _net_cause(text or "")
    if not cause:
        return "NETWORK DOWN: restart the watcher from the live session (%s)" \
            % NET_RESTART
    code, _, addr = cause.partition(" ")
    if code == "EHOSTUNREACH" and addr and _is_private_addr(addr):
        return ("NETWORK DOWN (%s): likely agentd lost macOS Local Network "
                "permission (see the deploy-agentd skill, #805); restarting "
                "the watcher will not help. %s" % (cause, STALE_SESSION_HINT))
    return ("NETWORK DOWN (%s): a restart helps only if the session that "
            "launched the watcher exited or restarted (its network proxy "
            "died): %s" % (cause, NET_RESTART))


# The issues CLI's auth-error line (services/issues-cli/src/errors.ts), at
# the start of a stderr line, possibly wrapped in chalk colour codes.
_AUTH_ERR_RE = re.compile(
    r"^(?:\x1b\[[0-9;]*m)*(?:Error: )?Authentication required", re.M)
NET_DOWN_AFTER = 3  # consecutive ticks with a network error

# Substrings (lowercased) that mark a connection-level failure, from the
# `issues` CLI (node fetch) or urllib.
_NET_MARKERS = (
    "fetch failed", "econnrefused", "econnreset", "enotfound", "etimedout",
    "eai_again", "enetunreach", "ehostunreach", "connection refused",
    "connection reset", "network is unreachable", "no route to host",
    "name or service not known", "nodename nor servname",
    "temporary failure in name resolution",
    "timed out after",  # subprocess.TimeoutExpired on the issues CLI
)


def is_network_error(e):
    """True if `e` looks like a lost network/proxy rather than a bug."""
    if isinstance(e, urllib.error.HTTPError):
        return False
    if isinstance(e, (urllib.error.URLError, ConnectionError, TimeoutError)):
        return True
    text = str(e).lower()
    return any(m in text for m in _NET_MARKERS)


def _issues_kill_line(args, sigkill, stderr):
    """The log line for an `issues` call stopped after ISSUES_TIMEOUT."""
    if isinstance(stderr, bytes):  # TimeoutExpired keeps raw bytes
        stderr = stderr.decode("utf-8", "replace")
    how = "SIGTERM after %gs" % ISSUES_TIMEOUT
    if sigkill:
        how += ", then SIGKILL %gs later" % ISSUES_TERM_GRACE
    # No literal AUTH EXPIRED here: monitors read that as "log in again".
    line = ("issues %s killed with %s: it may have been refreshing the auth "
            "token, so an auth expiry right after may come from this kill"
            % (" ".join(args[:2]), how))
    tail = _log_tail(stderr or "", ISSUES_STDERR_MAX)
    return line + "; stderr: " + tail if tail else line


def _signal_group(p, sig):
    """Send `sig` to the call's process group: the CLI and any children
    it started (start_new_session). Never after the CLI is reaped (its
    pid may be reused)."""
    if p.returncode is not None:
        return
    try:
        os.killpg(p.pid, sig)
    except (ProcessLookupError, PermissionError):
        # Gone, or (macOS: EPERM) only the exited CLI is left: signal it
        # alone; send_signal skips a process that has exited.
        p.send_signal(sig)


def _latest(stderr, older):
    """TimeoutExpired.stderr holds all stderr so far, or None."""
    return stderr if stderr is not None else older


def _close_pipes(p):
    for f in (p.stdout, p.stderr):
        if f is not None:
            f.close()


def _reap(p, stderr):
    """Reap a SIGKILLed call; return its stderr. Output still open after
    ISSUES_REAP_WAIT seconds (a process outside the group holds the
    pipes) is dropped unread. Always reaps, whatever is raised."""
    try:
        return p.communicate(timeout=ISSUES_REAP_WAIT)[1]
    except subprocess.TimeoutExpired as e:
        return _latest(e.stderr, stderr)
    finally:
        _close_pipes(p)
        p.wait()


def _stop_issues(p, stderr):
    """Stop a running `issues` call; return (sigkill, stderr).

    SIGTERM to its process group first: the call may be refreshing the
    auth token, and on SIGTERM the CLI saves the new tokens before it
    exits, while SIGKILL can lose them after the old refresh token is
    already revoked (#812). SIGKILL only if it is still running
    ISSUES_TERM_GRACE seconds later. Always reaped, pipes closed."""
    _signal_group(p, signal.SIGTERM)
    try:
        # communicate, not wait: the pipes keep draining, so a CLI that
        # writes while it saves its tokens cannot block on a full pipe.
        return False, p.communicate(timeout=ISSUES_TERM_GRACE)[1]
    except subprocess.TimeoutExpired as e:
        stderr = _latest(e.stderr, stderr)
    except BaseException:  # e.g. undecodable output: kill now, still reap
        _signal_group(p, signal.SIGKILL)
        _reap(p, stderr)
        raise
    _signal_group(p, signal.SIGKILL)
    return True, _reap(p, stderr)


def _issues_run(args, log=None):
    """Run `issues args`; return (returncode, stdout, stderr).

    The CLI runs in its own session (process group), stdin /dev/null. A
    call still running after ISSUES_TIMEOUT seconds is stopped by
    _stop_issues; the kill is logged through `log` (one line) and raised
    as IssuesError (a network error). A watcher stopped mid-call
    (SIGTERM, SIGINT, SystemExit) stops the call the same way, unlogged,
    before it exits.

    The own session also means a watcher that is SIGKILLed or crashes,
    or a kill sent to its process group, no longer reaches an in-flight
    call: the CLI runs on alone. It can finish and save a refresh, but a
    hung one keeps the auth lock fresh with its heartbeat until it exits,
    so other `issues` calls wait up to 15 s and then go on unlocked."""
    try:
        p = subprocess.Popen(["issues", *args], stdin=subprocess.DEVNULL,
                             stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                             text=True, start_new_session=True)
    except OSError as e:
        raise IssuesError("issues %s: %s" % (args[0], e))
    try:
        out, err = p.communicate(timeout=ISSUES_TIMEOUT)
        return p.returncode, out, err
    except subprocess.TimeoutExpired as e:
        err = e.stderr
    except BaseException:
        # SIGTERM/SIGINT make the watcher raise SystemExit: a bare SIGKILL
        # here is the mid-refresh kill #812 is about.
        if p.poll() is None:
            _stop_issues(p, None)
        else:
            _close_pipes(p)
        raise
    sigkill, err = _stop_issues(p, err)
    if log:
        log(_issues_kill_line(args, sigkill, err))
    raise IssuesError("issues %s: timed out after %s seconds"
                      % (" ".join(args[:2]), ISSUES_TIMEOUT))


def issues_json(args, opener=None, log=None):
    """Run the `issues` CLI and parse its JSON (preceded by a spinner line).
    `opener` forces the first JSON char ('{' or '['); default: whichever
    comes first. `log(line)` reports a slow call that was killed."""
    returncode, stdout, stderr = _issues_run(args, log)
    # Only a failed call's stderr can mean expired auth: a successful
    # `ticket get` prints ticket text, which may quote the error (#769).
    if returncode != 0 and _AUTH_ERR_RE.search(stderr or ""):
        raise AuthExpired()
    if returncode != 0:
        # stderr only: is_network_error scans this text, and stdout can
        # hold ticket text (#769).
        raise IssuesError("issues %s failed: %s"
                          % (" ".join(args[:2]), (stderr or "")[-300:]))
    stdout = stdout or ""
    if opener:
        i = stdout.find(opener)
    else:
        i = min([x for x in (stdout.find("{"), stdout.find("[")) if x >= 0],
                default=-1)
    if i < 0:
        raise IssuesError("no JSON in `issues %s` output: %s"
                          % (" ".join(args[:2]), stdout[-200:]))
    try:
        return json.loads(stdout[i:])
    except ValueError as e:
        raise IssuesError("bad JSON from `issues %s`: %s"
                          % (" ".join(args[:2]), e))


class Issues:
    """Thin wrapper over the `issues` CLI. `log` gets a line when a slow
    call is killed; the Watcher sets it to its own log (#812)."""

    def __init__(self, project, log=None):
        self.project = project
        self.log = log

    def _run(self, *args):
        return issues_json(args, log=self.log)

    def list_state(self, state):
        """Return [{number, state, blockers:[...]}] for a state."""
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


def parse_instant(v):
    """Epoch seconds for an ISO 8601 instant such as the API's blockedUntil
    ("2026-12-10T15:00:00.000Z"), else None (missing or unparseable: the
    caller treats the ticket as not time-blocked). A value without a zone is
    taken as UTC. Python 3.9's fromisoformat rejects a trailing Z, and
    fractions other than 3 or 6 digits, so both are normalized first."""
    if not isinstance(v, str) or not v.strip():
        return None
    s = v.strip()
    if s[-1] in "Zz":
        s = s[:-1] + "+00:00"
    m = re.match(r"^(.*T\d\d:\d\d:\d\d)\.(\d+)(.*)$", s)
    if m:
        s = "%s.%s%s" % (m.group(1), (m.group(2) + "000000")[:6], m.group(3))
    try:
        d = datetime.datetime.fromisoformat(s)
        if d.tzinfo is None:
            d = d.replace(tzinfo=datetime.timezone.utc)
        # An offset can push year 1 / 9999 out of range (OverflowError).
        return d.timestamp()
    except (ValueError, OverflowError, TypeError):
        return None


def utc_iso(ts):
    """An epoch time as a UTC ISO string for log lines; never raises (an
    out-of-range time is shown as its epoch seconds)."""
    try:
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(ts))
    except (OverflowError, OSError, ValueError, TypeError):
        return "epoch %r" % (ts,)


def _norm(t):
    return {"number": t["number"], "state": t["state"],
            "priority": t.get("priority"),
            "assignee": (t.get("assignee") or {}).get("login"),
            "blockers": [{"number": b.get("number"), "state": b.get("state"),
                          "id": b.get("id"), "title": b.get("title")}
                         for b in (t.get("blockedBy") or [])],
            "labels": [lb["name"] for lb in (t.get("labels") or [])
                       if isinstance(lb, dict) and lb.get("name")],
            # Time block (#854): epoch seconds, or None when unset or
            # unparseable (then the ticket is not time-blocked).
            "blocked_until": parse_instant(t.get("blockedUntil")),
            "blocked_until_zone": t.get("blockedUntilZone"),
            "blocked_until_reason": t.get("blockedUntilReason")}


def blocker_label(b):
    if b.get("number") is not None:
        return "#%s" % b["number"]
    return str(b.get("title") or b.get("id") or "?")


# ---------------------------------------------------------------- session labels

# Per-ticket session settings from ticket labels (#822, #868).
SESSION_MODELS = ("opus", "sonnet", "haiku", "fable")
SESSION_EFFORTS = ("low", "medium", "high", "xhigh", "max")
SESSION_KEYS = ("llm", "model", "effort", "profile", "host")
MANUAL_ONLY = "manual-only"
_MODEL_ID_RE = re.compile(r"claude-[a-z0-9]+(?:[-.][a-z0-9]+)*")
_SESSION_NAME_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,63}")
# Model tiers (#868), cheapest first. A tier names no vendor model: each
# harness maps it (HARNESSES, or `tier_<tier>_<harness>:` in the repo's
# `## Ticket Watcher` section). A tier mapped to None passes no model flag,
# so the profile's own model runs.
MODEL_TIERS = ("fast", "default", "best")
_CLAUDE_FAMILY_TIER = {"haiku": "fast", "sonnet": "default", "opus": "best",
                       "fable": "best"}


def _claude_model_ok(v):
    return v in SESSION_MODELS or (
        len(v) <= 64 and _MODEL_ID_RE.fullmatch(v) is not None)


def _claude_model_tier(v):
    """Tier of a Claude model name or id, for the operator cap. An id's
    family is its second word (`claude-opus-4-7`); an unknown family counts
    as `best`, so the cap fails closed."""
    fam = v if v in SESSION_MODELS else (v.split("-") + [""])[1]
    return _CLAUDE_FAMILY_TIER.get(fam, "best")


# One entry per harness the watcher can drive (#868): the CLI flags its
# sessions take, which models it accepts and their tiers, and its default
# tier mapping. Screen parsing (idle box, dialogs) is keyed on the same
# names (harness_of). model_flag None: the harness takes no model flag, so
# a `model:` label naming a model is held there, and only tiers mapped to
# None (no flag) are accepted.
Harness = collections.namedtuple(
    "Harness", "name model_flag effort_flag model_ok model_tier tiers "
               "prompt_flags")
HARNESSES = {
    CLAUDE: Harness(CLAUDE, "--model", "--effort", _claude_model_ok,
                    _claude_model_tier,
                    {"fast": "haiku", "default": None, "best": "opus"}, ()),
    # agy runs a positional prompt in print mode and exits; -i runs it and
    # keeps the TUI (#831). Its CLI model flag is not confirmed yet, so no
    # model can be picked (only the `default` tier, which passes no flag).
    AGY: Harness(AGY, None, "--effort", lambda v: False, lambda v: "best",
                 {"fast": None, "default": None, "best": None}, ("-i",)),
}


def _model_syntax_ok(v):
    """A `model:` value some harness could take: a tier or a model name any
    registered harness accepts. The per-harness check runs once the harness
    is known (resolve_model)."""
    return v in MODEL_TIERS or any(h.model_ok(v) for h in HARNESSES.values())


def _session_value_ok(key, v):
    if key == "model":
        return _model_syntax_ok(v)
    if key == "effort":
        return v in SESSION_EFFORTS
    if key == "llm":
        return v in HARNESSES
    return _SESSION_NAME_RE.fullmatch(v) is not None  # profile, host


def _clip(v, limit=40):
    """A label value cut for a log line: hold reasons must stay short."""
    return v if len(v) <= limit else v[:limit] + "..."


def session_request(labels):
    """Parse a ticket's label names into session settings (#822, #868), the
    single validator for session labels. Returns (req, reasons): req maps
    each of llm/model/effort/profile/host found to its value, plus
    "manual": True for `manual-only`; reasons lists what is invalid (a key
    given twice, an empty or disallowed value, an unknown harness). Keys
    match case-insensitively; values are kept as-is (stripped). Other labels
    are ignored. Per-harness model checks, host/profile availability and
    the operator cap are checked separately (Watcher._target)."""
    req, reasons, seen = {}, [], set()
    for raw in labels or ():
        if not isinstance(raw, str):
            continue
        label = raw.strip()
        if label.lower() == MANUAL_ONLY:
            req["manual"] = True
            continue
        key, sep, v = label.partition(":")
        key = key.strip().lower()
        if not sep or key not in SESSION_KEYS:
            continue
        v = v.strip()
        if key in seen:
            reasons.append("%s label given more than once" % key)
            req.pop(key, None)
            continue
        seen.add(key)
        if not v:
            reasons.append("empty %s value" % key)
        elif key == "llm" and v not in HARNESSES:
            reasons.append("llm %r is not supported (one of: %s)"
                           % (_clip(v), ", ".join(sorted(HARNESSES))))
        elif not _session_value_ok(key, v):
            reasons.append("%s %r not allowed" % (key, _clip(v)))
        else:
            req[key] = v
    # One line per key: a key repeated three times is reported once.
    reasons = list(collections.OrderedDict.fromkeys(reasons))
    return req, reasons


def session_flags(req, harness=CLAUDE):
    """CLI args for a session request on `harness`: its model flag, then its
    effort flag (#822). `req["model"]` must already be a concrete model (a
    tier resolved, see resolve_model); a harness without the flag gets none."""
    h = HARNESSES[harness]
    flags = []
    if req.get("model") and h.model_flag:
        flags += [h.model_flag, req["model"]]
    if req.get("effort") and h.effort_flag:
        flags += [h.effort_flag, req["effort"]]
    return flags


def tier_rank(tier):
    return MODEL_TIERS.index(tier)


def resolve_model(value, harness, tiers=None):
    """(model, tier, reason) for a `model:` value on `harness` (#868).
    model is the concrete name to pass (None: no flag), tier its tier for
    the cap; reason is the hold reason, else None. `tiers` overrides the
    harness's tier mapping (repo config)."""
    h = HARNESSES[harness]
    if value in MODEL_TIERS:
        mapping = dict(h.tiers)
        mapping.update(tiers or {})
        model = mapping.get(value)
        if model is None:
            if value == "default":
                return None, "default", None
            return None, value, ("model tier %s is not available for "
                                 "harness %s" % (value, harness))
        if not h.model_flag or not h.model_ok(model):
            return None, value, ("model tier %s maps to %r, not a %s model"
                                 % (value, _clip(model), harness))
        # A repo remap (`tier_fast_claude: opus`) must not slip a costlier
        # model past the cap: the tier for the cap is the higher of the
        # label's tier and the mapped model's own (#868 review).
        own = h.model_tier(model)
        return model, max(value, own, key=tier_rank), None
    if not h.model_flag:
        return None, None, ("harness %s takes no model flag (model %r); use "
                            "a model tier" % (harness, _clip(value)))
    if not h.model_ok(value):
        return None, None, ("model %r is not a %s model"
                            % (_clip(value), harness))
    return value, h.model_tier(value), None


def model_cap_reason(model, tier, max_tier=None, allow_models=(),
                     harness=CLAUDE, tier_label=None):
    """Hold reason when the resolved model exceeds the operator cap (#868),
    else None. No model flag (the profile's own model, which the operator
    configured) is always allowed. --max-model-tier caps the tier (for a
    tier label, the higher of it and the mapped model's tier: see
    resolve_model); --allow-model lists the only models a ticket may pick.
    A tier name in that list allows the tier only at the harness's built-in
    mapping, so a repo remap of the tier is not covered by it. Both apply
    when both are set."""
    if model is None and tier in (None, "default"):
        return None
    if max_tier and tier is not None and tier_rank(tier) > tier_rank(max_tier):
        return ("model %s (tier %s) is above the operator cap (tier %s)"
                % (_clip(model or tier), tier, max_tier))
    if allow_models and model not in allow_models and not (
            tier_label in allow_models
            and HARNESSES[harness].tiers.get(tier_label) == model):
        return ("model %s is not in the operator's allowed models (%s)"
                % (_clip(model or tier), ", ".join(sorted(allow_models))))
    return None


def effort_cap_reason(effort, max_effort=None):
    """Hold reason when `effort` is above the operator's --max-effort."""
    if effort and max_effort and \
            SESSION_EFFORTS.index(effort) > SESSION_EFFORTS.index(max_effort):
        return ("effort %s is above the operator cap (effort %s)"
                % (effort, max_effort))
    return None


def profile_base(profile):
    """The watcher profile without its harness suffix (#868):
    `claude-cadence-claude` -> `claude-cadence`. A profile without a known
    suffix is its own base."""
    p = profile or ""
    for name in sorted(HARNESSES, key=len, reverse=True):
        if p.endswith("-" + name):
            return p[:-len(name) - 1]
    return p


def harness_profile(harness, own_profile, config=None, own_harness=None):
    """Profile that `llm:<harness>` runs (#868): the repo's
    `profile_<harness>:` (Ticket Watcher section), else the watcher's own
    profile when it already runs that harness (`own_harness`, by default
    from its name), else `<base>-<harness>` from the watcher's profile."""
    cfg = (config or {}).get("profile_" + harness)
    if cfg:
        return cfg
    if (own_harness or harness_of(own_profile)) == harness:
        return own_profile
    base = profile_base(own_profile)
    if not base or base in HARNESSES:  # a bare `agy` / `claude` profile
        return harness
    return "%s-%s" % (base, harness)


# Keys of the repo's `## Ticket Watcher` section (#868).
_WATCHER_CFG_RE = re.compile(
    r"(default_(llm|model|effort)(_(lead|refine))?"
    r"|profile_[a-z0-9]+|tier_(fast|default|best)_[a-z0-9]+)")


def read_watcher_config(directory="."):
    """(file, {key: value}) from the repo's `## Ticket Watcher` section
    (#868), same file precedence as every repo section (docs/repo-config.md).
    Only known keys are kept. Values are validated where used, so a bad
    one holds the tickets it applies to (fail closed)."""
    name, lines = read_repo_config_section("Ticket Watcher", directory)
    if lines is None:
        return None, {}
    cfg = {}
    for line in lines:
        key, sep, _ = line.partition(":")
        if sep and _WATCHER_CFG_RE.fullmatch(key) and key not in cfg:
            v = config_key([line], key)
            if v:
                cfg[key] = v
    return name, cfg


def session_defaults(config, mode):
    """Repo defaults for `mode` (#868): `default_<k>_<mode>` over
    `default_<k>`, for llm, model and effort."""
    out = {}
    for k in ("llm", "model", "effort"):
        v = config.get("default_%s_%s" % (k, mode)) or config.get(
            "default_" + k)
        if v:
            out[k] = v
    return out


def _agent_online(a):
    return bool(a.get("online", True))


def _agent_has(a, profile):
    return not profile or profile in (a.get("profiles") or {})


def hosts_with(agents, profile):
    """Names of online agents having `profile` (any agent when None)."""
    return [a["name"] for a in agents
            if _agent_online(a) and _agent_has(a, profile)]


def pick_host(agents, profile, explicit=None, prefer=None):
    """Host for a session of `profile` (#822), never exiting. `explicit`
    must be a known, online agent having the profile. Otherwise `prefer`
    (the watcher's own host) when it is online with the profile, else the
    single online agent having it. Returns (host, None) or (None, reason)."""
    if explicit:
        a = next((a for a in agents if a.get("name") == explicit), None)
        if a is None:
            return None, "host %s is unknown" % explicit
        if not _agent_online(a):
            return None, "host %s is offline" % explicit
        if not _agent_has(a, profile):
            return None, "host %s has no profile %s" % (explicit, profile)
        return explicit, None
    cands = hosts_with(agents, profile)
    if prefer is not None and prefer in cands:
        return prefer, None
    if len(cands) == 1:
        return cands[0], None
    if not cands:
        if any(_agent_has(a, profile) for a in agents):
            return None, "profile %s is on no online host" % profile
        return None, "profile %s is unknown" % profile
    return None, ("profile %s is on several online hosts (%s); add a host "
                  "label" % (profile, ", ".join(cands)))


def normalize_repo(repo):
    """Repo URL compared like agent-hub's normalizeRepoFilter: lower case,
    no `.git` / trailing `/`, github.com URLs as `owner/repo`, other URLs
    without their scheme."""
    s = (repo or "").lower()
    if s.endswith(".git"):
        s = s[:-4]
    if s.endswith("/"):
        s = s[:-1]
    for p in ("https://github.com/", "http://github.com/"):
        if s.startswith(p):
            return s[len(p):]
    for p in ("https://", "http://"):
        if s.startswith(p):
            return s[len(p):]
    return s


def _profile_info(agents, host, profile):
    a = next((a for a in agents if a.get("name") == host), None)
    info = ((a or {}).get("profiles") or {}).get(profile)
    return info if isinstance(info, dict) else None


def profile_allowed(agents, profile, host, own_host, own_profile, allow=()):
    """None when a `profile:` label may name `profile` on `host` (#822),
    else the hold reason. Allowed: the watcher's own profile on its own
    host, an --allow-profile name, or a non-shell profile on `host` for the
    same (non-empty) repo as the watcher's own profile on its own host.
    Generic (no repo) and shell profiles need --allow-profile; so does a
    same-named profile on another host that fails the repo/shell rule."""
    if profile in allow or (profile == own_profile and host == own_host):
        return None
    own = _profile_info(agents, own_host, own_profile) or {}
    mine = normalize_repo(own.get("repo"))
    info = _profile_info(agents, host, profile) or {}
    if mine and normalize_repo(info.get("repo")) == mine \
            and info.get("type") != "shell":
        return None
    return ("profile %s is not allowed (not this repo's; see --allow-profile)"
            % profile)


def hub_harness(agents, profile, host=None):
    """The harness agentd reports for `profile` (#869), from hub /agents
    profile info: its `harness` on `host` when that host has the profile,
    else the one every host having it agrees on. None when the hub does not
    say (an older agentd or hub, an unknown CLI) or hosts disagree."""
    if not profile:
        return None
    if host is not None:
        info = _profile_info(agents, host, profile)
        if info is not None:
            return _harness_field(info)
    seen = set()
    for a in agents or ():
        if not _agent_online(a or {}):
            continue
        info = ((a or {}).get("profiles") or {}).get(profile)
        if isinstance(info, dict):
            seen.add(_harness_field(info))
    return seen.pop() if len(seen) == 1 else None


def _harness_field(info):
    h = info.get("harness")
    if isinstance(h, str) and re.fullmatch(r"[a-z][a-z0-9_-]{0,31}", h):
        return h
    return None


def harness_candidates(agents, harness, own_host, own_profile, host=None):
    """Profiles that run `harness` per the hub (#869), for `llm:<harness>`:
    the same-repo, non-shell profiles (profile_allowed's repo rule) whose
    hub harness is `harness`, on `host` when given, else on the watcher's
    own host when it has any, else on any online host. Sorted; empty when
    the watcher's own profile has no repo or no profile reports it."""
    own = _profile_info(agents, own_host, own_profile) or {}
    mine = normalize_repo(own.get("repo"))
    if not mine:
        return []

    def on(a):
        # Names come from agentd: only label-safe ones (no log forging).
        return sorted(
            name for name, info in ((a or {}).get("profiles") or {}).items()
            if isinstance(name, str) and _SESSION_NAME_RE.fullmatch(name)
            and isinstance(info, dict) and info.get("type") != "shell"
            and normalize_repo(info.get("repo")) == mine
            and _harness_field(info) == harness)

    by_host = {a.get("name"): on(a) for a in agents or ()
               if _agent_online(a)}
    if host is not None:
        return by_host.get(host, [])
    if by_host.get(own_host):
        return by_host[own_host]
    return sorted({p for ps in by_host.values() for p in ps})


# ---------------------------------------------------------------- watcher

IDLE, WORKING, PERMISSION, HUMAN, UNKNOWN = (
    "idle", "working", "permission", "human", "unknown")
MAX_PEEKS_PER_TICK = 10
# The hub's "running, not waiting" is unreliable (#765): a session can sit on
# a permission dialog or an idle box while the hub says it is working. Peek
# such a session at most this often (seconds); peek it every tick while its
# screen shows it stalled at the idle box.
WORK_PEEK_INTERVAL = 60
NUDGE_INTERVAL = 10 * 60  # seconds between nudges to one session
HOLD_REMIND = 30 * 60  # seconds between "launches still on hold" reminders
# Launch order within a tick (#772): orphans, then by priority, then number.
PRIORITY_RANK = {"HIGHEST": 0, "HIGH": 1, "MEDIUM": 2, "LOW": 3, "LOWEST": 4}
# An orphan candidate of our own holds a slot for its grace plus this long.
ORPHAN_RESERVE_SLACK = 5 * 60


def is_live(sess):
    """Hub session that holds a slot: anything not stopped/error."""
    return sess.get("state") not in ("stopped", "error")
NUDGE_TEXT = (
    "Follow the /lead skill prompt through every remaining phase without "
    "stopping for confirmation. You own CI and QA: check CI yourself "
    "(`gh pr checks <PR> --watch`), run the QA required by the QA Triggers "
    "yourself, merge when green, and finish cleanup. Stop only for a genuine "
    "product decision.")


class EnterUnsent(Exception):
    """Text was sent but the separate Enter input failed (after retry)."""


def _is_nudge_text(unsent):
    flat = re.sub(r"\s+", "", unsent)
    return bool(flat) and re.sub(r"\s+", "", NUDGE_TEXT).startswith(flat)


CODE_UPDATED_MSG = "CODE UPDATED on disk: restart the watcher to pick up changes"
CODE_REMOVED_MSG = ("CODE UPDATED on disk (source removed): restart the "
                    "watcher from the repo root to pick up changes")
CWD_GONE_MSG = "CWD GONE: restart the watcher from the repo root"


def _sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


class StaleCheck:
    """Notice when this running process no longer matches the disk (#773).

    A long-running watcher keeps executing the code it started with, so
    fixes merged later never reach it; and if it was started from a feature
    worktree that is later removed, every subprocess inherits a deleted cwd.
    check() returns the set of problems seen now: "code" (source changed or
    removed), "cwd" (the start directory is gone or replaced)."""

    def __init__(self, source, cwd=None):
        self.source = os.path.abspath(source)
        self.cwd = cwd if cwd is not None else os.getcwd()
        st = os.stat(self.source)
        self._stat = (st.st_mtime_ns, st.st_size)
        self._hash = _sha256(self.source)
        cst = os.stat(self.cwd)
        self._cwd_id = (cst.st_dev, cst.st_ino)

    def code_changed(self):
        """'removed', 'changed' or None. A touch alone is not a change."""
        try:
            st = os.stat(self.source)
        except FileNotFoundError:
            return "removed"
        if (st.st_mtime_ns, st.st_size) == self._stat:
            return None
        try:
            h = _sha256(self.source)
        except FileNotFoundError:
            return "removed"
        if h == self._hash:
            self._stat = (st.st_mtime_ns, st.st_size)  # touched only
            return None
        return "changed"

    def cwd_gone(self):
        try:
            st = os.stat(self.cwd)
        except (FileNotFoundError, NotADirectoryError):
            return True
        # Same path, new directory (worktree removed and re-created): the
        # process still sits in the deleted one.
        return (st.st_dev, st.st_ino) != self._cwd_id

    def check(self):
        found = set()
        if self.code_changed():
            found.add("code")
        if self.cwd_gone():
            found.add("cwd")
        return found

    def reexec_ready(self):
        """True when the new source is present, compiles and the cwd is
        intact, so re-executing it is safe."""
        if self.code_changed() != "changed" or self.cwd_gone():
            return False
        try:
            with open(self.source, "rb") as f:
                compile(f.read(), self.source, "exec")
        except (OSError, SyntaxError, ValueError):
            return False
        return True


class Watcher:
    def __init__(self, mode, hub, issues, host, profile, prefix, state_dir,
                 max_sessions=None, include=(), include_all=False,
                 new_only=False, clock=time.time, log=None, peek=None, orphans=True,
                 nudge_after=10, sleep=time.sleep, refine_idle_reap=5,
                 orphan_grace=10, merged_pr=None, worked=None,
                 self_login=None, hold=DEFAULT_HOLD, local_work=None,
                 activity_window=30, repo=None, selfcheck=None,
                 reexec_on_update=False, allow_profiles=(),
                 watcher_config=None, max_model_tier=None, allow_models=(),
                 max_effort=None):
        # profile: labels beyond our own repo's profiles (#822)
        self.allow_profiles = set(allow_profiles)
        # The repo's `## Ticket Watcher` keys (#868): harness -> profile
        # map, tier map and per-mode defaults (read_watcher_config).
        self.watcher_config = dict(watcher_config or {})
        self.defaults = session_defaults(self.watcher_config, mode)
        # Operator cap on the models a ticket (or a repo default) may pick.
        if max_model_tier is not None and max_model_tier not in MODEL_TIERS:
            raise ValueError("max_model_tier must be one of %s, got %r"
                             % (", ".join(MODEL_TIERS), max_model_tier))
        self.max_model_tier = max_model_tier
        self.allow_models = set(allow_models)
        if max_effort is not None and max_effort not in SESSION_EFFORTS:
            raise ValueError("max_effort must be one of %s, got %r"
                             % (", ".join(SESSION_EFFORTS), max_effort))
        self.max_effort = max_effort
        # selfcheck: StaleCheck (or None); logs CODE UPDATED / CWD GONE (#773)
        self.selfcheck = selfcheck
        self.reexec_on_update = reexec_on_update
        self.reexec_failed = False
        if merged_pr is None and orphans and mode == "lead":
            merged_pr = gh_merged_pr
        if worked is None and mode == "lead":
            worked = WorkSignals()
        if local_work is None and orphans and mode == "lead":
            local_work = LocalWorkSignals(clock=clock, window=activity_window,
                                          repo=repo)
        # local_work(n, ours) -> reason when #n looks worked outside a lead
        # session on this machine (worktree/process/commit activity), else
        # None. Raises when unknown (fail closed). Orphans only (#762).
        self.local_work = local_work
        assert mode in ("refine", "lead")
        self.mode, self.hub, self.issues = mode, hub, issues
        self.host, self.profile, self.prefix = host, profile, prefix
        self.source = "BACKLOG" if mode == "refine" else "REFINED"
        # `is None`, not `or`: a deliberate value is never replaced (#863)
        self.max = DEFAULT_MAX[mode] if max_sessions is None else max_sessions
        if self.max < 1:
            raise ValueError("max_sessions must be at least 1, got %r"
                             % self.max)
        self.include = set(include)
        self.include_all = include_all
        # new_only: tickets already in the source state at first start are
        # a baseline that is not launched unless in `include` (#833). By
        # default every existing ticket is worked.
        self.new_only = new_only
        self._restart_requeued = False  # once per process (#833)
        self.clock = clock
        self.orphans = orphans and mode == "lead"
        self.nudge_after = nudge_after  # minutes
        self.refine_idle_reap = refine_idle_reap  # minutes
        self.orphan_grace = orphan_grace  # minutes
        self.merged_pr = merged_pr  # merged_pr(n) -> merged PR number or None
        # worked(n) -> reason string when a remote `n-*` branch or an open PR
        # for #n exists, else None. Raises when unknown (fail closed).
        self.worked = worked
        self.self_login = self_login  # our issues login (assignee check)
        # regexes; a permission prompt whose command matches is never approved
        self.hold = [re.compile(p) for p in hold]
        self._worked_reason = {}  # n -> reason last logged (in memory)
        self._all_sessions = None  # hub.all_sessions(), cached per tick
        self._agents = None  # hub.agents() (or its error), cached per tick
        # The hub harness of our own profile on our host (#869), learned
        # once at startup (learn_own_harness), so unlabeled launches still
        # make no /agents call. None: the hub did not say.
        self.own_hub_harness = None
        self.sleep = sleep
        self.peek = peek  # peek(host, sid) -> raw screen; may raise PeekUnavailable
        self.state_dir = state_dir
        self.state_path = os.path.join(state_dir, "state.json")
        self._log = log or self._file_log
        # A killed slow `issues` call is logged to our log (#812).
        if getattr(issues, "log", False) is None:
            issues.log = self.log
        self.auth_logged = False
        self._auth_hit = False
        self._auth_ticks = 0  # ticks that hit AUTH EXPIRED this outage
        self._net_hit = False
        self._net_unknown = False
        self._net_fails = 0
        self._net_text = ""  # latest network error text this outage
        self.net_logged = False
        self._once = set()
        self._peeks = 0
        self._hold = False  # launches held: a session is BLOCKED (#736)
        self._hold_logged = 0.0
        self._live_adopted = False  # startup adoption done (#772)
        # Time blocks (#854), in memory: n -> blocked_until last logged, and
        # n -> blocked_until of a live session adoption skipped (adoption
        # runs again once that block expires).
        self._time_blocks = {}
        self._adopt_deferred = {}
        self._tick_ip = None
        # host -> our-named live sessions not tracked (#822: every host
        # whose list was loaded this tick)
        self._live_untracked = {}
        self._own_re = re.compile(r"^%s-%s-(\d+)$"
                                  % (re.escape(prefix), re.escape(mode)))
        self.s = {"seen": [], "queue": [], "tracked": {}, "launches": {},
                  "baselined": False, "orphans": [],
                  "orphan_candidates": {}, "adopted": [],
                  "orphan_dead": {}, "merged_skip": {}}
        self.load()

    # -- persistence / logging
    def _file_log(self, msg):
        line = "%s %s" % (time.strftime("%Y-%m-%d %H:%M:%S"), msg)
        print(line, flush=True)

    def log(self, msg):
        self._log(msg)

    def log_once(self, key, msg):
        if key not in self._once:
            self._once.add(key)
            self.log(msg)

    def load(self):
        try:
            with open(self.state_path) as f:
                self.s.update(json.load(f))
        except FileNotFoundError:
            pass
        self.s.setdefault("orphans", [])
        # Candidate times and dead-screen marks from before a restart say
        # nothing about now: the grace and the 2-peek rule start afresh.
        oc = self.s.get("orphan_candidates")
        if not isinstance(oc, (list, dict)):
            oc = []
        self.s["orphan_candidates"] = {str(n): self.clock() for n in oc}
        self.s["orphan_dead"] = {}
        if not isinstance(self.s.get("merged_skip"), dict):
            self.s["merged_skip"] = {}
        if not isinstance(self.s.get("adopted"), list):
            self.s["adopted"] = []
        # Idle time from before a restart is unknown: start counting afresh.
        now = self.clock()
        for tr in self.s["tracked"].values():
            if tr.get("idle_since") is not None:
                tr["idle_since"] = now

    def save(self):
        if not os.path.isdir(self.state_dir):
            os.makedirs(self.state_dir, mode=0o700, exist_ok=True)
            os.chmod(self.state_dir, 0o700)
        tmp = self.state_path + ".tmp"
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        os.fchmod(fd, 0o600)  # an older tmp may have been created 0644
        with os.fdopen(fd, "w") as f:
            json.dump(self.s, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, self.state_path)

    def persist(self):
        """Save now (after a launch/untrack, #772): a watcher killed later in
        the tick must not lose it. Errors are logged, never raised."""
        try:
            self.save()
        except Exception as e:
            self.log("save error: %r" % (e,))

    def _untrack(self, key):
        del self.s["tracked"][key]
        self.persist()

    def name(self, n):
        return "%s-%s-%d" % (self.prefix, self.mode, n)

    def own_number(self, name):
        """Ticket number of a session named like ours (prefix-mode-N)."""
        m = self._own_re.match(name or "")
        return int(m.group(1)) if m else None

    # -- per-ticket session settings (#822)
    def _hub_agents(self):
        """hub.agents(), fetched at most once per tick (an error too)."""
        if self._agents is None:
            try:
                self._agents = self.hub.agents()
            except Exception as e:
                self._agents = e
            else:
                try:
                    self._note_own_harness(self._agents)
                except Exception:  # a malformed list: keep what we know
                    pass
        if isinstance(self._agents, Exception):
            raise self._agents
        return self._agents

    def _mapped_harnesses(self, profile):
        return [h for h in sorted(HARNESSES) if profile
                and self.watcher_config.get("profile_" + h) == profile]

    def _tracked_harness(self, tr):
        """The harness a tracked session runs: the stored one (#868), else
        from its profile on its host (an entry saved before #868; #869:
        the hub's harness first)."""
        return tr.get("harness") or self.harness_of(
            tr.get("profile") or self.profile, tr.get("host"))

    def learn_own_harness(self):
        """Startup (#869): ask the hub which harness the watcher's own
        profile runs on its host (agentd's `harness:`, else inferred from
        the command). Logs where harness_of will take it from; a failed
        lookup or an older hub leaves the repo config and the name rule."""
        try:
            agents = self.hub.agents()
        except Exception as e:
            self.log("hub agents lookup failed (%s): harness of profile %s "
                     "from the repo config or its name"
                     % (type(e).__name__, self.profile))
            return None
        self.own_hub_harness = hub_harness(agents, self.profile, self.host)
        self._log_own_harness()
        return self.own_hub_harness

    def _log_own_harness(self):
        h = self.own_hub_harness
        if h and h not in HARNESSES:
            self.log("warning: profile %s runs harness %s (from the hub), "
                     "which the watcher cannot drive: tickets for it are "
                     "held" % (self.profile, h))
        elif h:
            self.log("profile %s runs harness %s (from the hub)"
                     % (self.profile, h))
        else:
            self.log("hub reports no harness for profile %s: %s from the "
                     "repo config or its name"
                     % (self.profile, self.harness_of(self.profile)))

    def _note_own_harness(self, agents):
        """Refresh own_hub_harness from an /agents list fetched anyway
        (#869), so a hub that was down or older at startup, or a changed
        agentd `harness:`, is picked up without an extra call. Only when our
        host lists our profile; logged when it changes."""
        if not isinstance(agents, list) or _profile_info(
                agents, self.host, self.profile) is None:
            return
        h = hub_harness(agents, self.profile, self.host)
        if h != self.own_hub_harness:
            self.own_hub_harness = h
            self._log_own_harness()

    def harness_of(self, profile, host=None):
        """The harness a profile runs. First the hub's (#869: agentd's
        `harness:` setting, else inferred from its command), on `host` when
        given: for our own profile as learned at startup, for others from
        this tick's /agents when already fetched. Then the repo's Ticket
        Watcher section, the harness whose `profile_<harness>:` maps to it
        (#868), else its name (harness_of: `agy`/`*-agy` is agy). A profile
        the repo maps to two harnesses is held in _target; here the name
        rule decides."""
        h = None
        if profile and profile == self.profile and host in (None, self.host):
            h = self.own_hub_harness
        if not h and isinstance(self._agents, list):
            h = hub_harness(self._agents, profile, host)
        if h:
            return h
        mapped = self._mapped_harnesses(profile)
        if len(mapped) == 1:
            return mapped[0]
        return harness_of(profile)

    def _target(self, t):
        """Where and how ticket t's session runs (#822, #868). Precedence:
        labels > the repo's Ticket Watcher defaults > the watcher's
        --profile. Returns (target, reasons). target has host, profile,
        harness, flags, model, tier, effort, manual and labeled (anything
        differs from the watcher's own launch); it is None when the labels
        (or a default they rely on) are invalid, conflict or exceed the
        operator cap (reasons says why: fail closed, never the default). A
        manual-only ticket gets a target with manual set and nothing
        resolved. A ticket that resolves to the watcher's own profile with
        no host label gets the watcher's host without any hub call."""
        req, reasons = session_request((t or {}).get("labels"))
        if req.get("manual"):
            return {"manual": True, "labeled": True, "host": None,
                    "profile": None, "flags": []}, []
        if reasons:
            return None, reasons
        dflt, cfg = self.defaults, self.watcher_config
        if "profile" in req or "host" in req:
            # Fetched below anyway; first, so harness_of sees the hub's
            # harness (#869). A failure is reported there.
            try:
                self._hub_agents()
            except Exception:
                pass
        if "profile" in req:
            profile = req["profile"]
            harness = self.harness_of(profile, req.get("host"))
            if req.get("llm") and req["llm"] != harness:
                return None, ["llm:%s conflicts with profile %s (harness %s)"
                              % (req["llm"], profile, harness)]
        else:
            harness = req.get("llm") or dflt.get("llm") \
                or self.harness_of(self.profile)
            if harness not in HARNESSES and not (req.get("llm")
                                                 or dflt.get("llm")):
                # Our own profile, per the hub (#869): e.g. codex.
                return None, ["harness %s of profile %s is not supported"
                              % (harness, self.profile)]
            if harness not in HARNESSES:  # only a repo default gets here
                return None, ["repo default_llm %r is not supported"
                              % _clip(harness)]
            profile = harness_profile(harness, self.profile, cfg,
                                      self.harness_of(self.profile))
            if _SESSION_NAME_RE.fullmatch(profile) is None:
                return None, ["repo profile_%s %r not allowed"
                              % (harness, _clip(profile))]
            if profile != self.profile and not cfg.get("profile_" + harness):
                # The profile the hub says runs it (#869): the same-repo,
                # non-shell one whose hub harness is `harness`. Several:
                # the name rule pick above breaks the tie. An explicit repo
                # profile_<harness> is never swapped; a hub that says it
                # runs another harness holds it below.
                try:
                    agents = self._hub_agents()
                except Exception:
                    agents = None  # reported below
                cands = harness_candidates(agents, harness, self.host,
                                           self.profile, req.get("host")) \
                    if agents is not None else []
                if cands and profile not in cands:
                    if len(cands) > 1:
                        return None, [
                            "llm:%s: several profiles run %s (%s); set "
                            "profile_%s in the repo's Ticket Watcher "
                            "section" % (harness, harness, ", ".join(cands),
                                         harness)]
                    self.log_once(
                        ("hubprof", harness, profile, cands[0]),
                        "llm:%s runs profile %s, which the hub reports "
                        "running %s, instead of %s"
                        % (harness, cands[0], harness, profile))
                    profile = cands[0]
        if harness not in HARNESSES:
            return None, ["harness %s is not supported" % harness]
        if len(self._mapped_harnesses(profile)) > 1:
            return None, ["repo maps profile %s to more than one harness (%s)"
                          % (profile, ", ".join(
                              self._mapped_harnesses(profile)))]
        model = tier = None
        mval = req.get("model") or dflt.get("model")
        if mval and "model" not in req and not _model_syntax_ok(mval):
            # No harness takes it (a typo): hold, as a bad default_effort
            # does, rather than run the profile's model unnoticed.
            return None, ["repo default_model %r not allowed" % _clip(mval)]
        if mval:
            tiers = {x: cfg["tier_%s_%s" % (x, harness)] for x in MODEL_TIERS
                     if cfg.get("tier_%s_%s" % (x, harness))}
            model, tier, why = resolve_model(mval, harness, tiers)
            if why and "model" in req:
                return None, [why]
            if why:  # a valid default this harness cannot take: no flag
                model = tier = None
            why = model_cap_reason(
                model, tier, self.max_model_tier, self.allow_models,
                harness, mval if mval in MODEL_TIERS else None)
            if why:
                return None, [why]
        effort = req.get("effort") or dflt.get("effort")
        if effort and effort not in SESSION_EFFORTS:  # only a repo default
            return None, ["repo default_effort %r not allowed"
                          % _clip(effort)]
        why = effort_cap_reason(effort, self.max_effort)
        if why:
            return None, [why]
        flags = session_flags({"model": model, "effort": effort}, harness)
        tgt = {"manual": False, "host": self.host, "profile": profile,
               "harness": harness, "flags": flags, "model": model,
               "tier": tier, "effort": effort,
               "tier_label": mval if mval in MODEL_TIERS else None,
               "labeled": any(k in req for k in SESSION_KEYS)
               or profile != self.profile or bool(flags)}
        if profile == self.profile and self.own_hub_harness \
                and self.own_hub_harness != harness:
            # E.g. the repo maps profile_agy to our own Claude profile (#869).
            return None, ["profile %s runs %s per the hub, not %s"
                          % (profile, self.own_hub_harness, harness)]
        if "host" in req or "profile" in req or profile != self.profile:
            try:
                agents = self._hub_agents()
            except Exception as e:
                self._note_net(e)
                return None, ["hub agents lookup failed (%s)"
                              % type(e).__name__]
            host, why = pick_host(agents, profile, req.get("host"),
                                  prefer=self.host)
            hub_h = hub_harness(agents, profile, host) if not why else None
            if hub_h and hub_h != harness:
                # The hub knows better than the repo config or the name
                # (#869): never drive its screen with the wrong rules.
                why = ("profile %s runs %s per the hub, not %s"
                       % (profile, hub_h, harness))
            if not why:
                why = profile_allowed(agents, profile, host,
                                      self.host, self.profile,
                                      self.allow_profiles)
            if why:
                return None, [why]
            tgt["host"] = host
        return tgt, []

    def _time_blocked(self, n, t):
        """True while ticket n has a time block in the future (#854): it is
        not launched, relaunched, taken for an orphan or adopted. Logged
        once per blocked_until value; the first check after the block
        expires (or is cleared) logs that once and returns False."""
        until = (t or {}).get("blocked_until")
        if until is not None and self.clock() < until:
            if self._time_blocks.get(n) != until:
                self._time_blocks[n] = until
                extra = []
                # Ticket fields: one log-safe line each (no log forging).
                zone = _log_safe((t or {}).get("blocked_until_zone") or "")
                reason = _log_safe(
                    (t or {}).get("blocked_until_reason") or "")
                if zone:
                    extra.append("set in %s" % _clip(zone, 64))
                if reason:
                    extra.append("reason: %s" % _clip(reason, 200))
                self.log("#%d blocked until %s%s"
                         % (n, utc_iso(until),
                            " (%s)" % "; ".join(extra) if extra else ""))
            return True
        if n in self._time_blocks:
            del self._time_blocks[n]
            self.log("#%d time block expired" % n if until is not None
                     else "#%d time block cleared" % n)
        return False

    def _log_held(self, n, reasons):
        self.log_once(("labels-held", n, tuple(reasons)),
                      "#%d held: invalid session labels (%s)"
                      % (n, "; ".join(reasons)))

    def _host_of(self, tr):
        """Host of a tracked session; entries from before #822 have none."""
        return tr.get("host") or self.host

    # -- tick
    def tick(self):
        self._peeks = 0
        for sig in (self.worked, self.local_work):
            new_tick = getattr(sig, "new_tick", None)
            if new_tick:
                new_tick()
        self._all_sessions = None
        self._agents = None
        self._live_untracked = {}
        self._auth_hit = False
        self._net_hit = False
        self._net_unknown = False
        try:
            self._tick()
        except AuthExpired:
            self._log_auth()
        except Exception as e:  # never die
            if self._note_net(e):
                # One line per outage: error text may vary between ticks.
                self.log_once(("tickerr", "net"), "tick error: %r" % (e,))
            else:
                self._net_unknown = True  # tick did not succeed
                self.log_once(("tickerr", repr(e)), "tick error: %r" % (e,))
        else:
            if not self._auth_hit:
                self._auth_ok()
        finally:
            if self._auth_hit:
                self._count_auth_tick()
            self._update_net()
            self._check_self()
            try:
                self.save()
            except Exception as e:
                self.log("save error: %r" % (e,))

    def _check_self(self):
        """Log once per process when the source or cwd changed (#773)."""
        if not self.selfcheck:
            return
        try:
            found = self.selfcheck.check()
        except Exception as e:  # never die
            self.log_once(("selfcheck", repr(e)),
                          "self-check error: %r" % (e,))
            return
        if "code" in found and not self.will_reexec():
            removed = not os.path.exists(self.selfcheck.source)
            self.log_once(("selfcheck", "code"),
                          CODE_REMOVED_MSG if removed else CODE_UPDATED_MSG)
        if "cwd" in found:
            self.log_once(("selfcheck", "cwd"),
                          "%s (started in %s)" % (CWD_GONE_MSG,
                                                  self.selfcheck.cwd))

    def will_reexec(self):
        """True when main() should re-exec now (--reexec-on-update). Then
        the restart prompt is not logged: the watcher restarts itself, and
        a human restart would race it. A failed exec is never retried."""
        if not (self.reexec_on_update and self.selfcheck) or self.reexec_failed:
            return False
        try:
            return self.selfcheck.reexec_ready()
        except Exception:
            return False

    def _note_net(self, e):
        """Record a network error seen anywhere in this tick."""
        if is_network_error(e):
            self._net_hit = True
            self._net_text = str(e)
            return True
        return False

    def _update_net(self):
        if self._net_hit:
            self._net_fails += 1
            if self._net_fails >= NET_DOWN_AFTER and not self.net_logged:
                self.net_logged = True
                self.log(net_down_message(self._net_text))
            return
        if self._net_unknown:
            return
        self._net_fails = 0
        self._net_text = ""
        self._once.discard(("tickerr", "net"))
        if self.net_logged:
            self.net_logged = False
            self.log(NET_RESTORED_MSG)

    def _log_auth(self):
        self._auth_hit = True
        if not self.auth_logged:
            self.auth_logged = True
            self.log(AUTH_MSG)

    def _count_auth_tick(self):
        """Count a tick that hit AUTH EXPIRED. While it lasts, the line is
        repeated with the count every AUTH_REPEAT_TICKS ticks."""
        self._auth_ticks += 1
        n = self._auth_ticks
        if n > 1 and n % AUTH_REPEAT_TICKS == 0:
            self.log(auth_still_message(n))

    def _auth_ok(self):
        """A clean tick with no AUTH EXPIRED: end the outage, if any."""
        self.auth_logged = False
        n, self._auth_ticks = self._auth_ticks, 0
        if n:
            self.log("%s after %d tick%s"
                     % (AUTH_RESTORED_MSG, n, "" if n == 1 else "s"))

    def _tick(self):
        self._tick_ip = None  # IN_PROGRESS tickets, if listed this tick
        if not self._live_adopted:
            try:
                self._adopt_live()
                self._live_adopted = True
            except AuthExpired:
                raise
            except Exception as e:  # retried next tick; the cap still counts
                self._note_net(e)  # live sessions (_launch_queue)
                self.log_once(("adopterr", repr(e)),
                              "startup adoption skipped (hub sessions: %r), "
                              "retrying next tick" % (e,))
        if self.mode == "lead" and not self.self_login:
            self.log_once(("noself",), "own issues login unknown: "
                          "assigned tickets are not launched (pass "
                          "--self-login)")
        src = self.issues.list_state(self.source)
        nums = sorted(t["number"] for t in src)
        seen = set(self.s["seen"])
        new_only = self.new_only and not self.include_all
        inc = self.include if new_only else set(nums)
        if self.new_only and self.include_all:
            self.log_once(("incall-newonly",), "--include all overrides "
                          "--new-only: every existing %s ticket is queued"
                          % self.source)
        elif not self.new_only and self.include:
            self.log_once(("inc-ignored",), "--include %s has no effect "
                          "without --new-only: every existing %s ticket is "
                          "queued" % (",".join(str(n) for n in
                                               sorted(self.include)),
                                      self.source))
        if not self.s["baselined"]:
            self.s["baselined"] = True
            self._restart_requeued = True
            self.s["seen"] = sorted(nums)
            if new_only:
                self.log("baseline (not launched): %s" % nums)
                skipped = [n for n in nums if n not in inc]
                if skipped:
                    self.log("%d existing %s tickets NOT launched; restart "
                             "with --include %s (or without --new-only)"
                             % (len(skipped), self.source,
                                ",".join(str(n) for n in skipped)))
            else:
                self.log("baseline: %d existing %s tickets queued: %s"
                         % (len(nums), self.source, nums))
            for n in sorted(inc & set(nums)):
                self._enqueue(n)
        else:
            for n in nums:
                if n not in seen:
                    seen.add(n)
                    self._enqueue(n)
            self.s["seen"] = sorted(seen)
            # Restart on a state dir baselined earlier: queue the existing
            # tickets that were skipped then. Any ticket ever launched is in
            # `launches` (so one at the 3-launch cap stays blocked). Once
            # per process: a ticket dropped from the queue later (e.g. its
            # session already exists) is not re-queued every tick.
            if not self._restart_requeued:
                self._restart_requeued = True
                req = [n for n in sorted(inc & set(nums))
                       if str(n) not in self.s["launches"]
                       and n not in self.s["queue"]
                       and str(n) not in self.s["tracked"]]
                if req:
                    self.log("restart: %d existing %s tickets never launched, "
                             "queued: %s" % (len(req), self.source, req))
                for n in req:
                    self._enqueue(n)
        extra = {}
        if self.orphans:
            self.log_once(("orphan-startup",),
                          "orphan relaunch enabled (IN_PROGRESS tickets with "
                          "no session are relaunched after %g min grace; "
                          "disable with --no-orphans)" % self.orphan_grace)
            try:
                extra = self._find_orphans()
            except AuthExpired:
                raise
            except Exception as e:
                self.log_once(("orphanerr", repr(e)),
                              "orphan scan error: %r" % (e,))
        self._time_block_upkeep(src, self._tick_ip)
        try:
            self._launch_queue(src, extra)
        except AuthExpired:
            raise
        except Exception as e:
            self._note_net(e)
            self.log_once(("launchq", repr(e)), "launch error: %r" % (e,))
        self._service_tracked()

    def _time_block_upkeep(self, src, ip):
        """Per tick (#854), with this tick's ticket lists: `src` (the
        source state) and `ip` (IN_PROGRESS, or None when not listed).

        Prune: a ticket no longer in any list this tick (closed, deleted,
        moved to a state this mode does not work) leaves `_time_blocks`
        and `_adopt_deferred` silently, so neither grows without bound.
        Only with complete data: when IN_PROGRESS was not listed in lead
        mode, nothing is pruned, so an IN_PROGRESS ticket's block is not
        forgotten (and re-logged) for a tick.

        Deferred adoption: live sessions left alone for a time block are
        adopted once the block expires, or earlier when this tick's data
        shows it cleared or moved to the past. Only those tickets:
        adoption of anything else stays startup-only."""
        now = self.clock()
        cur = {t["number"]: t for t in (ip or [])}
        cur.update({t["number"]: t for t in src})
        if ip is not None or self.mode != "lead":  # this tick's data is complete
            for d in (self._time_blocks, self._adopt_deferred):
                for n in [n for n in d if n not in cur]:
                    del d[n]
        due = set()
        for n, u in self._adopt_deferred.items():
            cu = cur[n].get("blocked_until") if n in cur else u
            if now >= u or cu is None or now >= cu:
                due.add(n)
        if not due or not self._live_adopted:
            return
        try:
            for n in due:
                self._adopt_deferred.pop(n, None)
            self._adopt_live(only=due)
        except AuthExpired:
            raise
        except Exception as e:  # retried next tick
            for n in due:
                self._adopt_deferred.setdefault(n, now)
            self._note_net(e)
            self.log_once(("tb-adopterr", repr(e)),
                          "adoption after time block skipped (%r), "
                          "retrying next tick" % (e,))

    def _find_orphans(self):
        """IN_PROGRESS tickets with no tracked entry and no live hub session of
        the expected name are queued for a normal relaunch once they have been
        orphan candidates for `orphan_grace` minutes (and on at least two
        consecutive ticks). Returns {n: ticket} for every queued orphan.

        Hub `stopped` is never trusted: a same-name session that is not
        hub-stopped means not an orphan; a hub-stopped one is peeked and only
        counts as dead when the screen positively shows a shell prompt (a
        blank or unavailable peek is unknown = not an orphan). A ticket whose
        PR is already merged is never relaunched."""
        ip_list = self.issues.list_state("IN_PROGRESS")
        self._tick_ip = ip_list
        ip = {t["number"]: t for t in ip_list}
        # A time-blocked ticket (#854) is not an orphan: its lead ended on
        # purpose and the watcher relaunches it once the block expires
        # (after the usual candidate ticks and grace).
        blocked = {n for n in sorted(ip)
                   if str(n) not in self.s["tracked"]
                   and self._time_blocked(n, ip[n])}
        keep = []
        for n in self.s["orphans"]:
            if n in ip and str(n) not in self.s["tracked"] \
                    and n not in blocked:
                keep.append(n)
            else:
                if n in self.s["queue"]:
                    self.s["queue"].remove(n)
        self.s["orphans"] = keep
        self.s["adopted"] = [n for n in self.s["adopted"] if n in ip]
        self.s["merged_skip"] = {k: v for k, v in self.s["merged_skip"].items()
                                 if int(k) in ip}
        prev_dead = self.s["orphan_dead"]
        self.s["orphan_dead"] = {}

        def queued():
            return {n: ip[n] for n in self.s["orphans"] if n in ip}
        eligible = [n for n in sorted(ip)
                    if str(n) not in self.s["tracked"]
                    and n not in self.s["queue"]
                    and n not in self.s["adopted"]
                    and n not in blocked
                    and self.s["launches"].get(str(n), 0) < 3]
        if not eligible:
            self.s["orphan_candidates"] = {}
            return queued()
        # Fail closed: any problem listing sessions skips the scan.
        try:
            sessions = self.hub.sessions_strict(self.host)
        except AuthExpired:
            raise
        except Exception as e:
            self.s["orphan_candidates"] = {}
            self.log_once(("orphan-skip", "err"),
                          "orphan scan skipped (hub sessions: %r)" % (e,))
            return queued()
        here = [k for k, tr in self.s["tracked"].items()
                if self._host_of(tr) == self.host]
        if not sessions and here:
            self.s["orphan_candidates"] = {}
            self.log_once(("orphan-skip", "empty"),
                          "orphan scan skipped (hub reports no sessions "
                          "but %d are tracked)" % len(here))
            return queued()
        by_host = {self.host: self._by_name(sessions)}
        prev = self.s["orphan_candidates"]
        now = self.clock()
        cands = {}
        for n in eligible:
            host = self._orphan_host(n, ip[n], by_host)
            if host is None:
                continue  # manual-only, invalid labels, host unreadable
            same = by_host[host].get(self.name(n)) or []
            if any(x.get("state") not in ("stopped", "error") for x in same):
                self.log_once(("notours", n),
                              "#%d has session %s (not ours), not relaunching"
                              % (n, self.name(n)))
                continue
            first = prev.get(str(n))
            if first is None:
                cands[str(n)] = now
                self.log_once(("cand", n), "orphan candidate #%d" % n)
                continue
            cands[str(n)] = first
            if now - first < self.orphan_grace * 60:
                continue  # grace period (no peeks, no gh calls)
            if not self._orphan_not_merged(n):
                continue
            if self._worked_outside(n, host):
                del cands[str(n)]  # worked: restart the grace
                continue
            if same:
                res = self._orphan_clear_dead(n, same, prev_dead, now, host)
                if res == "alive":
                    del cands[str(n)]  # not dead: restart the grace
                if res != "free":
                    continue
            del cands[str(n)]
            self.log("orphan #%d confirmed (%s for %d min), queued for "
                     "relaunch" % (n, "dead session" if same else "no session",
                                   (now - first) // 60))
            self.s["orphans"].append(n)
            self._enqueue(n)
        self.s["orphan_candidates"] = cands
        return queued()

    @staticmethod
    def _by_name(sessions):
        by_name = {}
        for x in sessions:
            by_name.setdefault(x.get("name"), []).append(x)
        return by_name

    def _orphan_host(self, n, t, by_host):
        """Host an orphan candidate's session belongs on, from its labels
        (#822), with that host's sessions loaded into by_host (fail closed
        per host). None skips the ticket this tick: manual-only, invalid
        labels, or the host's session list is unreadable."""
        tgt, reasons = self._target(t)
        if tgt is None:
            self._log_held(n, reasons)
            return None
        if tgt["manual"]:
            self.log_once(("manual-orphan", n),
                          "#%d is manual-only, not relaunching" % n)
            return None
        host = tgt["host"]
        if host not in by_host:
            try:
                sessions = self.hub.sessions_strict(host)
            except AuthExpired:
                raise
            except Exception as e:
                by_host[host] = None
                self.log_once(("orphan-skip", "err", host),
                              "orphan scan skipped for host %s (%s)"
                              % (host, "hub sessions: %r" % (e,)))
                return None
            mine = [k for k, tr in self.s["tracked"].items()
                    if self._host_of(tr) == host]
            if not sessions and mine:
                by_host[host] = None
                self.log_once(("orphan-skip", "empty", host),
                              "orphan scan skipped for host %s (%s)"
                              % (host, "hub reports no sessions but %d are "
                                 "tracked there" % len(mine)))
                return None
            by_host[host] = self._by_name(sessions)
        return host if by_host[host] is not None else None

    def _orphan_not_merged(self, n):
        """True when ticket n has no merged PR. Unknown (gh error) = False."""
        pr = self.s["merged_skip"].get(str(n))
        if pr is None:
            try:
                pr = self.merged_pr(n) if self.merged_pr else None
            except AuthExpired:
                raise
            except Exception as e:  # fail closed: unknown = do not relaunch
                self.log_once(("mergederr", n, repr(e)),
                              "#%d orphan: merged-PR check failed (%r), not "
                              "relaunching" % (n, e))
                return False
        if pr:
            self.s["merged_skip"][str(n)] = pr  # no more gh calls for it
            self.log_once(("merged", n),
                          "#%d orphaned but PR #%s is already merged, not "
                          "relaunching (close the ticket)" % (n, pr))
            return False
        return True

    def _worked_outside(self, n, host=None):
        """True when orphan candidate n looks worked outside a
        watcher-launched session (#762): a live session on any host whose
        name or worktree references #n (other than our own `<prefix>-lead-N`
        name, which the caller handles), or local worktree/process/commit
        activity (local_work). Logged once per ticket and reason. Any error
        fails closed (True: no relaunch)."""
        ours = self.s["launches"].get(str(n), 0) > 0
        try:
            reason = self._session_ref(n, host)
            if reason is None and self.local_work:
                reason = self.local_work(n, ours)
        except AuthExpired:
            raise
        except Exception as e:
            self.log_once(("localerr", n, repr(e)),
                          "#%d orphan: outside-work check failed (%r), not "
                          "relaunching" % (n, e))
            return True
        if reason is None:
            return False
        # Key on the subject (before " ("): details such as the newest file
        # or a pid change between checks and must not log again.
        self.log_once(("worked-outside", n, reason.split(" (", 1)[0]),
                      "#%d looks worked outside a lead session (%s), not "
                      "relaunching" % (n, reason))
        return True

    def _session_ref(self, n, host=None):
        """Reason when a live (not stopped/error) session on any agentd host
        references #n. Our own lead name on the ticket's host (`host`, else
        ours; #822) is the caller's job;
        other sessions with our `<prefix>-` names (refine sessions, other
        tickets' leads) are this watcher's own and never count. A live
        session blocks for as long as it is live."""
        if self._all_sessions is None:
            self._all_sessions = self.hub.all_sessions()
        own = self.name(n)
        host = host or self.host
        for a in self._all_sessions:
            here = (a.get("agent_name") or a.get("name")) == host
            for s in a.get("sessions") or []:
                nm = s.get("name") or ""
                if nm == own and here:
                    continue  # our own lead name here: the caller's job
                if nm != own and nm.startswith(self.prefix + "-"):
                    continue  # this watcher's other sessions
                if s.get("state") in ("stopped", "error"):
                    continue
                if _session_refs_ticket(s, n):
                    return "session %s on %s references it" % (
                        s.get("name") or s.get("id"),
                        a.get("agent_name") or a.get("name") or "?")
        return None

    def _orphan_clear_dead(self, n, same, prev_dead, now, host=None):
        """Hub-stopped same-name sessions of an orphan (hub `stopped` is not
        trusted). Each is peeked; only a screen that is positively a shell
        prompt (screen_is_shell_prompt) on two consecutive ticks counts as
        dead. Then they are deleted so the name is free. Returns "free"
        (deleted, relaunch), "wait" (keep the candidate: dead once, peek
        unavailable, delete failed) or "alive" (blank/Claude screen or no
        id: restart the grace)."""
        sids = [x.get("id") for x in same]
        if not all(sids):
            self.log_once(("noid", n), "#%d: session %s has no id, not "
                          "relaunching" % (n, self.name(n)))
            return "alive"
        for sid in sids:
            screen = self._peek({"sid": sid, "name": self.name(n),
                                 "host": host or self.host})
            if screen is None:
                # Unknown (peek cap / no websockets / error): keep the
                # candidate (no dead marks carried over), retry next tick.
                self.log_once(("orphan-nopeek", n),
                              "#%d: cannot peek session %s yet, keeping it "
                              "as an orphan candidate" % (n, self.name(n)))
                return "wait"
            if not screen_is_shell_prompt(screen):
                self.log_once(("notours-stopped", n),
                              "#%d has session %s (hub stopped, screen not "
                              "positively a shell prompt), not relaunching"
                              % (n, self.name(n)))
                return "alive"
        for sid in sids:
            self.s["orphan_dead"][sid] = prev_dead.get(sid, now)
        if not all(sid in prev_dead for sid in sids):
            self.log_once(("deadonce", n), "#%d: session %s shows a shell "
                          "prompt; confirming on the next tick"
                          % (n, self.name(n)))
            return "wait"
        for sid in sids:
            try:
                self.hub.delete(host or self.host, sid)
            except AuthExpired:
                raise
            except Exception as e:
                self.log_once(("delerr", sid, repr(e)),
                              "#%d: deleting dead session %s failed: %r"
                              % (n, self.name(n), e))
                return "wait"
            self.s["orphan_dead"].pop(sid, None)
            self.log("#%d: deleted dead session %s (shell prompt on screen "
                     "twice) before orphan relaunch" % (n, self.name(n)))
        return "free"

    def send_message(self, host, sid, text):
        """Text and Enter as two separate inputs (a single input with a
        trailing newline is not submitted by Claude's TUI). A failed Enter
        is retried once. Raises the text-send error as-is; raises
        EnterUnsent if the text went in but Enter failed twice."""
        self.hub.send(host, sid, text)
        self.sleep(1)
        try:
            self.hub.send(host, sid, "\r")
        except AuthExpired:
            raise
        except Exception:
            self.sleep(1)
            try:
                self.hub.send(host, sid, "\r")
            except AuthExpired:
                raise
            except Exception as e:
                raise EnterUnsent(e)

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
            st = t.get("stuck_since")
            if st is not None and now - st >= 30 * 60:
                continue
            c += 1
        # Live sessions named like ours that no tracked entry covers (e.g.
        # launched by a watcher killed before it saved) hold slots too.
        return c + sum(len(v) for v in self._live_untracked.values())

    def _reserved(self):
        """Slots held for our own orphan candidates (#772): a ticket this
        watcher launched before whose session vanished (agentd restart) is
        relaunched after the orphan grace; new tickets must not take its slot
        meanwhile. Held for at most the grace plus ORPHAN_RESERVE_SLACK."""
        if not self.orphans:
            return 0
        now = self.clock()
        limit = self.orphan_grace * 60 + ORPHAN_RESERVE_SLACK
        r = 0
        for k, first in self.s["orphan_candidates"].items():
            if 0 < self.s["launches"].get(k, 0) < 3 \
                    and k not in self.s["tracked"] \
                    and int(k) not in self.s["queue"] \
                    and now - first <= limit:
                r += 1
        return r

    def _track(self, n, sid, name, launched=None, host=None, profile=None,
               harness=None):
        profile = profile or self.profile
        self.s["tracked"][str(n)] = {
            "sid": sid, "name": name,
            # Where the session runs (#822): servicing uses this host.
            "host": host or self.host, "profile": profile,
            # The TUI to read (#868); an older entry falls back to the
            # profile (Watcher.harness_of).
            "harness": harness or self.harness_of(profile, host),
            "launched": self.clock() if launched is None else launched,
            "last_approve": 0, "human_since": None, "human_logged": False,
            "done_since": None, "misses": 0, "idle_since": None,
            "last_nudge": None}

    def _adopt_live(self, only=None):
        """Startup (#772): live hub sessions named like ours (prefix-mode-N)
        that no tracked entry covers were most likely launched by an earlier
        watcher killed before it saved. Track them, so they are serviced
        (approvals, nudges, cleanup) and count toward --max. Only sessions
        of the ticket's expected profile on its expected host (our --profile
        and host, or its session labels, #822) whose ticket is in a state
        this mode works (lead: REFINED or IN_PROGRESS; refine: BACKLOG) are
        adopted; others are left alone but still count toward the cap.
        Tickets a human took over (renamed sessions) and manual-only tickets
        are left alone. Besides our host, the hosts that workable tickets'
        labels name are scanned; any session-list error retries later.
        Sessions of time-blocked tickets are not adopted (#854); `only`
        (a set of ticket numbers) re-runs adoption for just those once
        their blocks expire."""
        # Our host first: a hub outage fails before any issues call.
        own = self.hub.sessions_strict(self.host)  # raises: retry later
        states = ("REFINED", "IN_PROGRESS") if self.mode == "lead" \
            else ("BACKLOG",)
        workable = {t["number"]: t for st in states
                    for t in self.issues.list_state(st)}
        targets = {}
        for n, t in workable.items():
            # Labels or repo defaults (#868) may move a ticket's session.
            if t.get("labels") or self.defaults:
                targets[n] = self._target(t)
        hosts = [self.host] + sorted(
            {tg["host"] for tg, _ in targets.values()
             if tg is not None and not tg["manual"]} - {self.host})
        found = []
        for host in hosts:
            lst = own if host == self.host \
                else self.hub.sessions_strict(host)  # raises: retry later
            found += [(host, x) for x in
                      sorted(lst, key=lambda x: str(x.get("name")))]
        sids = {t.get("sid") for t in self.s["tracked"].values()}
        default = {"manual": False, "host": self.host,
                   "profile": self.profile}
        cands = []
        for host, x in found:
            n = self.own_number(x.get("name"))
            if n is None or (only is not None and n not in only) \
                    or not is_live(x) or not x.get("id") \
                    or x["id"] in sids or str(n) in self.s["tracked"] \
                    or n in self.s["adopted"]:
                continue
            tgt, reasons = targets.get(n) or (default, [])
            if tgt is None:  # fail closed: labels invalid
                self._log_held(n, reasons)
                continue
            if tgt["manual"]:
                self.log("live session %s: #%d is manual-only, not adopted"
                         % (x["name"], n))
                continue
            if x.get("agent_profile") != tgt["profile"]:  # fail closed
                self.log("live session %s: profile %r is not %s, not adopted"
                         % (x["name"], x.get("agent_profile"), tgt["profile"]))
                continue
            if host != tgt["host"]:
                self.log("live session %s: host %s is not %s, not adopted"
                         % (x["name"], host, tgt["host"]))
                continue
            cands.append((n, x, host, tgt.get("harness")))
        adopted = []
        for n, x, host, harness in cands:
            if n not in workable:
                self.log("live session %s: #%d is not %s, not adopted"
                         % (x["name"], n, " or ".join(states)))
                continue
            if self._time_blocked(n, workable[n]):
                # #854: a lead waiting out a time block should have ended;
                # servicing (nudging) it would only wake it early. It still
                # holds its name (no duplicate launch) and a cap slot.
                # Adoption runs again once the block expires.
                self._adopt_deferred[n] = workable[n]["blocked_until"]
                self.log_once(("tb-noadopt", n, workable[n]["blocked_until"]),
                              "live session %s: #%d is time-blocked, not "
                              "adopted" % (x["name"], n))
                continue
            self._adopt_deferred.pop(n, None)
            # launched=0: age unknown, never taken for an early stop (#704)
            self._track(n, x["id"], x["name"], launched=0, host=host,
                        profile=x.get("agent_profile"), harness=harness)
            if n in self.s["queue"]:
                self.s["queue"].remove(n)
            self._drop_orphan(n)
            self.s["orphan_candidates"].pop(str(n), None)
            self.log("adopted untracked live session %s (%s) for #%d"
                     % (x["name"], x["id"], n))
            adopted.append(n)
        if adopted:
            self.persist()

    def _launch_order(self, by_num):
        """Orphans first (they already have worktrees, PRs, review state),
        then by ticket priority, then by number (#772)."""
        def key(n):
            t = by_num.get(n) or {}
            return (n not in self.s["orphans"],
                    PRIORITY_RANK.get(t.get("priority"), PRIORITY_RANK["MEDIUM"]),
                    n)
        return sorted(self.s["queue"], key=key)

    def _launch_hold(self):
        """Lead mode: while any tracked session is BLOCKED by the permission
        check (a broad auto-mode outage stalls every new lead at its first
        edit), launch nothing. Logged once when the hold starts and ends."""
        blocked = [k for k, t in self.s["tracked"].items() if t.get("blocked")]
        if self.mode == "lead" and blocked:
            now = self.clock()
            if not self._hold:
                self._hold = True
                self._hold_logged = now
                self.log("launches on hold: %d session(s) BLOCKED (permission)"
                         % len(blocked))
            elif now - self._hold_logged >= HOLD_REMIND:
                self._hold_logged = now
                self.log("launches still on hold: BLOCKED (permission) %s"
                         % ", ".join("#%s" % k for k in sorted(blocked, key=int)))
            return True
        if self._hold:
            self._hold = False
            self.log("launches resumed")
        return False

    def _launch_queue(self, src, extra=None):
        if self._launch_hold():
            return  # everything stays queued
        by_num = dict(extra or {})
        by_num.update({t["number"]: t for t in src})
        existing = None  # host -> session names, fetched once per tick
        targets = {}  # n -> _target() result, resolved once per tick
        order = self._launch_order(by_num)
        for n in order:
            try:
                if existing is None:
                    if any(q in self.s["orphans"] for q in self.s["queue"]):
                        lst = self.hub.sessions_strict(self.host)  # fail closed
                    else:
                        lst = self.hub.sessions(self.host)
                    existing = {self.host: {x["name"] for x in lst}}
                    self._count_live_untracked(lst)
                    self._preload_hosts(order, by_num, existing, targets)
                self._launch_one(n, by_num, existing, targets)
            except AuthExpired:
                raise
            except Exception as e:
                self._note_net(e)
                self.log_once(("launcherr", n, repr(e)),
                              "#%d launch error: %r" % (n, e))

    def _preload_hosts(self, order, by_num, existing, targets):
        """Before any launch this tick (#822): resolve the queued tickets'
        targets (into `targets`; no logs, no hub call for unlabeled ones) and
        load each other target host's session list, so live untracked
        sessions there count toward the cap from the first launch. A host
        whose list fails is left out: its tickets fail closed in
        _launch_one."""
        hosts = []
        for n in order:
            if self.name(n) in existing[self.host]:
                continue  # dropped as existing; its host does not matter
            tgt, reasons = targets[n] = self._target(by_num.get(n))
            if tgt is not None and not tgt["manual"] \
                    and tgt["host"] not in existing \
                    and tgt["host"] not in hosts:
                hosts.append(tgt["host"])
        for host in hosts:
            try:
                lst = self.hub.sessions_strict(host)
            except AuthExpired:
                raise
            except Exception:
                continue  # retried (and logged) by that host's launch
            existing[host] = {x["name"] for x in lst}
            self._count_live_untracked(lst, host)

    def _count_live_untracked(self, lst, host=None):
        # Any live session with our name pattern holds a slot, whoever made
        # it: over-counting only delays launches; under-counting overruns.
        # Counted per host: sessions on label-chosen hosts count too (#822).
        host = host or self.host
        names = {t.get("name") for t in self.s["tracked"].values()
                 if self._host_of(t) == host}
        live = {
            x["name"] for x in lst
            if self.own_number(x.get("name")) is not None and is_live(x)
            and x["name"] not in names}
        self._live_untracked[host] = live
        if not live:
            return
        if host == self.host:
            key, shown = ("untracked-live", tuple(sorted(live))), sorted(live)
        else:
            shown = ["%s on %s" % (nm, host) for nm in sorted(live)]
            key = ("untracked-live", host, tuple(sorted(live)))
        self.log_once(key, "%d live untracked session(s) count toward the "
                      "cap: %s" % (len(live), ", ".join(shown)))

    def _launch_one(self, n, by_num, existing, targets=None):
        name = self.name(n)
        if name in existing[self.host]:
            self.log("#%d: session %s already exists, dropping" % (n, name))
            self.s["queue"].remove(n)
            self._drop_orphan(n)
            return
        t = by_num.get(n)
        # Session labels (#822) pick host, profile and flags. Manual-only and
        # invalid labels keep the ticket queued without taking a cap slot.
        if targets and n in targets:
            tgt, reasons = targets[n]
        else:
            tgt, reasons = self._target(t)
        if tgt is None:
            self._log_held(n, reasons)
            return
        if tgt["manual"]:
            self.log_once(("manual", n), "#%d is manual-only, not launching"
                          % n)
            return
        host = tgt["host"]
        if host not in existing:  # fail closed: another host's list
            lst = self.hub.sessions_strict(host)
            existing[host] = {x["name"] for x in lst}
            self._count_live_untracked(lst, host)
        if name in existing[host]:  # same name on our host checked above
            self.log("#%d: session %s already exists, dropping" % (n, name))
            self.s["queue"].remove(n)
            self._drop_orphan(n)
            return
        if self.mode == "lead" and t is None:  # left REFINED
            self.log("#%d left REFINED, dropping" % n)
            self.s["queue"].remove(n)
            self._drop_orphan(n)
            return
        if self._time_blocked(n, t):  # both modes (#854): stays queued
            return
        counted = self._counted()
        if counted >= self.max:
            self.log_once(("cap", n), "#%d queued: cap of %d sessions reached"
                          % (n, self.max))
            return
        if n not in self.s["orphans"]:
            held = self._reserved()
            if held and counted + held >= self.max:
                self.log_once(("reserved", n), "#%d queued: %d slot(s) held "
                              "for orphan relaunch" % (n, held))
                return
        if self.mode == "lead":
            open_b = [blocker_label(b) for b in t["blockers"]
                      if b["state"] != "CLOSED"]
            if open_b:
                self.log_once(("blk", n, tuple(sorted(open_b))),
                              "#%d waiting on blockers: %s" % (n, open_b))
                return
            if self.s["launches"].get(str(n), 0) >= 3:
                self.log("#%d: 3 launches used, giving up" % n)
                self.s["queue"].remove(n)
                self._drop_orphan(n)
                return
            if self._being_worked(n, t):
                return  # stays queued; re-checked every tick
        args = (host, tgt["profile"], name, "/%s %d" % (self.mode, n))
        flags = list(tgt["flags"])
        # agy runs a positional prompt and exits; -i runs it and keeps the
        # TUI (#831). The prompt stays last: `-i /lead N`.
        flags += HARNESSES[tgt["harness"]].prompt_flags
        if flags:
            r = self.hub.create(*args, flags=flags)
        else:  # unlabeled: the exact pre-#822 call
            r = self.hub.create(*args)
        sid = (r or {}).get("id") or ((r or {}).get("session") or {}).get("id")
        if not sid:
            self.log_once(("noid", n), "#%d: launch returned no id: %r" % (n, r))
            return
        self.s["queue"].remove(n)
        if n in self.s["orphans"]:
            self.log("orphan #%d (IN_PROGRESS, no session): relaunching" % n)
            self._drop_orphan(n)
        self.s["launches"][str(n)] = self.s["launches"].get(str(n), 0) + 1
        self._track(n, sid, name, host=host, profile=tgt["profile"],
                    harness=tgt["harness"])
        existing[host].add(name)
        self.persist()  # a kill later in this tick must not lose it (#772)
        # The line names harness and model (#868): "model default" is the
        # profile's own model (no flag); a tier shows what it mapped to.
        model = tgt["model"] or "default"
        if tgt.get("tier_label") and tgt["model"]:
            model = "%s (tier %s)" % (tgt["model"], tgt["tier_label"])
        what = "harness %s, model %s%s" % (
            tgt["harness"], model,
            ", effort %s" % tgt["effort"] if tgt["effort"] else "")
        if not tgt["labeled"]:
            self.log("launched #%d as %s (%s), %s" % (n, name, sid, what))
        else:
            self.log("launched #%d as %s (%s) on %s, profile %s, %s"
                     % (n, name, sid, host, tgt["profile"], what))

    def _being_worked(self, n, t):
        """True when ticket n is already being worked outside this watcher:
        a remote `n-*` branch, an open PR referencing #n, or an assignee
        other than us. Logged once per reason; once it clears the ticket
        launches normally. An error in the branch/PR check fails closed.
        A ticket this watcher launched before (an orphan of our own lead)
        skips the branch/PR check: those are its own leftovers."""
        reason = None
        who = t.get("assignee")
        if who:
            if not self.self_login:
                # Fail closed (#833): every existing ticket is launched by
                # default, so an assigned one may be someone's claimed work.
                self.log_once(("noself",), "own issues login unknown: "
                              "assigned tickets are not launched (pass "
                              "--self-login)")
                reason = "assigned to %s (own login unknown)" % who
            elif who != self.self_login:
                reason = "assigned to %s" % who
        ours = self.s["launches"].get(str(n), 0) > 0
        if reason is None and self.worked and not ours:
            try:
                reason = self.worked(n)
            except AuthExpired:
                raise
            except Exception as e:  # git/gh trouble is not hub/issues loss
                self.log_once(("workederr", n, repr(e)),
                              "#%d: already-worked check failed (%r), not "
                              "launching" % (n, e))
                return True
        prev = self._worked_reason.get(n)
        if reason is None:
            if prev is not None:
                del self._worked_reason[n]
                self.log("#%d no longer being worked (%s cleared)"
                         % (n, prev))
            return False
        if reason != prev:
            self._worked_reason[n] = reason
            self.log("#%d already being worked: %s, not launching"
                     % (n, reason))
        return True

    def _drop_orphan(self, n):
        if n in self.s["orphans"]:
            self.s["orphans"].remove(n)

    # -- tracked session servicing
    def _is_done(self, ticket_state):
        if self.mode == "refine":
            return ticket_state != "BACKLOG"
        return ticket_state == "CLOSED"

    def _classify(self, sess, ctx, stopped, screen_check=False, agy=False):
        """screen_check: ctx is a peek of a session the hub reports as
        working (#765); classify it from the screen instead of the flag.
        agy: the session runs agy (#831), whose menus never set the hub's
        waiting flag, so a question menu on screen is HUMAN by itself."""
        waiting = bool(sess.get("waiting_for_input"))
        if not waiting and not stopped and not screen_check:
            return WORKING
        if not ctx.strip():
            return UNKNOWN if waiting else WORKING
        if is_idle_box(ctx):
            return IDLE
        if agy:
            if agy_menu(ctx) is not None:
                return PERMISSION if is_agy_permission(ctx) else HUMAN
        elif is_permission_dialog(ctx):
            return PERMISSION
        # Only the hub's waiting flag justifies "needs human"; a hub-stopped
        # session showing a spinner is just working.
        return HUMAN if waiting else WORKING

    def _peek(self, tr):
        """Peek a session's screen. Returns cleaned text, or None when it
        could not be read (no websockets, cap hit, error)."""
        if self.peek is None:
            self._no_peek_notice(tr)
            return None
        if self._peeks >= MAX_PEEKS_PER_TICK:
            return None
        self._peeks += 1
        tr["peeked_at"] = self.clock()
        try:
            return strip_ansi(drop_ghost(self.peek(self._host_of(tr),
                                                    tr["sid"])))
        except PeekUnavailable:
            self._no_peek_notice(tr)
        except Exception as e:
            self.log_once(("peekerr", tr["sid"], repr(e)),
                          "%s: peek failed: %r" % (tr["name"], e))
        return None

    def _no_peek_notice(self, tr):
        self.log_once(("nopeek", tr["sid"]),
                      "%s: cannot see prompts for sessions with empty "
                      "prompt_context (install `websockets`)" % tr["name"])
        if self.mode == "lead":
            self.log_once("nopeek704",
                          "websockets missing: agentd #704 early-stop "
                          "relaunch workaround is disabled")

    def _service_tracked(self):
        # Least recently peeked first, so the per-tick peek cap rotates
        # round-robin over every tracked session (#765).
        order = sorted(self.s["tracked"], key=lambda k: (
            self.s["tracked"][k].get("peeked_at") or 0))
        for key in order:
            tr = self.s["tracked"].get(key)
            if tr is None:
                continue
            try:
                self._service_one(key, tr)
            except AuthExpired:
                # Log once and keep servicing the other sessions: one
                # ticket's failure must not wedge them all (#769).
                self._log_auth()
            except Exception as e:
                self._note_net(e)
                self.log_once(("svcerr", key, repr(e)),
                              "#%s service error: %r" % (key, e))

    def _service_one(self, key, tr):
        now = self.clock()
        n = int(key)
        sess = self.hub.session(self._host_of(tr), tr["sid"])
        if sess is None:
            tr["misses"] = tr.get("misses", 0) + 1
            if tr["misses"] >= 2:
                self.log("#%d: session gone, untracking" % n)
                self._untrack(key)
            return
        tr["misses"] = 0
        if sess.get("name") not in (None, tr["name"]):
            self.log("#%d: session %s now named %r, untracking without touching"
                     % (n, tr["name"], sess.get("name")))
            # Mark human-owned before _untrack saves: a kill in between must
            # not leave the ticket neither tracked nor adopted (an orphan).
            if n not in self.s["adopted"]:  # human-owned: never relaunch
                self.s["adopted"].append(n)
            self._untrack(key)
            return
        state = sess.get("state")
        hub_ctx = strip_ansi(drop_ghost(sess.get("prompt_context") or ""))
        waiting = bool(sess.get("waiting_for_input"))
        stopped = state == "stopped"

        down = state in ("stopped", "error")  # hub state is unreliable

        # Hub says working (#765): its flag can be stale while the screen
        # sits on a permission dialog or the idle box. Peek it every
        # WORK_PEEK_INTERVAL, and every tick while it looks stalled idle.
        hub_working = not down and not waiting
        work_peek = False
        if not hub_working:
            tr["work_digest"] = None
            tr["work_idle"] = tr["work_stuck"] = False
            tr["work_peek_at"] = None
        elif self.peek is not None:
            if tr.get("work_peek_at") is None:
                tr["work_peek_at"] = now  # first check one interval from now
            work_peek = bool(tr.get("work_idle")) or \
                now - tr["work_peek_at"] >= WORK_PEEK_INTERVAL

        screen = None
        if down or (waiting and not hub_ctx.strip()) or work_peek:
            screen = self._peek(tr)
        screen_check = work_peek and screen is not None and bool(
            screen.strip())
        stalled = False
        if screen_check:
            tr["work_peek_at"] = now
            digest = hashlib.sha1(screen.encode("utf-8", "replace")).hexdigest()
            # An unchanged screen across two peeks is not working: a live
            # turn redraws its spinner and elapsed time.
            stalled = tr.get("work_digest") == digest
            tr["work_digest"] = digest
        from_peek = False
        if down:
            # Act only on a peeked, non-blank screen; never on stale hub ctx.
            if screen is not None and screen.strip():
                ctx, from_peek = screen, True
            else:
                ctx = ""
                self.log_once(("nopeekact", key),
                              "#%d hub says %s but screen unavailable/blank; "
                              "no action" % (n, state))
        elif screen_check or (screen is not None and not hub_ctx.strip()):
            ctx, from_peek = screen, True
        else:
            ctx = hub_ctx
        dead = screen is not None and screen_is_dead(screen)

        if down:
            if self._handle_stopped(n, key, tr, now, dead, state):
                return

        if not tr.get("harness") and isinstance(self._agents, list):
            # An entry from before #868: pin the harness once the hub says,
            # so it does not change with the per-tick /agents cache.
            h = hub_harness(self._agents, tr.get("profile") or self.profile,
                            tr.get("host"))
            if h:
                tr["harness"] = h
        agy = self._tracked_harness(tr) == AGY
        kind = self._classify(sess, ctx, down, screen_check, agy)
        if kind == PERMISSION and self._tracked_harness(tr) \
                not in HARNESSES:
            # A CLI the watcher cannot read (#869, e.g. codex from the hub):
            # never approve its dialogs with Claude's rules. Behind a
            # "working" hub, a dialog-like screen is not a stall.
            kind = HUMAN if (waiting or not screen_check) else WORKING
        # agy_menu() only accepts a menu that ends the screen.
        if kind == PERMISSION and from_peek and not agy \
                and not dialog_at_tail(ctx):
            kind = HUMAN if waiting else WORKING
        if screen_check:
            # The footer shows under the input box while a turn runs too, and
            # a running turn can print dialog-like text, so act on an idle box
            # or a dialog behind a "working" hub only once the same screen
            # was seen on two peeks in a row (and, for idle, with no live
            # spinner). Until then, peek it every tick. HUMAN comes from a
            # screen check only for agy menus (#831).
            looks = kind in (IDLE, PERMISSION, HUMAN) and not (
                kind == IDLE and "esctointerrupt" in re.sub(
                    r"\s+", "", _clean_tail(ctx)[-600:]).lower())
            if not looks:
                tr["work_digest"] = None  # two looking peeks in a row
            if kind in (IDLE, PERMISSION, HUMAN) and not (looks and stalled):
                kind = WORKING
            stuck = kind in (IDLE, PERMISSION, HUMAN)
            if stuck and not tr.get("work_stuck"):
                self.log("#%d hub reports working but screen is %s"
                         % (n, "idle" if kind == IDLE else
                            "a permission dialog" if kind == PERMISSION else
                            "a question menu"))
            tr["work_stuck"] = stuck
            tr["work_idle"] = looks
        # A stalled session whose peek failed this tick (cap, error, blank):
        # nothing new is known, so keep its idle clock for the nudge.
        peek_missed = work_peek and not screen_check and tr.get("work_idle")
        unsent = idle_input_text(ctx) if kind == IDLE else ""
        # Hub text equal to `/lead N` / `/refine N` is likely Claude's prompt
        # suggestion (#781); a readable raw peek below still decides.
        suggested = not from_peek and is_workflow_suggestion(unsent, n)
        # Idle via the done-line path (#716) has no footer, so the input box
        # cannot be read: never nudge unless a peek shows a readable box.
        nudge_ok = kind == IDLE and bool(
            _FOOTER.search(_clean_tail(ctx)[-600:]))
        idle_for = (now - tr["idle_since"]
                    if tr.get("idle_since") is not None else None)
        due = idle_for is not None and (
            (self.mode == "lead" and idle_for >= self.nudge_after * 60)
            or (self.mode == "refine"
                and idle_for >= self.refine_idle_reap * 60))
        if kind == IDLE and not from_peek and (unsent or (due and not nudge_ok)):
            # Hub context is ANSI-stripped, so a dim prompt suggestion
            # (ghost text) looks typed. Confirm on a raw peek, ghost removed;
            # if the peek is unavailable, keep the hub reading.
            raw = self._peek(tr)
            if raw is not None and is_idle_box(raw) and _has_input_box(raw):
                # Dim-aware reading: ghost text was dropped, so what is left
                # was typed, even if it reads `/lead N`.
                unsent = idle_input_text(raw)
                nudge_ok = True
            elif suggested:
                # No readable peek (unavailable, capped, or no redraw):
                # styling cannot be checked, so trust the heuristic.
                unsent = ""
        if kind == IDLE:
            if tr.get("idle_since") is None:
                tr["idle_since"] = now
        elif not peek_missed:
            tr["idle_since"] = None
        files = (blocked_files(ctx)
                 if kind == IDLE and self.mode == "lead" else None)
        if files:
            # Sticky: a human now drives this session's approvals (#736).
            tr["was_blocked"] = True
            # A done ticket (done_since set) never re-blocks: see done check.
            if tr.get("blocked") != files and tr.get("done_since") is None:
                tr["blocked"] = files
                self.log("#%d BLOCKED (permission): %s" % (n, files))
        elif tr.get("blocked") and ctx.strip() and kind != UNKNOWN:
            tr["blocked"] = None
            self.log("#%d unblocked" % n)
        if tr.get("was_blocked") and not tr.get("blocked") and kind == IDLE \
                and _AUTO_ON.search(_clean_tail(ctx)[-600:]):
            # The human put the session back in auto mode: its prompts are
            # ordinary again.
            tr["was_blocked"] = False
            self.log("#%d back in auto mode, auto-approve re-enabled" % n)
        held = None
        held_why = "sensitive"
        if kind == PERMISSION:
            parse = agy_prompt_dialog if agy else prompt_dialog  # #831
            dlg = parse(ctx)
            if not dlg.top_found and not from_peek:
                # The hub context is only the screen's last lines; a long
                # command pushes the dialog top (and its first lines, e.g.
                # "sudo ...") off it. Read the full screen before deciding.
                full = screen if screen is not None else self._peek(tr)
                if full is not None:
                    fdlg = parse(full)
                    if fdlg.top_found:
                        dlg = fdlg
            if held_match(dlg.text, self.hold, dlg.joins):
                held = dlg.text
            elif dlg.too_long:
                # Fail closed: a line was cut to MAX_LINE_LEN, the rest of
                # it was never matched.
                held, held_why = dlg.text, "line too long"
            elif dlg.truncated:
                # Fail closed: agy cut the command short with `...`; its
                # tail (where `rm -rf` could be) was never shown.
                held, held_why = dlg.text, "command truncated"
            elif not dlg.top_found:
                # Fail closed: the whole command could not be read.
                held, held_why = dlg.text, "dialog top not found"
        if held is None and tr.get("held") is not None:
            # Forget the held prompt only after two polls without it, so a
            # one-poll misread (stale peek) does not log it again.
            tr["held_miss"] = tr.get("held_miss", 0) + 1
            if tr["held_miss"] >= 2:
                tr["held"] = None
        if kind == PERMISSION and tr.get("was_blocked"):
            # The human took this session out of auto mode to approve what
            # the safety check refused: never auto-approve for them.
            if tr["human_since"] is None:
                tr["human_since"] = now
            if not tr["human_logged"]:
                tr["human_logged"] = True
                self.log("#%d needs human: permission prompt in a session "
                         "that was BLOCKED, approve by hand: %s"
                         % (n, snippet(ctx)))
        elif held is not None:
            # Sensitive: never approved; left for the human / monitoring
            # agent. Counts as a human wait; logged once per distinct prompt.
            tr["held_miss"] = 0
            if tr.get("human_since") is None:
                tr["human_since"] = now
            if tr.get("held") != held:
                tr["held"] = held
                self.log("#%d HELD (%s): %s" % (n, held_why, held[:500]))
        elif kind == PERMISSION:
            tr["human_since"] = None
            tr["human_logged"] = False
            if now - tr["last_approve"] >= 20:
                self.hub.send(self._host_of(tr), tr["sid"], "\r")
                tr["last_approve"] = now
                self.log("#%d approved: %s" % (n, snippet(ctx)))
        elif files:
            # BLOCKED replaces "needs human"; send nothing to the session.
            tr["human_since"] = None
            tr["human_logged"] = False
        elif kind == HUMAN:
            if tr["human_since"] is None:
                tr["human_since"] = now
            if not tr["human_logged"]:
                tr["human_logged"] = True
                self.log("#%d needs human: %s" % (n, snippet(ctx)))
        elif kind == IDLE and unsent:
            if tr.get("nudge_unsent") and _is_nudge_text(unsent):
                # Our own nudge text, not a human: retry its Enter, paced.
                if now - (tr.get("last_nudge") or 0) >= NUDGE_INTERVAL:
                    tr["last_nudge"] = now
                    try:
                        self.hub.send(self._host_of(tr), tr["sid"], "\r")
                        self.log("#%d: re-sent Enter for unsent nudge" % n)
                    except AuthExpired:
                        raise
                    except Exception as e:
                        self.log_once(("nudge-enter", n, repr(e)),
                                      "#%d: Enter retry failed: %r" % (n, e))
            elif tr.get("unsent") != unsent:
                tr["unsent"] = unsent
                self.log("#%d needs human: unsent text in input box: %s"
                         % (n, unsent[:160]))
        elif not peek_missed:  # a missed peek tells nothing new
            tr["human_since"] = None
            tr["human_logged"] = False
        if kind != IDLE or not unsent:
            tr["unsent"] = None
            tr["nudge_unsent"] = False

        # done check
        try:
            tstate = self.issues.get(n)["state"]
        except AuthExpired:
            self._log_auth()
            return
        if self._is_done(tstate):
            if tr.get("blocked"):
                # The ticket is closed: nothing left to approve, and a
                # forgotten session must not hold launches forever.
                tr["blocked"] = None
                self.log("#%d done (%s) while BLOCKED, block released"
                         % (n, tstate))
            if tr["done_since"] is None:
                tr["done_since"] = now
            timed_out = now - tr["done_since"] >= 10 * 60
            idle_ok = kind == IDLE and not unsent
            # never delete a hub-stopped/error session on timeout alone
            if idle_ok or (timed_out and state not in ("stopped", "error")) \
                    or (timed_out and kind == IDLE):
                self.hub.delete(self._host_of(tr), tr["sid"])
                self._untrack(key)
                self.log("#%d done (%s), deleted %s" % (n, tstate, tr["name"]))
            elif timed_out and down:
                if tr.get("stuck_since") is None:
                    tr["stuck_since"] = now
                self.log_once(("stuck", key),
                              "#%d done but session %s stuck (hub %s, not "
                              "idle), human cleanup needed" % (n, tr["name"],
                                                              state))
        else:
            tr["done_since"] = None
            tr["stuck_since"] = None
            if files:
                return  # BLOCKED: never reaped for idleness, never nudged
            # nudge_ok: the input box is readable (empty or not is `unsent`)
            if nudge_ok and not down and self._maybe_reap_idle_refine(
                    n, key, tr, now, kind, unsent, tstate, ctx):
                return
            if nudge_ok:
                self._maybe_nudge(n, tr, now, kind, unsent)

    def _maybe_reap_idle_refine(self, n, key, tr, now, kind, unsent, tstate,
                                ctx):
        """A refine can legitimately finish leaving its ticket in BACKLOG
        (e.g. the criteria need a human decision). Once the session has sat at an empty idle input box
        for `refine_idle_reap` minutes with the ticket still BACKLOG, delete
        and untrack it. It is never relaunched: the ticket is already in
        `seen` and `launches`. Question menus / free-text prompts (HUMAN) and
        unsent input text are never IDLE-with-empty-box, so they are left
        alone. Hub-stopped/error sessions are not reaped here (the caller
        skips them). Returns True if the session was removed."""
        if self.mode != "refine" or tstate != "BACKLOG":
            return False
        if kind != IDLE or unsent or tr.get("idle_since") is None:
            return False
        if now - tr["idle_since"] < self.refine_idle_reap * 60:
            return False
        self.hub.delete(self._host_of(tr), tr["sid"])
        self._untrack(key)
        self.log("#%d refine finished but ticket still BACKLOG: %s"
                 % (n, snippet(ctx)))
        self.log("#%d deleted %s (idle %d min), not relaunching"
                 % (n, tr["name"], (now - tr["idle_since"]) // 60))
        return True

    def _maybe_nudge(self, n, tr, now, kind, unsent):
        if self.mode != "lead" or kind != IDLE or unsent:
            return
        if tr.get("idle_since") is None \
                or now - tr["idle_since"] < self.nudge_after * 60:
            return
        last = tr.get("last_nudge")
        if last is not None and now - last < NUDGE_INTERVAL:
            return
        try:
            self.send_message(self._host_of(tr), tr["sid"], NUDGE_TEXT)
        except EnterUnsent as e:
            self.log_once(("nudge-unsent", n),
                          "nudge text left unsent in #%d input (%r)"
                          % (n, e.args[0]))
            tr["nudge_unsent"] = True
        except AuthExpired:
            raise
        except Exception as e:
            self.log_once(("nudgeerr", n, repr(e)),
                          "#%d nudge send failed: %r" % (n, e))
            return
        idle_min = (now - tr["idle_since"]) // 60
        tr["last_nudge"] = now
        tr["idle_since"] = now  # next nudge needs a fresh idle period
        self.log("nudged #%d (idle %d min)" % (n, idle_min))

    def _handle_stopped(self, n, key, tr, now, dead, state):
        """Hub says `stopped`/`error` (unreliable). Returns True if the session
        was removed. Never deletes without a peek positively showing a dead
        (shell prompt) screen; blank/unavailable peeks are unknown."""
        if self.mode == "refine":
            if dead:
                self.hub.delete(self._host_of(tr), tr["sid"])
                self._untrack(key)
                self.log("#%d session %s and screen is dead, deleted and "
                         "untracked" % (n, state))
                return True
            self.log_once(("stop", key), "#%d %s (unreliable), left alone"
                          % (n, state))
            return False
        if state == "stopped" and now - tr["launched"] <= 120:
            if dead:
                self.hub.delete(self._host_of(tr), tr["sid"])
                if self.s["launches"].get(key, 0) < 3:
                    self.log("#%d stopped early (agentd #704), relaunching" % n)
                    self._enqueue(n)
                else:
                    self.log("#%d stopped early 3 times, giving up" % n)
                self._untrack(key)  # saves the queue change with it
                return True
            return False
        self.log_once(("stop", key), "#%d %s (unreliable), left alone"
                      % (n, state))
        return False


# ---------------------------------------------------------------- startup

# Agent config files, in precedence order. Port of
# skills/project-ops/scripts/repo-config.sh; the rules are in
# docs/repo-config.md and tests/fixtures/repo-config/ holds the shared cases.
CONFIG_FILES = ("CLAUDE.md", "AGENTS.md", "GEMINI.md")
_FENCE_RE = re.compile(r"^ *(`{3,}|~{3,})")
# Whitespace is ASCII only (awk's [[:space:]] under LC_ALL=C, less CR/LF,
# which never reach it), so NBSP and other Unicode spaces are not separators.
_WS = " \t\v\f"
_HEADING_RE = re.compile(r"^#+([ \t\v\f]|$)")
_WS_RUN_RE = re.compile(r"[ \t\v\f]+")


def config_section_lines(text, section):
    """Body lines of the first real (non-fenced) "## <section>" in text, or
    None if there is none. A fence opens on optional spaces then 3+ backticks
    or tildes, and closes only on the same character, at least as long, with
    nothing after it. The section ends at the next heading of any level. CRs
    and a leading UTF-8 BOM are ignored."""
    want = "## " + section
    if text.startswith("\ufeff"):
        text = text[1:]
    in_code, open_fence, body = False, "", None
    for raw in text.split("\n"):
        line = raw.replace("\r", "")
        m = _FENCE_RE.match(line)
        if in_code:
            if (m and m.group(1)[0] == open_fence[0]
                    and len(m.group(1)) >= len(open_fence)
                    and not line[m.end():].strip(_WS)):
                in_code, open_fence = False, ""
            continue
        if m:
            in_code, open_fence = True, m.group(1)
            continue
        if body is None:
            if line.rstrip(_WS) == want:
                body = []
            continue
        if _HEADING_RE.match(line):
            break
        body.append(line)
    return body


def config_key(lines, key):
    """Value of a column-0 "key:" line (its first token); the first line with
    a non-empty value wins."""
    prefix = key + ":"
    for line in lines:
        if line.startswith(prefix):
            value = _WS_RUN_RE.split(line[len(prefix):].strip(_WS))[0]
            if value:
                return value
    return None


def read_repo_config_section(section, directory="."):
    """(file name, body lines) of the first of CLAUDE.md, AGENTS.md,
    GEMINI.md in directory holding a real "## <section>", else (None, None)."""
    for name in CONFIG_FILES:
        try:
            # newline="": keep a lone CR in the line (then dropped), as awk
            # and the TypeScript port do, instead of splitting on it.
            with open(os.path.join(directory, name), encoding="utf-8",
                      errors="replace", newline="") as f:
                text = f.read()
        except OSError:
            continue
        lines = config_section_lines(text, section)
        if lines is not None:
            return name, lines
    return None, None


def read_claude_md_project(directory="."):
    """(provider, project_id) from the Ticket Provider section of the repo's
    config files; provider defaults to github. (None, None) if no file has
    the section."""
    _, lines = read_repo_config_section("Ticket Provider", directory)
    if lines is None:
        return None, None
    return (config_key(lines, "provider") or "github",
            config_key(lines, "project_id"))


def repo_name():
    url = subprocess.run(["git", "remote", "get-url", "origin"],
                         capture_output=True, text=True).stdout.strip()
    name = re.sub(r"\.git$", "", url.rstrip("/")).rsplit("/", 1)[-1] \
        .rsplit(":", 1)[-1]
    if not name:
        sys.exit("cannot determine git repo name (no origin remote?); "
                 "pass --profile")
    return name


def resolve_host(hub, profile, explicit):
    """Host owning $AGENTD_SESSION_ID, else the single online agent (having
    `profile` when one is given)."""
    if explicit:
        return explicit
    sid = os.environ.get("AGENTD_SESSION_ID")
    if sid:
        for a in hub.all_sessions():
            if any(s["id"] == sid for s in a.get("sessions", [])):
                return a["agent_name"]
    agents = hub.agents()
    host, _ = pick_host(agents, profile)
    if host:
        return host
    cands = hosts_with(agents, profile)
    sys.exit("cannot determine host (%d candidates: %s); pass --host"
             % (len(cands), cands))


def find_session_host(hub, sid):
    for a in hub.all_sessions():
        if any(s["id"] == sid for s in a.get("sessions", [])):
            return a["agent_name"]
    return None


def _pr_matches(pr, n):
    """PR closes issues-api ticket n: branch `n-...` or `Closes ticket n`
    (also Fixes/Resolves) in the body. `Fixes #n` does not count: GitHub
    reads `#n` as its own issue/PR n, a different object in an overlapping
    number space (#846). A `(#n)` title alone is not enough either, nor is
    a partial-work `Refs ticket n`. The `(<project>)` after the number is
    not checked (project_id may be a CUID, not the name PR bodies carry),
    so another project's `Closes ticket n` in the same repo also matches;
    that only withholds a relaunch (fail closed)."""
    if re.match(r"%d-" % n, pr.get("headRefName") or ""):
        return True
    return bool(re.search(r"\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+"
                          r"ticket\s+%d(?!\d)" % n, pr.get("body") or "",
                          re.I))


def gh_merged_pr(n, run=subprocess.run):
    """Number of a merged PR that closes ticket n (see _pr_matches), else
    None. Looks at a text search for n and at the 100 most recently merged
    PRs (search does not cover branch names). Raises when gh fails, so
    callers fail closed."""
    n = int(n)
    base = ["gh", "pr", "list", "--state", "merged", "--json",
            "number,headRefName,body"]
    for extra in (["--search", str(n), "--limit", "50"], ["--limit", "100"]):
        r = run(base + extra, capture_output=True, text=True, timeout=60)
        if r.returncode != 0:
            raise RuntimeError("gh pr list failed: %s"
                               % (r.stderr or "").strip()[:200])
        for pr in json.loads(r.stdout or "[]"):
            if _pr_matches(pr, n):
                return pr.get("number")
    return None


def _ticket_branch_num(branch):
    m = re.match(r"(?:refs/heads/)?(\d+)-", branch or "")
    return int(m.group(1)) if m else None


def pr_references(pr, n):
    """An open PR is working ticket n: branch `n-...`, or `#n` or
    `ticket n` anywhere in its title or body (any reference, closing or
    not; issues-api PR bodies use `Closes ticket n` / `Refs ticket n`).
    Deliberately loose like the bare `#n`: prose such as "see ticket n"
    matches too, and the `(<project>)` is not checked. A false match only
    holds a launch back."""
    if _ticket_branch_num(pr.get("headRefName")) == n:
        return True
    text = "%s\n%s" % (pr.get("title") or "", pr.get("body") or "")
    return bool(re.search(r"(?<![\w#&])#%d(?!\d)|\bticket\s+%d(?!\d)"
                          % (n, n), text, re.I))


class WorkSignals:
    """worked(n) for lead mode: a remote branch `n-*` (`git ls-remote
    --heads origin`) or an open PR referencing #n (`gh pr list`). Both are
    fetched at most once per tick (new_tick() drops the cache). Raises when
    git or gh fails, so callers fail closed."""

    def __init__(self, run=subprocess.run):
        self.run = run
        self._branches = None
        self._prs = None

    def new_tick(self):
        self._branches = self._prs = None

    def _call(self, argv):
        env = dict(os.environ, GIT_TERMINAL_PROMPT="0")  # never hang on auth
        r = self.run(argv, capture_output=True, text=True, timeout=60,
                     env=env)
        if r.returncode != 0:
            raise RuntimeError("%s failed: %s" % (" ".join(argv[:3]),
                               (r.stderr or "").strip()[:200]))
        return r.stdout or ""

    def branches(self):
        if self._branches is None:
            out = {}
            for line in self._call(["git", "ls-remote", "--heads",
                                    "origin"]).splitlines():
                ref = line.split("\t", 1)[-1].strip()
                num = _ticket_branch_num(ref)
                if num is not None:
                    out.setdefault(num, ref[len("refs/heads/"):]
                                   if ref.startswith("refs/heads/") else ref)
            self._branches = out
        return self._branches

    def prs(self):
        if self._prs is None:
            self._prs = json.loads(self._call(
                ["gh", "pr", "list", "--state", "open", "--limit", "1000",
                 "--json", "number,title,body,headRefName"]) or "[]")
        return self._prs

    def __call__(self, n):
        br = self.branches().get(n)
        if br:
            return "remote branch %s exists" % br
        for pr in self.prs():
            if pr_references(pr, n):
                return "open PR #%s references it" % pr.get("number")
        return None


def _wt_ticket_num(path, branch):
    """Ticket number of a worktree: branch `N-...`, else dir name `N-...`."""
    num = _ticket_branch_num(branch)
    if num is None:
        num = _ticket_branch_num(os.path.basename((path or "").rstrip("/")))
    return num


def _session_refs_ticket(s, n):
    """A hub session references ticket n by name (`N` as a whole token, as
    in `qa-761` or `bob-761-fix`) or by a worktree dir `N-...`."""
    tok = r"(?:^|[^0-9A-Za-z])%d(?:$|[^0-9A-Za-z])" % n
    if re.search(tok, s.get("name") or ""):
        return True
    wt = (s.get("worktree_path") or "").rstrip("/")
    return bool(wt) and _ticket_branch_num(os.path.basename(wt)) == n


class LocalWorkSignals:
    """local(n, ours) for orphan relaunch (#762): reason string when ticket
    n looks worked outside a watcher-launched session on this machine, else
    None. Checks the ticket's local worktree(s) (`git worktree list`; branch
    or dir `N-...`) and its branch:

    - uncommitted changes (not for `ours`: our own dead lead leaves them)
    - a changed/untracked file (or untracked dir) modified within `window`
      minutes; an untracked tree too large to scan (WALK_CAP entries)
      counts as worked (fail closed)
    - a process whose command line references the worktree, or whose cwd
      is inside it (not `ours`: our dead lead may leave QA services behind)
    - a commit on `N-...` (local or origin) within `window` minutes

    Prunable worktrees (dir gone) are skipped. The worktree list, process
    table and process cwds are read at most once per tick (new_tick() drops
    the cache). Raises when git/ps fails (fail closed). Reasons read
    `<subject> (<detail>)`; the part before " (" is stable across ticks
    (the watcher logs once per that key)."""

    WALK_CAP = 2000  # entries (files and dirs) looked at per untracked dir
    STATUS_TIMEOUT = 15  # seconds for `git status` of one worktree

    def __init__(self, run=subprocess.run, clock=time.time, window=30,
                 own_pid=None, lstat=os.lstat, walk=os.walk, repo=None,
                 cwds=None):
        self.run, self.clock, self.window = run, clock, window
        self.repo = repo  # git commands run here (default: our cwd)
        self.own_pid = os.getpid() if own_pid is None else own_pid
        self.lstat, self.walk = lstat, walk
        self._cwds_fn = cwds or self._read_cwds
        self._wts = None
        self._ps = None
        self._cwds = None

    def new_tick(self):
        self._wts = self._ps = self._cwds = None

    def _call(self, argv, timeout=60):
        env = dict(os.environ, GIT_TERMINAL_PROMPT="0")
        r = self.run(argv, capture_output=True, text=True, timeout=timeout,
                     env=env, cwd=self.repo)
        if r.returncode != 0:
            raise RuntimeError("%s failed: %s" % (" ".join(argv[:3]),
                               (r.stderr or "").strip()[:200]))
        return r.stdout or ""

    def worktrees(self):
        """{n: [(path, branch)]} from `git worktree list --porcelain -z`;
        prunable entries and missing dirs are skipped."""
        if self._wts is None:
            out = {}
            raw = self._call(["git", "worktree", "list", "--porcelain",
                              "-z"])
            path, branch, prunable = None, "", False
            for f in raw.split("\0") + [""]:
                if f.startswith("worktree "):
                    path, branch, prunable = f[len("worktree "):], "", False
                elif f.startswith("branch ") and path:
                    branch = f[len("branch "):]
                    if branch.startswith("refs/heads/"):
                        branch = branch[len("refs/heads/"):]
                elif f.startswith("prunable"):
                    prunable = True
                elif not f and path:
                    num = _wt_ticket_num(path, branch)
                    if num is not None and not prunable \
                            and os.path.isdir(path):
                        out.setdefault(num, []).append((path, branch))
                    path = None
            self._wts = out
        return self._wts

    def processes(self):
        """[(pid, command)] from `ps`, without our own process."""
        if self._ps is None:
            rows = []
            for line in self._call(["ps", "-axww", "-o",
                                    "pid=,command="]).splitlines():
                parts = line.strip().split(None, 1)
                if len(parts) == 2 and parts[0].isdigit() \
                        and int(parts[0]) != self.own_pid:
                    rows.append((int(parts[0]), parts[1]))
            self._ps = rows
        return self._ps

    def _read_cwds(self):
        """[(pid, cwd)] of running processes: /proc on Linux, else `lsof`.
        Best effort (the command-line match is the primary signal): an
        unavailable lsof yields []."""
        rows = []
        if os.path.isdir("/proc/self"):
            for d in os.listdir("/proc"):
                if d.isdigit():
                    try:
                        rows.append((int(d), os.readlink("/proc/%s/cwd" % d)))
                    except OSError:
                        continue
            return rows
        try:
            r = self.run(["lsof", "-w", "-n", "-d", "cwd", "-Fpn"],
                         capture_output=True, text=True, timeout=30)
        except (OSError, subprocess.TimeoutExpired):
            return rows
        pid = None
        # lsof exits 1 when it could not inspect some processes: keep the rest
        for line in (r.stdout or "").splitlines():
            if line.startswith("p") and line[1:].isdigit():
                pid = int(line[1:])
            elif line.startswith("n") and pid is not None:
                rows.append((pid, line[1:]))
        return rows

    def cwds(self):
        if self._cwds is None:
            self._cwds = [(p, c) for p, c in self._cwds_fn()
                          if p != self.own_pid]
        return self._cwds

    def dirty(self, path):
        """Paths (relative) from `git status --porcelain -z` of the worktree
        (renames give the new name). --no-optional-locks: our status call
        must not touch the index."""
        out = self._call(["git", "--no-optional-locks", "-C", path, "status",
                          "--porcelain", "-z"], timeout=self.STATUS_TIMEOUT)
        files, recs, i = [], out.split("\0"), 0
        while i < len(recs):
            rec = recs[i]
            i += 1
            if len(rec) < 4:
                continue
            files.append(rec[3:])
            if "R" in rec[:2] or "C" in rec[:2]:  # index or worktree column
                i += 1  # the next record is the rename/copy source
        return files

    def recent_file(self, path, files, strict=True):
        """(kind, relpath) for a changed/untracked file under path, or an
        untracked dir or anything under it, modified within the window
        (kind "recent"); ("too-large", dir) when an untracked dir has more
        than WALK_CAP entries (fail closed) and `strict`; without `strict`
        (our own dead lead's leftovers) the rest of that dir is skipped.
        Else None. lstat: symlinks are not followed."""
        cutoff = self.clock() - self.window * 60

        def recent(p):
            try:
                return self.lstat(p).st_mtime >= cutoff
            except OSError:
                return False  # deleted since `git status`: nothing to stat

        for f in files:
            full = os.path.join(path, f)
            if recent(full):
                return "recent", f
            if not f.endswith("/"):
                continue
            hit = self._walk_recent(path, full, recent)
            if hit == "too-large":
                if strict:
                    return "too-large", f
            elif hit:
                return "recent", hit
        return None

    def _walk_recent(self, path, full, recent):
        """relpath of a recent entry under untracked dir `full`, the string
        "too-large" past WALK_CAP entries, else None."""
        seen = 0
        for root, dirs, names in self.walk(full):
            for x in dirs + names:
                seen += 1
                if seen > self.WALK_CAP:
                    return "too-large"
                p = os.path.join(root, x)
                if recent(p):
                    return os.path.relpath(p, path)
        return None

    def process_in(self, path):
        """(pid, how) for a running process whose command line references
        the worktree by its full path or as `.worktrees/<dir>` (a relative
        launch), or whose cwd is inside the worktree."""
        p = path.rstrip("/")
        pats = [re.escape(p),
                re.escape(".worktrees/" + os.path.basename(p))]
        rx = re.compile(r"(?:%s)(?:/|\s|$)" % "|".join(pats))
        for pid, cmd in self.processes():
            if rx.search(cmd):
                return pid, "command line"
        real = os.path.realpath(p)
        for pid, cwd in self.cwds():
            for q in (p, real):
                if cwd == q or cwd.startswith(q + "/"):
                    return pid, "cwd"
        return None

    def recent_commit(self, branch):
        """Newest commit time on refs/heads/<branch> or origin/<branch> when
        it is within the window, else None."""
        if not branch:
            return None
        out = self._call(["git", "for-each-ref",
                          "--format=%(committerdate:unix)",
                          "refs/heads/" + branch,
                          "refs/remotes/origin/" + branch])
        times = [int(x) for x in out.split() if x.isdigit()]
        if times and max(times) >= self.clock() - self.window * 60:
            return max(times)
        return None

    def __call__(self, n, ours=False):
        for path, branch in self.worktrees().get(n, []):
            name = os.path.basename(path.rstrip("/"))
            files = self.dirty(path)
            if files and not ours:
                return "worktree %s has uncommitted changes (%d files)" % (
                    name, len(files))
            hit = self.recent_file(path, files, strict=not ours)
            if hit and hit[0] == "recent":
                return ("worktree %s has files modified in the last %g min "
                        "(newest seen: %s)" % (name, self.window, hit[1]))
            if hit:
                return ("worktree %s has an untracked dir too large to scan "
                        "(%s, over %d entries)" % (name, hit[1],
                                                   self.WALK_CAP))
            if not ours:
                proc = self.process_in(path)
                if proc:
                    return "worktree %s has a running process (pid %d, %s)" \
                        % (name, proc[0], proc[1])
            if self.recent_commit(branch):
                return "branch %s has a commit in the last %g min" % (
                    branch, self.window)
        return None


def issues_self_login(run=subprocess.run):
    """Our issues-api login (from `issues auth whoami`), or None."""
    try:
        r = run(["issues", "auth", "whoami"], capture_output=True, text=True,
                timeout=60)
    except (OSError, subprocess.TimeoutExpired):
        return None
    m = re.search(r"^\s*Login:\s*(\S+)", r.stdout or "", re.M)
    return m.group(1) if m else None


ISSUES_CLI_FIX = ("build services/issues-cli from current source (npm ci && "
                  "npm run build) and put it on PATH: `npm link` there, or a "
                  "shim running `node <repo>/services/issues-cli/dist/index.js"
                  " \"$@\"` first on PATH")


def issues_cli_api_url(env=None, home=None):
    """The issues API URL the `issues` CLI will use, mirroring its getApiUrl
    (services/issues-cli/src/config.ts): a non-empty ISSUES_API_URL, then a
    truthy apiUrl in ~/.issues-cli/config.json. None when it would fall back
    to its http://localhost:4000 default (#815)."""
    env = os.environ if env is None else env
    if env.get("ISSUES_API_URL"):
        return env["ISSUES_API_URL"]
    home = home or os.path.expanduser("~")
    try:
        with open(os.path.join(home, ".issues-cli", "config.json")) as f:
            url = json.load(f).get("apiUrl")
    except (OSError, ValueError, AttributeError):
        return None
    return url or None


def preflight(hub_url, env=None, which=shutil.which, home=None):
    """Host prerequisites, checked once at startup so a missing one is one
    clear line instead of an IssuesError on every tick (#815). Returns that
    line, or None when all are present."""
    missing = []
    if not which("issues"):
        missing.append("`issues` CLI not found on PATH (%s)" % ISSUES_CLI_FIX)
    if not issues_cli_api_url(env, home):
        missing.append("no issues API URL, so the CLI would use "
                       "http://localhost:4000 (export ISSUES_API_URL=<graphql "
                       "URL, e.g. https://cadence.example.com/graphql> or set "
                       "apiUrl in ~/.issues-cli/config.json; for a local "
                       "server, export ISSUES_API_URL=http://localhost:4000)")
    if not hub_url:
        missing.append("no agent-hub URL (export CADENCE_API_URL=<hub base "
                       "URL, e.g. https://cadence.example.com> or pass --hub)")
    if not missing:
        return None
    return "watcher prerequisites missing: " + "; ".join(missing)


# ------------------------------------------- parent session binding (#855)
#
# A watcher started with `nohup … &` from a Claude Code session loses its
# network when that session ends (the sandbox proxy dies with it) but its
# PID lives on. So it binds to the launching session and stops, state
# saved, when that process is gone; a new session restarts it from the
# registry (`watcher.py status`).

PROC_ROOT = "/proc"
_MAX_ANCESTORS = 64


class ProcLookupError(Exception):
    """The process table could not be read (not: no such process)."""


def _ps(fields, pid, run=subprocess.run):
    """`ps -o FIELDS -p PID` output, stripped; "" when there is no such
    process (exit 1, no output). Raises ProcLookupError when ps cannot run
    or fails otherwise, so a broken ps never reads as "process gone"."""
    try:
        r = run(["ps", "-o", fields, "-p", str(pid)], capture_output=True,
                text=True, timeout=10, env=dict(os.environ, LC_ALL="C"))
    except (OSError, subprocess.SubprocessError) as e:
        raise ProcLookupError("ps: %s" % e)
    out = (r.stdout or "").strip()
    if r.returncode == 0 or (r.returncode == 1 and not out):
        return out if r.returncode == 0 else ""
    raise ProcLookupError("ps exited %d" % r.returncode)


def _proc_stat(pid, proc_root):
    """Fields after the command name in /proc/PID/stat (field 3 first), None
    for no such process; parsed after the last ")" so a command name with
    spaces or parentheses cannot shift them. Raises ProcLookupError."""
    try:
        with open(os.path.join(proc_root, str(pid), "stat")) as f:
            line = f.read()
    except FileNotFoundError:
        return None
    except OSError as e:
        raise ProcLookupError("/proc: %s" % e)
    return line.rpartition(")")[2].split()


def proc_start(pid, proc_root=None, run=subprocess.run):
    """Identity of PID's start time ("proc:<ticks>" from /proc, else `ps -o
    lstart=` whitespace-normalized); None when there is no such process or
    it is a zombie. Port of proc_ident in device-run.sh. Raises
    ProcLookupError when it cannot be determined."""
    proc_root = PROC_ROOT if proc_root is None else proc_root
    if os.path.isdir(proc_root):
        f = _proc_stat(pid, proc_root)
        if f is None or not f or f[0] == "Z":
            return None
        if len(f) < 20 or not f[19].isdigit():
            raise ProcLookupError("/proc/%s/stat unreadable" % pid)
        return "proc:" + f[19]
    out = _ps("stat=,lstart=", pid, run)
    state, _, start = out.partition(" ")
    if not state or state.startswith("Z") or not start.strip():
        return None
    return " ".join(start.split())


def proc_parent(pid, proc_root=None, run=subprocess.run):
    """(ppid, names, uid) for PID, or None when there is no such process;
    names are the basenames of its comm and its first argv word."""
    proc_root = PROC_ROOT if proc_root is None else proc_root
    if os.path.isdir(proc_root):
        f = _proc_stat(pid, proc_root)
        if not f or len(f) < 2 or not f[1].isdigit():
            return None
        try:
            uid = os.stat(os.path.join(proc_root, str(pid))).st_uid
            with open(os.path.join(proc_root, str(pid), "comm")) as fh:
                comm = fh.read().strip()
        except FileNotFoundError:
            return None
        except OSError as e:
            raise ProcLookupError("/proc: %s" % e)
        args = proc_cmdline(pid, proc_root, run) or ""
        ppid = int(f[1])
    else:
        ppid, uid = _ps("ppid=", pid, run), _ps("uid=", pid, run)
        if not ppid.isdigit() or not uid.isdigit():
            return None
        comm = _ps("comm=", pid, run)
        args = _ps("args=", pid, run)
        ppid, uid = int(ppid), int(uid)
    first = args.split()[0] if args.split() else ""
    return (ppid, tuple(os.path.basename(n) for n in (comm, first) if n),
            uid)


def proc_cmdline(pid, proc_root=None, run=subprocess.run):
    """PID's command line (space-joined), None when there is no such process
    (or a zombie, whose /proc cmdline is empty)."""
    proc_root = PROC_ROOT if proc_root is None else proc_root
    if os.path.isdir(proc_root):
        try:
            with open(os.path.join(proc_root, str(pid), "cmdline"),
                      "rb") as f:
                raw = f.read()
        except FileNotFoundError:
            return None
        except OSError as e:
            raise ProcLookupError("/proc: %s" % e)
        text = raw.replace(b"\0", b" ").decode("utf-8", "replace").strip()
        return text or None
    return _ps("args=", pid, run) or None


def _pid_value(v):
    """int pid > 1 from a string, else None."""
    v = (v or "").strip()
    if not re.fullmatch(r"[1-9][0-9]{0,9}", v) or int(v) <= 1:
        return None
    return int(v)


def _is_our_claude(info, uid):
    """proc_parent() info names a `claude` process owned by uid."""
    return (info is not None and info[2] == uid
            and any(os.path.basename(n) == "claude" for n in info[1]))


def find_parent(env=None, ppid=None, parent_of=None, start_of=None,
                uid=None):
    """(pid, start) of the Claude Code session that launched us, or None.

    CLAUDE_PID (exported by Claude Code to Bash-tool shells) wins when it
    names a live `claude` process of our uid; start is None when it is
    already gone (the caller stops). A live CLAUDE_PID that is not our
    claude is ignored (#855). Else the nearest `claude` ancestor of ours,
    walking up from `ppid` (port of find_claude_ancestor in
    device-lock.sh). The caller captures ppid first thing at startup:
    `nohup … &` reparents us to 1 once the launching shell exits.
    Raises ProcLookupError when the process table cannot be read."""
    env = os.environ if env is None else env
    parent_of = parent_of or proc_parent
    start_of = start_of or proc_start
    uid = os.getuid() if uid is None else uid
    pid = _pid_value(env.get("CLAUDE_PID"))
    if pid is not None:
        start = start_of(pid)
        if start is None:
            return pid, None
        if _is_our_claude(parent_of(pid), uid):
            return pid, start
    p = os.getppid() if ppid is None else ppid
    seen = set()
    for _ in range(_MAX_ANCESTORS):
        if not isinstance(p, int) or p <= 1 or p in seen:
            return None
        seen.add(p)
        info = parent_of(p)
        if info is None:
            return None
        if _is_our_claude(info, uid):
            start = start_of(p)
            return (p, start) if start is not None else None
        p = info[0]
    return None


class ParentBind:
    """The launching session: pid plus its start identity (#855)."""

    def __init__(self, pid, start, start_of=None):
        self.pid, self.start = pid, start
        self._start_of = start_of
        self.error = None

    def check(self):
        """"alive", "gone" (exited, or its PID now names another process),
        or "unknown" (the lookup failed; self.error says why)."""
        try:
            cur = (self._start_of or proc_start)(self.pid)
        except ProcLookupError as e:
            self.error = str(e)
            return "unknown"
        if self.start is None or cur is None or cur != self.start:
            return "gone"
        return "alive"


def parent_gone(w, parent):
    """True when the bound parent session has ended (logged). A failed
    check is logged once and never stops the watcher."""
    if parent is None:
        return False
    st = parent.check()
    if st == "gone":
        w.log("parent session ended (pid %d, started %s), stopping"
              % (parent.pid, parent.start or "?"))
        return True
    if st == "unknown":
        w.log_once(("parent", "check"),
                   "parent session check failed: %s; still running"
                   % parent.error)
    return False


def bind_parent(w, no_bind=False, ppid=None):
    """ParentBind for run_forever, or None to run unbound. A CLAUDE_PID
    already gone gives a bind whose first check stops the watcher. `ppid`
    is our parent as captured at the top of main()."""
    if no_bind:
        w.log("--no-parent-bind: not bound to a parent session")
        return None
    try:
        found = find_parent(ppid=ppid)
    except ProcLookupError as e:
        w.log_once(("parent", "check"),
                   "parent session check failed: %s; still running" % e)
        return None
    if found is None:
        w.log("no parent Claude Code session found: running unbound")
        return None
    pid, start = found
    if start is not None:
        w.log("bound to parent session (pid %d, started %s)" % (pid, start))
        # --reexec-on-update keeps the environment but by then the ancestor
        # walk finds nothing (we are reparented): export the bound pid so
        # the new image rebinds to the same session (#855).
        os.environ["CLAUDE_PID"] = str(pid)
    return ParentBind(pid, start)


# ------------------------------------------------ watcher registry (#855)
#
# <git common dir>/cadence-watchers/<mode>-<project>.json records how each
# watcher was started, so any later session in this repo (even one that
# cannot see the old session's scratchpad) can find and restart both.
# `status` prints a command an agent runs, so entries are untrusted: only
# private files of ours are read, every field is validated, the recorded
# argv must re-parse to the entry's own mode and state dir, and the restart
# runs from this repo's main checkout with python3 or the state dir's venv.

REGISTRY_DIR = "cadence-watchers"
_REGISTRY_MAX = 64 * 1024


def _git_out(argv, run=subprocess.run):
    try:
        r = run(["git"] + argv, capture_output=True, text=True, timeout=30)
    except (OSError, subprocess.SubprocessError):
        return ""
    return (r.stdout or "").strip() if r.returncode == 0 else ""


def registry_dir(run=subprocess.run):
    """This repo's registry dir (shared by all worktrees), None outside git."""
    out = _git_out(["rev-parse", "--path-format=absolute",
                    "--git-common-dir"], run)
    return os.path.join(out, REGISTRY_DIR) if out else None


def main_checkout(run=subprocess.run):
    """This repo's main checkout (first `git worktree list` entry) or None."""
    first = _git_out(["worktree", "list", "--porcelain"], run).split("\n")[0]
    return first[len("worktree "):] if first.startswith("worktree ") \
        else None


def registry_name(mode, project):
    return re.sub(r"[^A-Za-z0-9._-]", "_", "%s-%s" % (mode, project)) \
        + ".json"


def _untrusted(st, what):
    """Why an lstat() result is not a private file/dir of ours, or None."""
    if stat.S_ISLNK(st.st_mode):
        return "%s is a symlink" % what
    if st.st_uid != os.getuid():
        return "%s is owned by uid %d" % (what, st.st_uid)
    if st.st_mode & 0o022:
        return "%s is group/world writable" % what
    return None


def register_watcher(mode, project, state_dir, argv, now=time.time,
                     run=subprocess.run):
    """Write this watcher's registry entry (0600 in a 0700 dir, atomic).
    Returns its path, None outside a git repo; raises OSError, also for a
    registry dir that is a symlink, not ours, or group/world writable."""
    d = registry_dir(run)
    if not d:
        return None
    try:
        os.mkdir(d, 0o700)
    except FileExistsError:
        pass
    st = os.lstat(d)
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        raise OSError("%s is a symlink or not a directory" % d)
    if st.st_uid == os.getuid() and st.st_mode & 0o777 != 0o700:
        try:
            os.chmod(d, 0o700)
        except OSError:
            pass  # re-checked below
        st = os.lstat(d)
    why = _untrusted(st, "registry dir %s" % d)
    if why:  # never write into a dir someone else owns or can write
        raise OSError(why)
    rec = {"mode": mode, "project": project,
           "state_dir": os.path.abspath(state_dir), "cwd": os.getcwd(),
           "argv": list(argv), "python": sys.executable, "started": now()}
    path = os.path.join(d, registry_name(mode, project))
    fd, tmp = tempfile.mkstemp(dir=d, prefix=".", suffix=".tmp")  # 0600
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(rec, f)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise
    return path


def _read_registry(path):
    """(record, None) or (None, note) for one registry file. Only a private
    regular file of ours is read (opened without following a symlink)."""
    try:
        st = os.lstat(path)
    except OSError:
        return None, "unreadable registry entry"
    why = _untrusted(st, "file")
    if not why and not stat.S_ISREG(st.st_mode):
        why = "not a regular file"
    if why:
        return None, "untrusted registry entry: %s" % why
    try:
        fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
                     | getattr(os, "O_NONBLOCK", 0))
        with os.fdopen(fd, "rb") as f:
            fst = os.fstat(f.fileno())
            if (fst.st_dev, fst.st_ino) != (st.st_dev, st.st_ino):
                return None, "untrusted registry entry: file changed"
            rec = json.loads(f.read(_REGISTRY_MAX + 1)[:_REGISTRY_MAX]
                             .decode("utf-8"))
    except (OSError, ValueError, RecursionError):
        # RecursionError: deeply nested JSON (`[[[[…`) must not crash status
        return None, "unreadable registry entry"
    rec = _registry_entry(rec)
    return (rec, None) if rec else (None, "unreadable registry entry")


def _registry_entry(rec):
    """Validated registry record, or None. Every string must be printable
    (no control, C1, line/paragraph separator or bidi characters), so a
    field cannot fake a status line. `python` is ignored (S1)."""
    if not isinstance(rec, dict):
        return None
    strs = ("mode", "project", "state_dir", "cwd")
    if not all(isinstance(rec.get(k), str) and rec[k]
               and rec[k].isprintable() for k in strs):
        return None
    argv = rec.get("argv")
    if not isinstance(argv, list) or not all(
            isinstance(a, str) and a.isprintable() for a in argv):
        return None
    if rec["mode"] not in ("refine", "lead"):
        return None
    if not (os.path.isabs(rec["state_dir"]) and os.path.isabs(rec["cwd"])):
        return None
    if isinstance(rec.get("started"), bool) or not isinstance(
            rec.get("started"), (int, float)):
        return None
    return {k: rec[k] for k in strs + ("argv", "started")}


class _ArgvError(Exception):
    pass


class _StrictParser(argparse.ArgumentParser):
    """build_parser() for a recorded argv: errors raise, nothing prints."""

    def error(self, message):
        raise _ArgvError(message)

    def exit(self, status=0, message=None):
        raise _ArgvError(message or "exits (e.g. --help)")

    def _print_message(self, message, file=None):
        pass


def _argv_state_dir(rec):
    """(raw --state-dir, None) when the recorded argv re-parses with the
    watcher's own options to the entry's mode and state dir (a relative one
    against the entry's cwd, which _restart_problem has checked is the main
    checkout), else (None, reason)."""
    try:
        a = build_parser(_StrictParser).parse_args(rec["argv"])
    except _ArgvError as e:
        return None, "recorded argv does not parse: %s" % e
    if a.cmd:
        return None, "recorded argv is a subcommand"
    if a.mode != rec["mode"]:
        return None, "recorded argv --mode is not %s" % rec["mode"]
    if not a.state_dir or os.path.normpath(os.path.join(
            rec["cwd"], a.state_dir)) != os.path.normpath(rec["state_dir"]):
        return None, "recorded argv --state-dir is not the entry's state dir"
    return a.state_dir, None


def _restart_problem(rec, root):
    """Why no restart line may be printed for rec, or None."""
    if not root:
        return "cannot find this repo's main checkout"
    if os.path.realpath(rec["cwd"]) != os.path.realpath(root):
        return "registry cwd is not this repo's main checkout"
    try:
        why = _untrusted(os.lstat(rec["state_dir"]), "state dir")
    except OSError as e:
        why = "state dir: %s" % e.strerror
    return why or _argv_state_dir(rec)[1]


def _restart_python(state_dir):
    """<state_dir>/venv/bin/python, else python3; the recorded python is
    never used. The state dir already passed _untrusted, so the venv is
    trusted when venv/ and venv/bin/ are real dirs of ours without
    group/world write, and bin/python is a private regular file of ours or
    a symlink (as venv makes it) to an executable that exists."""
    venv = os.path.join(state_dir, "venv")
    bindir = os.path.join(venv, "bin")
    p = os.path.join(bindir, "python")
    try:
        for d in (venv, bindir):
            st = os.lstat(d)
            if not stat.S_ISDIR(st.st_mode) or _untrusted(st, "dir"):
                return "python3"
        st = os.lstat(p)
    except OSError:
        return "python3"
    if stat.S_ISLNK(st.st_mode):
        ok = os.path.exists(p) and os.access(p, os.X_OK)
    else:
        ok = stat.S_ISREG(st.st_mode) and not _untrusted(st, "python")
    return p if ok else "python3"


def _restart_line(rec, root):
    cmd = [_restart_python(rec["state_dir"]), "-u",
           os.path.abspath(__file__)] + rec["argv"]
    log = os.path.join(rec["state_dir"], "watcher.log")
    return "  restart: (cd %s && exec nohup %s >> %s 2>&1) &" % (
        shlex.quote(root), " ".join(shlex.quote(a) for a in cmd),
        shlex.quote(log))


def _heartbeat(state_dir):
    """mtime of state.json, else of pid (as the Monitor loop reads it)."""
    for name in ("state.json", "pid"):
        try:
            return os.stat(os.path.join(state_dir, name)).st_mtime
        except OSError:
            continue
    return None


def _watcher_status(rec, stale_after, now, cmdline, raw_sd=None):
    """(word, line, pid) for one registry record. A live watcher's command
    line names watcher.py and its state dir (absolute, or `raw_sd`, the
    validated --state-dir as recorded); anything else is a reused PID."""
    head = "mode=%s project=%s" % (rec["mode"], rec["project"])
    sd = rec["state_dir"]
    if not os.path.isdir(sd):
        return "GONE", "WATCHER GONE %s state_dir=%s (state dir missing)" \
            % (head, sd), None
    try:
        with open(os.path.join(sd, "pid")) as f:
            raw = f.read(64)
    except OSError:
        raw = None
    pid = _pid_value(raw) if raw is not None else None
    reason = None
    if raw is None:
        reason = "pid file missing"
    elif pid is None:
        reason = "bad pid file"
    else:
        try:
            cmd = cmdline(pid)
        except ProcLookupError as e:
            return "UNKNOWN", ("WATCHER UNKNOWN %s pid=%d state_dir=%s "
                               "(process check failed: %s)"
                               % (head, pid, sd, e)), pid
        if cmd is None:
            reason = "process %d is gone" % pid
        elif "watcher.py" not in cmd or not (
                sd in cmd or (raw_sd and raw_sd in cmd)):
            reason = ("pid %d is not a watcher.py process for this state "
                      "dir (PID reused)" % pid)
    if reason:
        return "DEAD", "WATCHER DEAD %s pid=%s state_dir=%s (%s)" % (
            head, pid if pid is not None else "-", sd, reason), pid
    beat = _heartbeat(sd)
    age = int(max(0, now() - beat)) if beat is not None else -1
    word = "OK" if 0 <= age <= stale_after else "STALE"
    return word, "WATCHER %s %s pid=%d age=%ds state_dir=%s" % (
        word, head, pid, age, sd), pid


def _registry_files(d):
    """[(path, record or None, note)] for every *.json in the registry."""
    try:
        st = os.lstat(d)
        names = sorted(n for n in os.listdir(d) if n.endswith(".json"))
    except OSError:
        return []
    why = _untrusted(st, "registry dir")
    out = []
    for n in names:
        path = os.path.join(d, n)
        if why:
            out.append((path, None, "untrusted registry entry: %s" % why))
        else:
            out.append((path,) + _read_registry(path))
    return out


def cmd_status(args, out=None, now=time.time, cmdline=None,
               run=subprocess.run):
    """`watcher.py status`: report every watcher registered for this repo,
    with stop/restart commands for each one not running. Exit status 0
    when all are OK (or none are registered), else 1 (#855)."""
    out = out or sys.stdout
    cmdline = cmdline or proc_cmdline
    d = registry_dir(run)
    files = _registry_files(d) if d else []
    entries = sorted((rec["mode"], rec["project"], path, rec)
                     for path, rec, _ in files if rec)
    bad = [(path, note) for path, rec, note in files if not rec]
    if args.forget:
        for mode, _, path, _ in entries:
            if mode == args.forget:
                os.remove(path)
                out.write("forgot %s\n" % path)
        return 0
    if not files:
        out.write("no watchers registered for this repo\n")
        return 0
    root = main_checkout(run)
    ok = not bad
    for _, _, _, rec in entries:
        problem = _restart_problem(rec, root)
        raw_sd = None if problem else _argv_state_dir(rec)[0]
        word, line, pid = _watcher_status(rec, args.stale_after, now,
                                          cmdline, raw_sd)
        ok = ok and word == "OK"
        if word not in ("STALE", "DEAD"):
            out.write(line + "\n")
        elif problem:
            out.write("%s (no restart: %s)\n" % (line, problem))
        else:
            out.write(line + "\n")
            if word == "STALE":  # stop it first, or the restart is a twin
                out.write("  stop: kill %d\n" % pid)
            out.write(_restart_line(rec, root) + "\n")
    for path, note in bad:
        out.write("WATCHER ? %s (%s)\n" % (path, note))
    return 0 if ok else 1


def cmd_peek(args):
    api = os.environ.get("CADENCE_API_URL", "").rstrip("/")
    hub_url = args.hub or (api + "/api/v1" if api else "")
    try:
        hub = Hub(hub_url)
        host = args.host or find_session_host(hub, args.session) \
            or resolve_host(hub, None, None)
        text = peek_screen(hub_url, host, args.session)
    except PeekUnavailable:
        sys.exit("peek needs the optional `websockets` package "
                 "(use a venv, e.g. python3 -m venv V && V/bin/pip install websockets)")
    except ValueError as e:
        sys.exit(str(e))
    sys.stdout.write(strip_ansi(text))


def session_options(args, directory="."):
    """(Watcher kwargs, log_startup) for per-ticket LLM selection (#868),
    from the parsed args and the repo's `## Ticket Watcher` section in
    `directory`. log_startup(log) logs the config and cap lines once the
    Watcher exists. Exits on a bad --allow-model name."""
    for m in args.allow_model:
        if not _model_syntax_ok(m):
            sys.exit("bad --allow-model name: %r" % m)
    cfg_file, cfg = read_watcher_config(directory)
    kw = {"watcher_config": cfg, "max_model_tier": args.max_model_tier,
          "allow_models": args.allow_model, "max_effort": args.max_effort}

    def log_startup(log):
        if cfg_file:
            log("session config from %s: %s" % (cfg_file, ", ".join(
                "%s=%s" % (k, _log_safe(v)) for k, v in sorted(cfg.items()))
                or "no keys"))
        if args.max_model_tier or args.allow_model or args.max_effort:
            log("operator model cap: max tier %s, allowed models %s, max "
                "effort %s" % (args.max_model_tier or "none",
                               ", ".join(args.allow_model) or "any",
                               args.max_effort or "none"))
    return kw, log_startup


def build_parser(cls=argparse.ArgumentParser):
    ap = cls(description=__doc__)
    sub = ap.add_subparsers(dest="cmd")
    pk = sub.add_parser("peek", help="read-only screen peek of a session")
    pk.add_argument("session")
    pk.add_argument("--host")
    pk.add_argument("--hub")
    stp = sub.add_parser("status", help="report this repo's registered "
                         "watchers, with restart commands (#855)")
    stp.add_argument("--stale-after", type=float, default=300,
                     metavar="SECONDS",
                     help="heartbeat age that counts as STALE (default 300)")
    stp.add_argument("--forget", choices=["refine", "lead"], metavar="MODE",
                     help="delete the registry entries for MODE (a watcher "
                          "stopped on purpose)")
    ap.add_argument("--mode", choices=["refine", "lead"])
    ap.add_argument("--state-dir")
    ap.add_argument("--project")
    ap.add_argument("--hub")
    ap.add_argument("--host")
    ap.add_argument("--profile")
    ap.add_argument("--max", type=int, metavar="N",
                    help="most sessions live at once, tracked or untracked "
                         "(default: %d in lead mode, %d in refine mode; "
                         "must be at least 1)"
                         % (DEFAULT_MAX["lead"], DEFAULT_MAX["refine"]))
    ap.add_argument("--poll", type=int, default=30)
    ap.add_argument("--include", default="",
                    help="with --new-only: comma-separated existing ticket "
                         "numbers to launch anyway. 'all' is accepted (the "
                         "default already works every existing ticket)")
    ap.add_argument("--new-only", action="store_true",
                    help="do not launch tickets already in the source state "
                         "at first start (unless listed in --include); only "
                         "tickets that arrive later are worked")
    ap.add_argument("--no-orphans", action="store_true",
                    help="lead mode: do not relaunch IN_PROGRESS tickets "
                         "that have no session")
    ap.add_argument("--orphan-grace", type=float, default=10,
                    help="lead mode: minutes a ticket must be an orphan "
                         "before it is relaunched (default 10)")
    ap.add_argument("--activity-window", type=float, default=30,
                    help="lead mode: an orphan whose worktree has a file "
                         "change or whose branch has a commit within this "
                         "many minutes is not relaunched (default 30)")
    ap.add_argument("--self-login",
                    help="lead mode: our issues login; tickets assigned to "
                         "anyone else are not launched (default: from "
                         "`issues auth whoami`)")
    ap.add_argument("--nudge-after", type=float, default=10,
                    help="lead mode: minutes idle before nudging (default 10)")
    ap.add_argument("--refine-idle-reap", type=float, default=5,
                    help="refine mode: minutes a session may sit idle with "
                         "its ticket still BACKLOG before it is deleted "
                         "(default 5)")
    ap.add_argument("--hold", action="append", default=[], metavar="REGEX",
                    help="extra regex for permission prompts to HOLD (never "
                         "approve); matched against the command shown in the "
                         "dialog. Repeatable")
    ap.add_argument("--no-default-hold", action="store_true",
                    help="drop the built-in hold list (sudo, rm -rf, "
                         "--force, kill, ...); only --hold patterns apply")
    ap.add_argument("--allow-profile", action="append", default=[],
                    metavar="NAME",
                    help="profile a `profile:` ticket label may name besides "
                         "this repo's own profiles (#822), e.g. a generic or "
                         "shell profile. Repeatable")
    ap.add_argument("--max-model-tier", choices=list(MODEL_TIERS),
                    help="operator cap (#868): a ticket label or repo default "
                         "may not pick a model above this tier (fast < "
                         "default < best); such tickets are held. Caps only "
                         "the models a ticket picks with a flag: no model "
                         "flag runs the profile's own model")
    ap.add_argument("--max-effort", choices=list(SESSION_EFFORTS),
                    help="operator cap (#868): a ticket label or repo default "
                         "may not set a higher effort (low < medium < high < "
                         "xhigh < max); such tickets are held")
    ap.add_argument("--allow-model", action="append", default=[],
                    metavar="NAME",
                    help="operator allow-list (#868): the only models (or "
                         "tier names) a ticket label or repo default may "
                         "pick; others are held. Repeatable")
    ap.add_argument("--reexec-on-update", action="store_true",
                    help="re-exec with the same argv when watcher.py changes "
                         "on disk and still compiles (state persists; the "
                         "PID stays the same)")
    ap.add_argument("--no-parent-bind", action="store_true",
                    help="keep running after the launching Claude Code "
                         "session ends (for supervised hosts such as "
                         "systemd/launchd)")
    return ap


def main(argv=None):
    # Our parent as launched, before any slow work: `nohup … &` reparents
    # us to 1 once the launching shell exits (#855).
    launch_ppid = os.getppid()
    ap = build_parser()
    args = ap.parse_args(argv)
    if args.cmd == "peek":
        return cmd_peek(args)
    if args.cmd == "status":
        sys.exit(cmd_status(args))
    if not args.mode or not args.state_dir:
        ap.error("--mode and --state-dir are required")
    if args.max is not None and args.max < 1:
        ap.error("--max must be at least 1 (got %d); omit it for the "
                 "default (lead %d, refine %d)"
                 % (args.max, DEFAULT_MAX["lead"], DEFAULT_MAX["refine"]))

    project = args.project
    if not project:
        prov, project = read_claude_md_project()
        if prov != "issues-api" or not project:
            sys.exit("ticket provider is not issues-api (or project_id missing) "
                     "in CLAUDE.md/AGENTS.md/GEMINI.md; this watcher only "
                     "supports issues-api")
    api = os.environ.get("CADENCE_API_URL", "").rstrip("/")
    hub_url = args.hub or (api + "/api/v1" if api else "")
    problem = preflight(hub_url)
    if problem:
        sys.exit(problem)
    try:
        hub = Hub(hub_url)
    except ValueError as e:
        sys.exit(str(e))
    profile = args.profile or repo_name() + "-claude"  # exits if no repo
    host = resolve_host(hub, profile, args.host)
    agent = next((a for a in hub.agents() if a["name"] == host), None)
    if not agent or profile not in (agent.get("profiles") or {}):
        sys.exit("profile %s not found on host %s" % (profile, host))
    try:
        projects = issues_json(["project", "list", "--json"], opener="[")
    except AuthExpired:
        sys.exit(AUTH_MSG)
    except IssuesError as e:
        sys.exit("cannot list projects: %s" % e)
    prefix = next((p["id"] for p in projects
                   if p["name"] == project or p["id"] == project), None)
    if not prefix:
        sys.exit("project %s not found in `issues project list`" % project)
    inc_all = args.include.strip().lower() == "all"
    try:
        inc = [] if inc_all else [int(x) for x in args.include.split(",")
                                  if x.strip()]
    except ValueError:
        sys.exit("--include takes comma-separated ticket numbers or 'all'")
    for p in args.allow_profile:
        if _SESSION_NAME_RE.fullmatch(p) is None:
            sys.exit("bad --allow-profile name: %r" % p)
    session_kw, session_log = session_options(args)  # exits on bad input
    hold = ([] if args.no_default_hold else list(DEFAULT_HOLD)) + args.hold
    try:
        for p in args.hold:
            re.compile(p)
    except re.error as e:
        sys.exit("bad --hold regex: %s" % e)
    # The orphan outside-work checks (#762) read this checkout's worktrees.
    repo_top = subprocess.run(["git", "rev-parse", "--show-toplevel"],
                              capture_output=True, text=True).stdout.strip()
    if args.mode == "lead" and not args.no_orphans and not repo_top:
        sys.exit("lead mode with orphan relaunch must run inside the repo "
                 "checkout (its worktrees are checked); or pass --no-orphans")
    if not os.path.isdir(args.state_dir):
        os.makedirs(args.state_dir, mode=0o700, exist_ok=True)
    with open(os.path.join(args.state_dir, "pid"), "w") as f:
        f.write(str(os.getpid()))
    w = Watcher(args.mode, hub, Issues(project), host, profile, prefix,
                args.state_dir, args.max, inc, include_all=inc_all,
                new_only=args.new_only,
                orphans=not args.no_orphans, nudge_after=args.nudge_after,
                refine_idle_reap=args.refine_idle_reap,
                orphan_grace=args.orphan_grace, merged_pr=gh_merged_pr,
                activity_window=args.activity_window, repo=repo_top,
                self_login=(args.self_login or issues_self_login())
                if args.mode == "lead" else None,
                hold=hold,
                peek=lambda h, s: peek_screen(hub_url, h, s),
                selfcheck=StaleCheck(__file__),
                reexec_on_update=args.reexec_on_update,
                allow_profiles=args.allow_profile, **session_kw)
    session_log(w.log)
    w.log("watching %s mode=%s host=%s profile=%s prefix=%s max=%d poll=%ds"
          % (project, args.mode, host, profile, prefix, w.max, args.poll))
    w.learn_own_harness()  # #869: the hub's harness for our profile
    if "/.worktrees/" in os.getcwd() + "/":
        w.log("warning: started from a worktree (%s); start the watcher from "
              "the repo root so removing the worktree cannot strand it"
              % os.getcwd())
    try:
        register_watcher(args.mode, project, args.state_dir,
                         sys.argv[1:] if argv is None else argv)
    except OSError as e:
        w.log("watcher registry write failed: %s" % e)
    # After --reexec-on-update this runs again: same env and PID, so the
    # watcher rebinds to the same session (#855).
    parent = bind_parent(w, args.no_parent_bind, ppid=launch_ppid)
    install_stop_handlers()
    run_forever(w, args.poll, argv=argv, parent=parent)


def _stop(signum, frame):
    # A second signal must not abort the final save in run_forever.
    for sig in (signal.SIGTERM, signal.SIGINT):
        signal.signal(sig, signal.SIG_IGN)
    raise SystemExit(128 + signum)


def install_stop_handlers():
    """SIGTERM/SIGINT end the watcher through SystemExit, so the tick's and
    run_forever's `finally` save the state before exit (#772)."""
    for sig in (signal.SIGTERM, signal.SIGINT):
        signal.signal(sig, _stop)


def run_forever(w, poll, sleep=time.sleep, argv=None, parent=None):
    """Tick every `poll` seconds. With `parent` (a ParentBind), return once
    the launching session is gone, checked before each tick, i.e. right
    after each sleep: the `finally` saves state and the process exits 0
    within one poll interval (#855)."""
    try:
        while not parent_gone(w, parent):
            w.tick()
            if w.will_reexec():
                reexec(w, argv)  # tick() saved; returns only if exec failed
            sleep(poll)
    finally:
        w.persist()
        w.log("watcher stopped, state saved")


def reexec(w, argv=None, execv=os.execv):
    """Replace this process with the updated watcher.py, same argv (#773).
    tick() has already saved state; the PID is unchanged. A failed exec
    is logged once with the restart prompt and never retried."""
    args = sys.argv[1:] if argv is None else list(argv)
    cmd = [sys.executable, "-u", w.selfcheck.source] + args
    w.log("CODE UPDATED on disk: re-executing %s" % w.selfcheck.source)
    try:
        execv(sys.executable, cmd)
    except OSError as e:
        w.reexec_failed = True
        w._once.add(("selfcheck", "code"))  # this line carries the prompt
        w.log("re-exec failed: %r; %s" % (e, CODE_UPDATED_MSG))


if __name__ == "__main__":
    main()
