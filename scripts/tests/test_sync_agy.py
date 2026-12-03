"""Unit tests for scripts/sync-agy.py (stdlib only).

Run from the repo root:
    python3 -m unittest discover -s scripts/tests -p 'test_*.py'

Generation happens in temp dirs only; the checked-in bundle is never touched.
"""

from __future__ import annotations

import contextlib
import importlib.util
import io
import os
from pathlib import Path
import tempfile
import unittest
from unittest import mock

SCRIPT = Path(__file__).resolve().parent.parent / "sync-agy.py"
_spec = importlib.util.spec_from_file_location("sync_agy", SCRIPT)
sync = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(sync)


def quiet(fn, *args, **kwargs):
    """Call fn with stdout/stderr captured; return (result, stderr)."""
    err = io.StringIO()
    with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
        result = fn(*args, **kwargs)
    return result, err.getvalue()


class FrontmatterTests(unittest.TestCase):
    def test_normal(self):
        block, body = sync.split_frontmatter("---\nname: x\ndescription: \"Hi: there\"\n---\nBody\n", "t")
        self.assertEqual(body, "Body\n")
        self.assertEqual(sync.parse_frontmatter(block, "t"), {"name": "x", "description": "Hi: there"})

    def test_folded(self):
        block, _ = sync.split_frontmatter(
            "---\nname: x\ndescription: >\n  first line\n  second line\nmodel: opus\n---\n", "t"
        )
        fields = sync.parse_frontmatter(block, "t")
        self.assertEqual(fields["description"], "first line second line")
        self.assertEqual(fields["model"], "opus")

    def test_missing(self):
        with self.assertRaises(sync.SyncError):
            sync.split_frontmatter("# No frontmatter\n", "t")

    def test_duplicate_key(self):
        with self.assertRaises(sync.SyncError):
            sync.parse_frontmatter("name: a\nname: b", "t")


class AgentMappingTests(unittest.TestCase):
    def test_tool_mapping(self):
        tools = sync.map_agent_tools(
            "tester", "Read, Edit, Write, Bash, Glob, Grep, Search, Read, mcp__issues__ticket_get", "t"
        )
        self.assertEqual(tools, ["read_file", "edit_file", "write_file", "run_command"])

    def test_read_only_agent_given_edit_raises(self):
        with self.assertRaises(sync.SyncError):
            sync.map_agent_tools("code-reviewer", "Read, Edit, Bash", "t")

    def test_read_only_agent_ok(self):
        self.assertEqual(sync.map_agent_tools("code-reviewer", "Read, Grep, Bash", "t"),
                         ["read_file", "run_command"])

    def test_unknown_tool_raises(self):
        with self.assertRaises(sync.SyncError):
            sync.map_agent_tools("tester", "Read, Teleport", "t")

    def test_search_web_only_for_specialist(self):
        with self.assertRaises(sync.SyncError):
            sync.map_agent_tools("tester", "Read, WebSearch", "t")
        self.assertIn("search_web", sync.map_agent_tools("agy-specialist", "Read, WebSearch", "t"))

    def test_model_mapping(self):
        self.assertEqual(sync.map_model("sonnet", "t"), "inherit")
        self.assertEqual(sync.map_model("opus", "t"), "pro")
        with self.assertRaises(sync.SyncError):
            sync.map_model("gpt-5", "t")

    def test_name_validation(self):
        self.assertEqual(sync.check_name("code-reviewer", "t"), "code-reviewer")
        for bad in ("../evil", "Upper", "-lead", "a/b", ""):
            with self.assertRaises(sync.SyncError, msg=bad):
                sync.check_name(bad, "t")


class TranslateTests(unittest.TestCase):
    def test_mcp_names(self):
        out = sync.translate_md(
            "Use `mcp__issues__ticket_get` or mcp__plugin_cadence_agent-hub-mcp__agent_session_find.\n",
            "x.md",
        )
        self.assertIn("call_mcp_tool cadence_issues-mcp/ticket_get", out)
        self.assertIn("call_mcp_tool cadence_agent-hub-mcp/agent_session_find", out)
        self.assertNotIn("mcp__", out)

    def test_commands_path(self):
        out = sync.translate_md('"$CADENCE_ROOT/commands/lead/scripts/x.sh"\n', "x.md")
        self.assertEqual(out, '"$CADENCE_ROOT/skills/lead/scripts/x.sh"\n')

    def test_root_block(self):
        text = sync.CANONICAL_ROOT_COMMENT + sync.CANONICAL_ROOT_BLOCK + "  exit 1\nfi\n"
        out = sync.translate_md(text, "x.md")
        self.assertEqual(out, sync.AGY_ROOT_COMMENT + sync.AGY_ROOT_BLOCK + "  exit 1\nfi\n")
        # The installed plugin is checked before a cwd-relative bundle.
        self.assertLess(out.index(".gemini/config/plugins/cadence"), out.index('[ -d ".agents/plugins/cadence"'))

    def test_drifted_root_block_raises(self):
        with self.assertRaises(sync.SyncError):
            sync.translate_md('elif [ -f ".claude-plugin/plugin.json" ]; then\n  CADENCE_ROOT="$(pwd)"\n', "x.md")

    def test_backticked_tools(self):
        out = sync.translate_md("Use `Read`, `Edit`, `Write`, `Bash` and `WebSearch`.\n", "x.md")
        self.assertEqual(out, "Use `read_file`, `edit_file`, `write_file`, `run_command` and `search_web`.\n")

    def test_prose_unchanged(self):
        text = "Read the file, then Edit it and Write a summary. Run Bash scripts. Agents review code.\n"
        self.assertEqual(sync.translate_md(text, "x.md"), text)

    def test_claude_only_forbidden(self):
        for text in ("Run /effort max.\n", "Switch with Shift+Tab.\n", "Arm the Monitor tool.\n",
                     "tools: Read, Bash\n", "Started by /lead-watch.\n"):
            with self.assertRaises(sync.SyncError, msg=text):
                sync.translate_md(text, "skills/lead/x.md")
        # create-skill stays Claude-specific and is allowlisted.
        self.assertEqual(sync.translate_md("tools: Read, Bash\n", "skills/create-skill/SKILL.md"),
                         "tools: Read, Bash\n")

    def test_watcher_mentions_reworded(self):
        out = sync.translate_md("An unclaimed ticket can be picked up by `/lead-watch`.\n", "x.md")
        self.assertEqual(out, "An unclaimed ticket can be picked up by the Claude Code lead watcher.\n")

    def test_translate_sh(self):
        text = '#!/bin/bash\n# Usage: "$CADENCE_ROOT/commands/lead/scripts/x.sh"\necho `Read`\n'
        out = sync.translate_sh(text, "x.sh")
        self.assertEqual(out, '#!/bin/bash\n# Usage: "$CADENCE_ROOT/skills/lead/scripts/x.sh"\necho `Read`\n')

    def test_footer_once(self):
        out = sync.with_footer(sync.translate_md("Body\n\n\n", "a/b.md"), "a/b.md")
        self.assertEqual(out.count("Generated by"), 1)
        self.assertTrue(out.endswith(sync.footer("a/b.md")))


class WriterTests(unittest.TestCase):
    def test_escape_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            w = sync.Writer(Path(tmp) / "out")
            with self.assertRaises(sync.SyncError):
                w.write("../escape.md", "x")
            w.write("ok/file.md", "x")
            with self.assertRaises(sync.SyncError):
                w.write("ok/file.md", "x")

    def test_snapshot_rejects_symlink(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            (base / "a.md").write_text("x", encoding="utf-8")
            os.symlink(base / "a.md", base / "link.md")
            with self.assertRaises(sync.SyncError):
                sync.snapshot(base)


class GenerateTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls._tmp = tempfile.TemporaryDirectory(prefix="test-sync-agy-")
        cls.out = Path(cls._tmp.name) / "a" / "cadence"
        quiet(sync.generate, cls.out)

    @classmethod
    def tearDownClass(cls):
        cls._tmp.cleanup()

    def test_deterministic(self):
        with tempfile.TemporaryDirectory() as tmp:
            other = Path(tmp) / "cadence"
            quiet(sync.generate, other)
            self.assertEqual(sync.snapshot(self.out), sync.snapshot(other))

    def test_footer_once_per_file(self):
        for path in self.out.rglob("*.md"):
            text = path.read_text(encoding="utf-8")
            self.assertEqual(text.count("<!-- Generated by"), 1, path)
            self.assertTrue(text.rstrip("\n").endswith("-->"), path)

    def test_agy_specialist_body(self):
        text = (self.out / "agents" / "agy-specialist.md").read_text(encoding="utf-8")
        self.assertIn("Tool Assignment Rationale (Antigravity)", text)
        self.assertIn("python3 scripts/sync-agy.py", text)
        self.assertNotIn("docs.anthropic.com", text)
        self.assertNotRegex(text, r"(?m)^\s*tools:\s*Read")

    def test_permission_blocks_hash_mismatch_raises(self):
        # Simulate an upstream edit of the canonical file by pinning a different
        # hash; patch.dict restores MD_FILE_OVERRIDES afterwards.
        src = sync.PERMISSION_BLOCKS_SOURCE
        _, text = sync.MD_FILE_OVERRIDES[src]
        with mock.patch.dict(sync.MD_FILE_OVERRIDES, {src: ("0" * 64, text)}):
            with tempfile.TemporaryDirectory() as tmp:
                with self.assertRaises(sync.SyncError) as ctx:
                    quiet(sync.generate, Path(tmp) / "cadence")
        msg = str(ctx.exception)
        self.assertIn(src, msg)
        self.assertIn("port the change", msg)
        self.assertIn("update its pinned hash", msg)

    def test_check_reports_drift(self):
        with tempfile.TemporaryDirectory() as tmp:
            copy = Path(tmp) / "cadence"
            quiet(sync.generate, copy)
            rc, _ = quiet(sync.check, copy)
            self.assertEqual(rc, 0)

            (copy / "rules" / "AGENTS.md").write_text("edited\n", encoding="utf-8")
            (copy / "plugin.json").unlink()
            (copy / "stray.md").write_text("x\n", encoding="utf-8")
            rc, err = quiet(sync.check, copy)
            self.assertEqual(rc, 1)
            self.assertIn("drift:   .agents/plugins/cadence/rules/AGENTS.md", err)
            self.assertIn("missing: .agents/plugins/cadence/plugin.json", err)
            self.assertIn("extra:   .agents/plugins/cadence/stray.md", err)


if __name__ == "__main__":
    unittest.main()
