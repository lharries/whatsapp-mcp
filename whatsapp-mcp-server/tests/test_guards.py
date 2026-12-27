"""Hardening guard tests for whatsapp-mcp-server and repo-level invariants.

Enforces:
1. Locked-chat policy guard: loads main.py and server.py with a FastMCP stub so
   every registered tool (whether via @mcp.tool(), mcp.tool()(fn), or
   mcp.add_tool(fn)) is inventoried against policy.MCP_TOOL_LOCKED_CHAT_POLICY,
   only documented exceptions skip blocking, and every registered read tool
   wrapper is probed at runtime against an isolated synthetic DB containing
   locked chats and @lid aliases.
2. Synthetic JID collision guard: every JID literal, structured Go JID
   (types.JID / types.NewJID), and verifier shell JID across Go tests, Python
   tests, and the verification harness conforms to the reserved synthetic
   namespace and never collides with DEFAULT_PADEL_MATCH_GROUPS.
3. Makefile quoting & dry-run check: every Make variable expansion in Makefile
   recipes is quoted and `make -n` produces valid bash syntax with space-safe
   quoting.
"""

from __future__ import annotations

import contextlib
import datetime as dt
import io
import json
import os
import pathlib
import re
import runpy
import shlex
import sqlite3
import subprocess
import sys
import tempfile
import types
import unittest
import unittest.mock

REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
MCP_DIR = REPO_ROOT / "whatsapp-mcp-server"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import padel  # noqa: E402
import policy  # noqa: E402
import whatsapp  # noqa: E402


class _StubFastMCP:
    """Minimal FastMCP stand-in that captures every registered MCP tool."""

    def __init__(self, name: str) -> None:
        self.name = name
        self.tools: dict[str, object] = {}
        self.run_called = False
        self.tools_at_run: dict[str, object] = {}

    def tool(self, *args, **kwargs):
        if len(args) == 1 and callable(args[0]) and not kwargs:
            fn = args[0]
            self.add_tool(fn)
            return fn

        explicit_name = kwargs.get("name")

        def decorator(fn):
            self.add_tool(fn, name=explicit_name)
            return fn

        return decorator

    def add_tool(self, fn, name: str | None = None) -> None:
        tool_name = name or fn.__name__
        if tool_name in self.tools:
            raise AssertionError(f"Duplicate MCP tool registration: {tool_name!r}")
        self.tools[tool_name] = fn

    def run(self, *args, **kwargs) -> None:
        self.run_called = True
        self.tools_at_run = dict(self.tools)


def _run_entrypoint_as_main(script_path: pathlib.Path, source_override: str | None = None) -> _StubFastMCP:
    """Execute a server entry point under __main__ semantics with a FastMCP stub
    and return the FastMCP instance after mcp.run() is invoked."""
    mcp_pkg = types.ModuleType("mcp")
    mcp_server_pkg = types.ModuleType("mcp.server")
    mcp_fastmcp_mod = types.ModuleType("mcp.server.fastmcp")
    mcp_fastmcp_mod.FastMCP = _StubFastMCP

    saved_modules = {
        k: sys.modules.get(k)
        for k in ("mcp", "mcp.server", "mcp.server.fastmcp", "main", "server")
    }
    sys.modules["mcp"] = mcp_pkg
    sys.modules["mcp.server"] = mcp_server_pkg
    sys.modules["mcp.server.fastmcp"] = mcp_fastmcp_mod
    sys.modules.pop("main", None)
    sys.modules.pop("server", None)

    try:
        if source_override is None:
            ns = runpy.run_path(str(script_path), run_name="__main__")
        else:
            ns = {"__name__": "__main__", "__file__": str(script_path)}
            exec(compile(source_override, str(script_path), "exec"), ns)
        mcp_inst = ns["mcp"]
        assert isinstance(mcp_inst, _StubFastMCP), f"{script_path.name} did not initialize FastMCP"
        assert mcp_inst.run_called, f"{script_path.name} did not call mcp.run() under __main__"
        return mcp_inst
    finally:
        for k, prev in saved_modules.items():
            if prev is None:
                sys.modules.pop(k, None)
            else:
                sys.modules[k] = prev


def _load_registered_mcp_tools() -> tuple[_StubFastMCP, dict[str, object]]:
    """Run both supported entry points (main.py and server.py) under __main__
    semantics and return the union of all tools registered at mcp.run()."""
    main_mcp = _run_entrypoint_as_main(MCP_DIR / "main.py")
    server_mcp = _run_entrypoint_as_main(MCP_DIR / "server.py")
    combined = dict(main_mcp.tools_at_run)
    combined.update(server_mcp.tools_at_run)
    return server_mcp, combined


class TestMCPLockedChatPolicyGuard(unittest.TestCase):
    """Every registered MCP tool must declare and enforce its locked-chat policy."""

    ALLOWED_EXCEPTIONS = {
        "list_messages": "block_with_explicit_chat_exception",
        "send_message": "exception_outbound",
        "send_file": "exception_outbound",
        "send_audio_message": "exception_outbound",
    }

    def _assert_registered_tools_match_policy(self, registered_names: set[str]) -> None:
        self.assertGreater(len(registered_names), 0, "expected at least one registered MCP tool")

        declared = policy.MCP_TOOL_LOCKED_CHAT_POLICY
        missing = sorted(registered_names - set(declared))
        stale = sorted(set(declared) - registered_names)
        self.assertEqual(missing, [], f"MCP tools missing locked-chat policy declaration: {missing}")
        self.assertEqual(stale, [], f"Stale policy entries for removed MCP tools: {stale}")

        for name, entry in declared.items():
            pol = entry.get("policy", "")
            reason = entry.get("reason", "").strip()
            surface = entry.get("surface", "")
            self.assertIn(pol, policy.VALID_LOCKED_CHAT_POLICIES, f"{name}: invalid policy {pol!r}")
            self.assertTrue(reason, f"{name}: policy reason must be non-empty")
            self.assertIn(surface, {"local_db", "bridge_http"}, f"{name}: invalid surface {surface!r}")

            if pol != "block":
                self.assertEqual(
                    self.ALLOWED_EXCEPTIONS.get(name),
                    pol,
                    f"{name}: undocumented exception policy {pol!r}",
                )
            else:
                self.assertNotIn(
                    name,
                    self.ALLOWED_EXCEPTIONS,
                    f"{name}: declared block but listed in ALLOWED_EXCEPTIONS",
                )

    def test_all_mcp_tools_declare_explicit_locked_chat_policy(self) -> None:
        mcp_inst, tools = _load_registered_mcp_tools()
        self._assert_registered_tools_match_policy(set(tools))

        # Negative check 1: registering a tool dynamically via mcp.tool()(fn) must fail the guard.
        def get_recent():
            return []

        mcp_inst.tool()(get_recent)
        with self.assertRaises(AssertionError):
            self._assert_registered_tools_match_policy(set(mcp_inst.tools))

        # Negative check 2: registering a tool inside main.py's __main__ block before mcp.run()
        # must also be captured and fail the guard.
        mutated_main = (MCP_DIR / "main.py").read_text(encoding="utf-8").replace(
            "    mcp.run(",
            "    @mcp.tool()\n    def read_recent_startup(): return []\n    mcp.run(",
        )
        mutated_mcp = _run_entrypoint_as_main(MCP_DIR / "main.py", source_override=mutated_main)
        self.assertIn("read_recent_startup", mutated_mcp.tools_at_run)
        with self.assertRaises(AssertionError):
            self._assert_registered_tools_match_policy(set(mutated_mcp.tools_at_run) | set(tools))

    def test_every_local_db_read_tool_enforces_locked_chat_policy_at_runtime(self) -> None:
        _, tools = _load_registered_mcp_tools()

        now = dt.datetime.now(dt.timezone.utc).replace(microsecond=0)
        ts = lambda mins: (now - dt.timedelta(minutes=mins)).isoformat(sep=" ")
        tomorrow = (now + dt.timedelta(days=1)).strftime("%d/%m/%Y")
        tomorrow_iso = (now + dt.timedelta(days=1)).strftime("%Y-%m-%d")

        unlocked_pn = "15550106101@s.whatsapp.net"
        locked_pn = "15550106102@s.whatsapp.net"
        alias_pn = "15550106103@s.whatsapp.net"
        locked_alias_lid = "910000000613@lid"
        unlocked_group = "120363000000006101@g.us"
        locked_group = "120363000000006102@g.us"
        unlocked_disc_group = "120363000000006201@g.us"
        locked_disc_group = "120363000000006202@g.us"

        def padel_post(venue: str, code: str) -> str:
            return (
                f"*MATCH IN {venue}*\n"
                f"📅 Sunday, {tomorrow} 18:00 90(min)\n"
                f"📊 Level: 2.5 - 3.5\n"
                f"✅ Player One (3.0)\n"
                f"⚪\n"
                f"https://app.playtomic.io/t/{code}"
            )

        with tempfile.TemporaryDirectory(prefix="wa-mcp-policy-") as tmpdir:
            msg_db = os.path.join(tmpdir, "messages.db")
            sess_db = os.path.join(tmpdir, "whatsapp.db")

            conn = sqlite3.connect(msg_db)
            try:
                conn.executescript("""
                    CREATE TABLE chats (
                        jid TEXT PRIMARY KEY,
                        name TEXT,
                        last_message_time TIMESTAMP,
                        locked BOOLEAN DEFAULT 0
                    );
                    CREATE TABLE messages (
                        id TEXT,
                        chat_jid TEXT,
                        sender TEXT,
                        content TEXT,
                        timestamp TIMESTAMP,
                        is_from_me BOOLEAN,
                        media_type TEXT,
                        filename TEXT,
                        url TEXT,
                        media_key BLOB,
                        file_sha256 BLOB,
                        file_enc_sha256 BLOB,
                        file_length INTEGER,
                        PRIMARY KEY (id, chat_jid)
                    );
                    CREATE TABLE padel_config (key TEXT PRIMARY KEY, value TEXT NOT NULL);
                """)
                conn.executemany(
                    "INSERT INTO chats (jid, name, last_message_time, locked) VALUES (?, ?, ?, ?)",
                    [
                        (unlocked_pn, "GuardProbe Unlocked", ts(5), 0),
                        (locked_pn, "GuardProbe Locked", ts(4), 1),
                        (alias_pn, "GuardProbe AliasPN", ts(3), 0),
                        (locked_alias_lid, "GuardProbe LockedLID", ts(3), 1),
                        (unlocked_group, "Unlocked Padel Group", ts(10), 0),
                        (locked_group, "Locked Padel Group", ts(10), 1),
                        (unlocked_disc_group, "Unlocked Discover Group", ts(10), 0),
                        (locked_disc_group, "Locked Discover Group", ts(10), 1),
                    ],
                )
                conn.executemany(
                    """INSERT INTO messages
                       (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
                       VALUES (?, ?, ?, ?, ?, ?, '', '', '', NULL, NULL, NULL, 0)""",
                    [
                        ("m-un-1", unlocked_pn, "15550106101", "SHARED_GUARD_TOK UNLOCKED_OK", ts(5), 0),
                        ("m-lk-1", locked_pn, "15550106102", "SHARED_GUARD_TOK LOCKED_SECRET", ts(4), 0),
                        ("m-al-1", alias_pn, "15550106103", "SHARED_GUARD_TOK ALIAS_LOCKED_SECRET", ts(3), 0),
                        ("m-pg-un", unlocked_group, "15550106101", padel_post("GUARD UNLOCKED VENUE", "guardun1"), ts(10), 0),
                        ("m-pg-lk", locked_group, "15550106102", padel_post("GUARD LOCKED VENUE", "guardlk1"), ts(10), 0),
                        ("m-pd-un", unlocked_disc_group, "15550106101", padel_post("GUARD DISC UNLOCKED", "guarddu1"), ts(10), 0),
                        ("m-pd-lk", locked_disc_group, "15550106102", padel_post("GUARD DISC LOCKED", "guarddl1"), ts(10), 0),
                    ],
                )
                conn.execute(
                    "INSERT INTO padel_config (key, value) VALUES (?, ?)",
                    ("padel_match_groups", json.dumps([unlocked_group, locked_group])),
                )
                conn.commit()
            finally:
                conn.close()

            sconn = sqlite3.connect(sess_db)
            try:
                sconn.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE)")
                sconn.execute(
                    "INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)",
                    ("910000000613", "15550106103"),
                )
                sconn.commit()
            finally:
                sconn.close()

            orig_msg_db = whatsapp.MESSAGES_DB_PATH
            orig_padel_db = padel.MESSAGES_DB_PATH
            orig_env_session = os.environ.get("WHATSAPP_SESSION_DB_PATH")
            whatsapp.MESSAGES_DB_PATH = msg_db
            padel.MESSAGES_DB_PATH = msg_db
            os.environ["WHATSAPP_SESSION_DB_PATH"] = sess_db

            try:
                def probe_search_contacts() -> None:
                    jids = {c.jid for c in tools["search_contacts"]("GuardProbe")}
                    self.assertIn(unlocked_pn, jids)
                    self.assertNotIn(locked_pn, jids)
                    self.assertNotIn(alias_pn, jids)
                    self.assertNotIn(locked_alias_lid, jids)

                def probe_list_messages() -> None:
                    broad = tools["list_messages"](query="SHARED_GUARD_TOK", include_context=False)
                    self.assertIn("UNLOCKED_OK", broad)
                    self.assertNotIn("LOCKED_SECRET", broad)
                    self.assertNotIn("ALIAS_LOCKED_SECRET", broad)
                    explicit = tools["list_messages"](chat_jid=locked_pn, include_context=False)
                    self.assertIn("LOCKED_SECRET", explicit)

                def probe_list_chats() -> None:
                    jids = {c.jid for c in tools["list_chats"](limit=50)}
                    self.assertIn(unlocked_pn, jids)
                    self.assertNotIn(locked_pn, jids)
                    self.assertNotIn(alias_pn, jids)

                def probe_get_chat() -> None:
                    self.assertIsNotNone(tools["get_chat"](unlocked_pn))
                    self.assertIsNone(tools["get_chat"](locked_pn))
                    self.assertIsNone(tools["get_chat"](alias_pn))

                def probe_get_direct_chat_by_contact() -> None:
                    self.assertIsNotNone(tools["get_direct_chat_by_contact"]("15550106101"))
                    self.assertIsNone(tools["get_direct_chat_by_contact"]("15550106102"))
                    self.assertIsNone(tools["get_direct_chat_by_contact"]("15550106103"))

                def probe_get_contact_chats() -> None:
                    self.assertTrue(any(c.jid == unlocked_pn for c in tools["get_contact_chats"](unlocked_pn)))
                    self.assertEqual(tools["get_contact_chats"](locked_pn), [])
                    self.assertEqual(tools["get_contact_chats"](alias_pn), [])

                def probe_get_last_interaction() -> None:
                    self.assertIn("UNLOCKED_OK", tools["get_last_interaction"](unlocked_pn))
                    self.assertIsNone(tools["get_last_interaction"](locked_pn))
                    self.assertIsNone(tools["get_last_interaction"](alias_pn))

                def probe_get_message_context() -> None:
                    self.assertEqual(tools["get_message_context"]("m-un-1").message.id, "m-un-1")
                    with self.assertRaises(ValueError):
                        tools["get_message_context"]("m-lk-1")
                    with self.assertRaises(ValueError):
                        tools["get_message_context"]("m-al-1")

                def probe_get_chats_with_context() -> None:
                    jids = {c["jid"] for c in tools["get_chats_with_context"](limit=50)}
                    self.assertIn(unlocked_pn, jids)
                    self.assertNotIn(locked_pn, jids)
                    self.assertNotIn(alias_pn, jids)

                def probe_find_padel_matches() -> None:
                    venues = {m.get("venue") for m in tools["find_padel_matches"](tomorrow_iso, tomorrow_iso)}
                    self.assertIn("GUARD UNLOCKED VENUE", venues)
                    self.assertNotIn("GUARD LOCKED VENUE", venues)

                def probe_discover_padel_groups() -> None:
                    res = tools["discover_padel_groups"](lookback_days=7)
                    known = {g["jid"] for g in res["known_groups"]}
                    new = {g["jid"] for g in res["new_groups"]}
                    self.assertIn(unlocked_group, known)
                    self.assertNotIn(locked_group, known)
                    self.assertIn(unlocked_disc_group, new)
                    self.assertNotIn(locked_disc_group, new)

                probes = {
                    "search_contacts": probe_search_contacts,
                    "list_messages": probe_list_messages,
                    "list_chats": probe_list_chats,
                    "get_chat": probe_get_chat,
                    "get_direct_chat_by_contact": probe_get_direct_chat_by_contact,
                    "get_contact_chats": probe_get_contact_chats,
                    "get_last_interaction": probe_get_last_interaction,
                    "get_message_context": probe_get_message_context,
                    "get_chats_with_context": probe_get_chats_with_context,
                    "find_padel_matches": probe_find_padel_matches,
                    "discover_padel_groups": probe_discover_padel_groups,
                }

                expected_local_tools = {
                    name
                    for name, meta in policy.MCP_TOOL_LOCKED_CHAT_POLICY.items()
                    if meta["surface"] == "local_db"
                }
                self.assertEqual(
                    set(probes),
                    expected_local_tools,
                    "Every local_db MCP read tool must have a runtime locked-chat probe",
                )

                stdout_buf = io.StringIO()
                with contextlib.redirect_stdout(stdout_buf):
                    for name, probe in probes.items():
                        with self.subTest(tool=name):
                            probe()
                self.assertNotIn(
                    "Database error",
                    stdout_buf.getvalue(),
                    f"MCP tool swallowed sqlite3.Error: {stdout_buf.getvalue()!r}",
                )
            finally:
                whatsapp.MESSAGES_DB_PATH = orig_msg_db
                padel.MESSAGES_DB_PATH = orig_padel_db
                if orig_env_session is None:
                    os.environ.pop("WHATSAPP_SESSION_DB_PATH", None)
                else:
                    os.environ["WHATSAPP_SESSION_DB_PATH"] = orig_env_session

    def test_download_media_delegates_to_locked_guarded_bridge_endpoint(self) -> None:
        _, tools = _load_registered_mcp_tools()
        fake_resp = unittest.mock.MagicMock()
        fake_resp.status_code = 403
        fake_resp.json.return_value = {"success": False, "message": "chat is locked"}
        stdout_buf = io.StringIO()

        def _forbid_open(*args, **kwargs):
            raise AssertionError(f"download_media test must not open operator files: {args!r}")

        with (
            unittest.mock.patch.object(whatsapp, "_verify_bridge_account_guard", return_value=(True, "")),
            unittest.mock.patch.object(
                whatsapp, "_bridge_headers", return_value={"X-Bridge-Token": "synthetic-guard-token"}
            ),
            unittest.mock.patch("builtins.open", side_effect=_forbid_open),
            unittest.mock.patch.object(whatsapp.requests, "post", return_value=fake_resp) as mock_post,
            contextlib.redirect_stdout(stdout_buf),
        ):
            res = tools["download_media"]("m-locked", "15550106102@s.whatsapp.net")
        self.assertEqual(res, {"success": False, "message": "Failed to download media"})
        self.assertEqual(mock_post.call_count, 1)
        called_url = mock_post.call_args.args[0]
        self.assertTrue(called_url.endswith("/download"), f"unexpected URL: {called_url}")


class TestSyntheticJIDCollisionGuard(unittest.TestCase):
    """Test and verifier synthetic fixture JIDs must never collide with real or default JIDs."""

    JID_LITERAL_RE = re.compile(r"(?:\*\*\*)?[0-9A-Za-z._:-]+@(?:s\.whatsapp\.net|lid|g\.us)")
    GO_STRUCT_JID_RE = re.compile(
        r'types\.JID\s*\{\s*User\s*:\s*"([^"]+)"\s*,\s*Server\s*:\s*(?:"([^"]+)"|(types\.(?:DefaultUserServer|GroupServer|HiddenUserServer)))'
    )
    GO_NEW_JID_RE = re.compile(
        r'types\.NewJID\(\s*"([^"]+)"\s*,\s*(?:"([^"]+)"|(types\.(?:DefaultUserServer|GroupServer|HiddenUserServer)))\s*\)'
    )
    GO_STR_ASSIGN_RE = re.compile(r'\b([A-Za-z_]\w*)\s*(?::=|=)\s*"([^"]+)"')
    GO_STR_CONCAT_JID_RE = re.compile(
        r'\b([A-Za-z_]\w*)\s*\+\s*"([^"]*@(?:s\.whatsapp\.net|lid|g\.us))"'
    )
    SHELL_EXPECTED_PHONE_RE = re.compile(r'SYNTHETIC_EXPECTED_PHONE="(\d+)"')
    VALID_SYNTHETIC_PN = re.compile(r"^155501\d{5}(?::(?:\d+|notanumber))?@s\.whatsapp\.net$")
    VALID_SYNTHETIC_GROUP = re.compile(r"^12036300000000\d{4}@g\.us$")
    VALID_SYNTHETIC_LID = re.compile(
        r"^(?:other|777000\d{6}|888000\d{6}|9\d{2}000\d{6}|9\d0000000\d{3}|99990000000\d{3}|1+|2+|9+)@lid$"
    )
    DEVICE_FRAGMENT_RE = re.compile(r"^:\d+@s\.whatsapp\.net$")
    GO_SERVER_CONSTS = {
        "types.DefaultUserServer": "s.whatsapp.net",
        "types.GroupServer": "g.us",
        "types.HiddenUserServer": "lid",
    }

    def _extract_jids_from_text(self, path: pathlib.Path, text: str) -> list[str]:
        jids = list(self.JID_LITERAL_RE.findall(text))
        if path.suffix == ".go":
            for pattern in (self.GO_STRUCT_JID_RE, self.GO_NEW_JID_RE):
                for user, raw_srv, const_srv in pattern.findall(text):
                    srv = raw_srv or self.GO_SERVER_CONSTS.get(const_srv, "")
                    if srv in ("s.whatsapp.net", "g.us", "lid"):
                        jids.append(f"{user}@{srv}")
            bindings = dict(self.GO_STR_ASSIGN_RE.findall(text))
            for var_name, suffix in self.GO_STR_CONCAT_JID_RE.findall(text):
                if var_name in bindings:
                    jids.append(bindings[var_name] + suffix)
        if path.name == "verify":
            for phone in self.SHELL_EXPECTED_PHONE_RE.findall(text):
                jids.append(f"{phone}@s.whatsapp.net")
        return jids

    def _scan_fixture_jids(self, default_groups: set[str]) -> tuple[int, list[str]]:
        default_group_users = {g.split("@", 1)[0] for g in default_groups}
        target_files = sorted(
            list((REPO_ROOT / "whatsapp-bridge").glob("*_test.go"))
            + list((MCP_DIR / "tests").glob("*.py"))
            + list((REPO_ROOT / ".cursor" / "skills" / "verify-whatsapp-bridge" / "scripts").glob("*"))
        )
        self.assertGreater(len(target_files), 0)

        checked = 0
        violations: list[str] = []
        for path in target_files:
            if not path.is_file():
                continue
            rel = path.relative_to(REPO_ROOT)
            text = path.read_text(encoding="utf-8")
            for jid in self._extract_jids_from_text(path, text):
                if jid.startswith("***") or self.DEVICE_FRAGMENT_RE.match(jid):
                    continue
                checked += 1
                user = jid.split("@", 1)[0].split(":", 1)[0]
                if jid in default_groups or user in default_group_users:
                    violations.append(f"{rel}: {jid!r} collides with DEFAULT_PADEL_MATCH_GROUPS")
                if jid.endswith("@s.whatsapp.net"):
                    if not self.VALID_SYNTHETIC_PN.match(jid):
                        violations.append(
                            f"{rel}: non-synthetic PN JID {jid!r} (must match 155501<5 digits> on s.whatsapp.net)"
                        )
                elif jid.endswith("@g.us"):
                    if not self.VALID_SYNTHETIC_GROUP.match(jid):
                        violations.append(
                            f"{rel}: non-synthetic group JID {jid!r} (must match 12036300000000<4 digits> on g.us)"
                        )
                elif jid.endswith("@lid"):
                    if not self.VALID_SYNTHETIC_LID.match(jid):
                        violations.append(
                            f"{rel}: non-synthetic LID JID {jid!r} (must use reserved synthetic LID pattern)"
                        )
        return checked, violations

    def test_fixture_jids_use_reserved_synthetic_namespace_and_never_collide(self) -> None:
        default_groups = set(padel.DEFAULT_PADEL_MATCH_GROUPS)
        self.assertGreater(len(default_groups), 0)

        checked, violations = self._scan_fixture_jids(default_groups)
        self.assertGreater(checked, 0, "expected to validate at least one fixture JID")
        self.assertEqual(violations, [], "Synthetic JID guard violations:\n" + "\n".join(violations))

        # Negative check 1: colliding a default group with structured Go fixture
        # types.JID{User: "120363000000000001", Server: "g.us"} in bridge_fixes_test.go must fail.
        colliding = set(default_groups) | {"120363000000000001@g.us"}
        _, neg_violations = self._scan_fixture_jids(colliding)
        self.assertTrue(
            any("120363000000000001@g.us" in v and "bridge_fixes_test.go" in v for v in neg_violations),
            f"expected structured Go JID collision to be caught, got: {neg_violations!r}",
        )

        # Negative check 2: changing otherPhone in status_test.go (used via
        # otherPhone + ":5@s.whatsapp.net") to a non-synthetic value must fail.
        status_test = REPO_ROOT / "whatsapp-bridge" / "status_test.go"
        orig_read_text = pathlib.Path.read_text
        bad_phone = "0" * 11

        def _mutated_read_text(p: pathlib.Path, *args, **kwargs):
            content = orig_read_text(p, *args, **kwargs)
            if p == status_test:
                return content.replace("15550100202", bad_phone)
            return content

        with unittest.mock.patch.object(pathlib.Path, "read_text", _mutated_read_text):
            _, concat_violations = self._scan_fixture_jids(default_groups)
        self.assertTrue(
            any(bad_phone in v and "@s.whatsapp.net" in v and "status_test.go" in v for v in concat_violations),
            f"expected concatenated Go JID in status_test.go to be caught, got: {concat_violations!r}",
        )


class TestMakefileQuotingAndDryRun(unittest.TestCase):
    """Makefile recipes must quote Make variable expansions and dry-run cleanly."""

    MAKE_VAR_RE = re.compile(r"\$\([^)]+\)|\$\{[^}]+\}")

    def test_makefile_recipe_variables_are_quoted(self) -> None:
        makefile = REPO_ROOT / "Makefile"
        lines = makefile.read_text(encoding="utf-8").splitlines()
        unquoted: list[str] = []
        for lineno, line in enumerate(lines, start=1):
            if not line.startswith("\t"):
                continue
            for match in self.MAKE_VAR_RE.finditer(line):
                start, end = match.span()
                before = line[:start]
                after = line[end:]
                in_double = (before.count('"') % 2 == 1) and (after.count('"') >= 1)
                in_single = (before.count("'") % 2 == 1) and (after.count("'") >= 1)
                if not (in_double or in_single):
                    unquoted.append(f"Makefile:{lineno}: unquoted {match.group(0)} in {line.strip()!r}")
        self.assertEqual(unquoted, [], "\n".join(unquoted))

    def test_makefile_dry_run_syntax_and_space_quoting(self) -> None:
        makefile = REPO_ROOT / "Makefile"
        phony_targets: list[str] = []
        for line in makefile.read_text(encoding="utf-8").splitlines():
            if line.startswith(".PHONY:"):
                phony_targets.extend(line.split(":", 1)[1].split())
        self.assertGreater(len(phony_targets), 0, "expected .PHONY targets in Makefile")

        space_out = "/tmp/dir with spaces/whatsapp-client"
        for target in phony_targets:
            cmd = ["make", "-n", target]
            if target == "build":
                cmd.append(f"OUT={space_out}")
            res = subprocess.run(cmd, cwd=str(REPO_ROOT), capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, f"make -n {target} failed: {res.stderr}")
            recipe = res.stdout.strip()
            self.assertTrue(recipe, f"make -n {target} produced empty recipe")

            bash_check = subprocess.run(
                ["bash", "-n"], input=recipe, capture_output=True, text=True
            )
            self.assertEqual(
                bash_check.returncode,
                0,
                f"bash -n failed on Makefile target {target}: {bash_check.stderr}\n{recipe}",
            )
            if target == "build":
                tokens = shlex.split(recipe)
                self.assertIn(
                    space_out,
                    tokens,
                    f"OUT with spaces was not preserved as a single quoted argument: {recipe!r}",
                )


if __name__ == "__main__":
    unittest.main()
