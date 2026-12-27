#!/usr/bin/env python3
"""End-to-end verification suite for whatsapp-bridge and whatsapp-mcp-server.

Drives the real running whatsapp-bridge binary on an ephemeral loopback port,
exercises SQLite WAL concurrency, verifies token auth, storage, vCard backfill,
cached media download, and locked-chat exclusion, and writes native unittest
and Go JSON/text reports. Fails closed on any failure, error, skip, xfail,
xpass, or missing required test.
"""

from __future__ import annotations

import contextlib
import datetime as dt
import io
import json
import os
import pathlib
import sqlite3
import sys
import time
import unittest
import unittest.mock
import urllib.error
import urllib.request


REQUIRED_E2E_TESTS = frozenset({
    "test_01_status_endpoint_and_commit",
    "test_02_token_auth_boundary",
    "test_03_sqlite_wal_pragmas_and_concurrency",
    "test_04_storage_and_read_paths_bridge_and_mcp",
    "test_05_locked_chat_exclusion",
})

REQUIRED_GO_TESTS = frozenset({
    "TestNewMessageStoreEnablesWALAndBusyTimeout",
    "TestConcurrentReadTransactionDoesNotBlockWrites",
    "TestRetrySQLiteBusy",
    "TestRetrySQLiteBusy/retries_transient_lock_errors_and_succeeds_once_cleared",
    "TestRetrySQLiteBusy/returns_last_error_when_retries_exhausted",
    "TestRetrySQLiteBusy/fails_immediately_on_non-lock_errors",
    "TestStoreMessageRetriesRealSQLiteBusy",
    "TestHandleMessageAndHistorySyncStoreContacts",
    "TestStoreMessageVCardUpgradeAndProtection",
    "TestBackfillVCardRefusesLockedChat",
    "TestBackfillVCardAuthAndValidation",
    "TestStartRESTServerEphemeralLoopback",
    "TestOfflineNilClientGuardsDoNotPanic",
    "TestMigrateLidJIDAtomicAndLockPreserving",
    "TestSendHandlerRecordsMessageAndDeduplicatesEcho",
    "TestSQLiteBusyRetryOnRemainingWrites",
    "TestSQLiteBusyRetryOnRemainingWrites/UpdateChatName",
    "TestSQLiteBusyRetryOnRemainingWrites/SetChatLocked",
    "TestSQLiteBusyRetryOnRemainingWrites/StoreMediaInfo",
    "TestSQLiteBusyRetryOnRemainingWrites/MigrateLidJID",
    "TestOpenWhatsAppSessionStoreEnablesWALAndBusyTimeout",
})


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise RuntimeError(f"Refusing redirect from {req.full_url} to {newurl} (HTTP {code})")


_NO_PROXY_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirectHandler())


def _http_request(method: str, url: str, body=None, headers=None, timeout: float = 10.0):
    if not url.startswith("http://127.0.0.1:"):
        raise RuntimeError(f"Refusing non-loopback request URL: {url}")
    data = json.dumps(body).encode("utf-8") if body is not None else None
    hdrs = {"Content-Type": "application/json"} if data is not None else {}
    if headers:
        hdrs.update(headers)
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with _NO_PROXY_OPENER.open(req, timeout=timeout) as resp:
            return resp.status, dict(resp.headers), resp.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as exc:
        return exc.code, dict(exc.headers), exc.read().decode("utf-8", errors="replace")


def _wait_and_verify_bridge(base_url: str, expected_commit: str, timeout_s: float = 10.0) -> dict:
    """Poll /api/status and fail fast if the running bridge is not our isolated offline instance."""
    deadline = time.monotonic() + timeout_s
    last_err = ""
    while time.monotonic() < deadline:
        try:
            code, hdrs, raw = _http_request("GET", f"{base_url}/api/status", timeout=2.0)
            if code == 200:
                ct = {k.lower(): v for k, v in hdrs.items()}.get("content-type", "")
                if "application/json" not in ct:
                    raise RuntimeError(f"Wrong bridge /api/status Content-Type: {ct!r}")
                body = json.loads(raw)
                if (
                    body.get("commit") != expected_commit
                    or body.get("ok") is not False
                    or body.get("connected") is not False
                    or body.get("logged_in") is not False
                    or body.get("jid") != ""
                ):
                    raise RuntimeError(
                        f"Wrong bridge identity at {base_url}/api/status: expected offline commit={expected_commit!r}, got {body!r}"
                    )
                return body
            last_err = f"HTTP {code}: {raw}"
        except OSError as exc:
            last_err = str(exc)
        time.sleep(0.05)
    raise RuntimeError(f"bridge /api/status did not become ready within {timeout_s}s: {last_err}")


def _assert_isolation() -> dict[str, str]:
    scratch = os.path.realpath(os.environ["VERIFY_SCRATCH_DIR"])
    paths = {
        "HOME": os.path.realpath(os.environ["HOME"]),
        "WHATSAPP_STORE_DIR": os.path.realpath(os.environ["WHATSAPP_STORE_DIR"]),
        "WHATSAPP_MESSAGES_DB_PATH": os.path.realpath(os.environ["WHATSAPP_MESSAGES_DB_PATH"]),
        "WHATSAPP_BRIDGE_ENV": os.path.realpath(os.environ["WHATSAPP_BRIDGE_ENV"]),
    }
    for name, path in paths.items():
        if not (path == scratch or path.startswith(scratch + os.sep)):
            raise RuntimeError(f"Isolation violation: {name}={path} is outside scratch {scratch}")
        if "binny-whatsapp" in path:
            raise RuntimeError(f"Isolation violation: {name} references live binny-whatsapp path")
    base_url = os.environ["VERIFY_BASE_URL"]
    if not base_url.startswith("http://127.0.0.1:"):
        raise RuntimeError(f"Isolation violation: base_url must be loopback, got {base_url}")
    port = int(base_url.rsplit(":", 1)[1])
    if port in (8080, 8081) or port <= 0:
        raise RuntimeError(f"Isolation violation: port must be ephemeral (not 8080/8081), got {port}")
    return {
        "scratch": scratch,
        "evidence": os.path.realpath(os.environ["VERIFY_EVIDENCE_DIR"]),
        "repo_root": os.path.realpath(os.environ["VERIFY_REPO_ROOT"]),
        "store_dir": paths["WHATSAPP_STORE_DIR"],
        "db_path": paths["WHATSAPP_MESSAGES_DB_PATH"],
        "base_url": base_url,
        "token": os.environ["BRIDGE_TOKEN"],
        "file_token": os.environ["VERIFY_FILE_TOKEN"],
        "expected_commit": os.environ["VERIFY_EXPECTED_COMMIT"],
    }


def _seed_synthetic_data(db_path: str, store_dir: str) -> dict[str, str]:
    now = dt.datetime.now(dt.timezone.utc).replace(microsecond=0)
    ts = lambda mins: (now - dt.timedelta(minutes=mins)).isoformat(sep=" ")

    seed = {
        "alice_jid": "15550100101@s.whatsapp.net",
        "bob_jid": "15550100202@s.whatsapp.net",
        "unlocked_vault_jid": "15550100303@s.whatsapp.net",
        "group_jid": "120363000000009999@g.us",
        "locked_jid": "15550100999@s.whatsapp.net",
        "shared_vault_token": "VAULT_FILTER_TOKEN_7741",
        "unlocked_sentinel": "UNLOCKED_CONTROL_7741",
        "locked_sentinel": "LOCKED_SECRET_SENTINEL_7741",
        "vcard_content": "[Contact] Alice Example | Tel: +1 555-010-0101 | Email: alice@example.com",
    }

    def msg(mid, jid, sender, content, mins, from_me=0, mtype="", fname=""):
        return (mid, jid, sender, content, ts(mins), from_me, mtype, fname, "", None, None, None, 0)

    conn = sqlite3.connect(db_path, timeout=15.0)
    try:
        conn.execute("PRAGMA foreign_keys=ON")
        conn.execute("PRAGMA busy_timeout=15000")
        conn.executemany(
            "INSERT OR REPLACE INTO chats (jid, name, last_message_time, locked) VALUES (?, ?, ?, ?)",
            [
                (seed["alice_jid"], "Alice Synthetic", ts(5), 0),
                (seed["bob_jid"], "Bob Synthetic", ts(20), 0),
                (seed["unlocked_vault_jid"], "Unlocked Vault Control", ts(20), 0),
                (seed["group_jid"], "Synthetic Padel Group", ts(10), 0),
                (seed["locked_jid"], "Locked Vault Contact", ts(5), 1),
            ],
        )
        conn.executemany(
            """INSERT OR REPLACE INTO messages
               (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
            [
                # Distinct timestamps on alice_jid so top-3 context messages are deterministic.
                msg("msg-a1", seed["alice_jid"], "15550100101", "Earlier ping from Alice", 30),
                msg("msg-a2", seed["alice_jid"], "self-user", "Reply from me to Alice", 20, from_me=1),
                msg("msg-a-vault-ctrl", seed["alice_jid"], "15550100101", f"Public control {seed['shared_vault_token']} {seed['unlocked_sentinel']}", 12),
                msg("msg-vcard", seed["alice_jid"], "15550100101", seed["vcard_content"], 9, mtype="vcard"),
                msg("msg-media", seed["alice_jid"], "15550100101", "Cached file caption", 8, mtype="document", fname="cached_note.txt"),
                msg("msg-a3", seed["alice_jid"], "15550100101", "Follow up question from Alice", 5),
                msg("msg-b1", seed["bob_jid"], "15550100202", "Hello from Bob", 20),
                # Shared latest timestamp (10m ago) on group_jid exposes the pre-existing main join bug.
                msg("msg-g1", seed["group_jid"], "self-user", "Count me in for padel", 20, from_me=1),
                msg("msg-g2", seed["group_jid"], "15550100202", "Court booked at 7pm", 10),
                msg("msg-g-locksender", seed["group_jid"], seed["locked_jid"], "Group update from locked contact", 10),
                msg("msg-lock1", seed["locked_jid"], "15550100999", f"Private note {seed['shared_vault_token']} {seed['locked_sentinel']}", 5),
            ],
        )
        conn.commit()
    finally:
        conn.close()

    cached_file = pathlib.Path(store_dir) / seed["alice_jid"] / "cached_note.txt"
    cached_file.parent.mkdir(parents=True, exist_ok=True)
    cached_file.write_text("synthetic cached attachment payload\n", encoding="utf-8")
    seed["cached_file"] = str(cached_file.resolve())
    return seed


class BridgeVerificationTests(unittest.TestCase):
    env: dict[str, str] = {}
    wa = None
    known_defects: list[str] = []

    @classmethod
    def setUpClass(cls) -> None:
        # Validate bridge identity strictly before seeding DB or sending any POST.
        cls.known_defects = []
        cls.status_body = _wait_and_verify_bridge(cls.env["base_url"], cls.env["expected_commit"])
        cls.seed = _seed_synthetic_data(cls.env["db_path"], cls.env["store_dir"])

    def _assert_stored_vcard(self) -> None:
        code, _, raw = _http_request(
            "POST",
            f"{self.env['base_url']}/api/backfill-vcard",
            body={"targets": [{"chat_jid": self.seed["alice_jid"], "message_id": "msg-vcard"}]},
            headers={"X-Bridge-Token": self.env["token"]},
        )
        self.assertEqual(code, 200, raw)
        body = json.loads(raw)
        self.assertTrue(body.get("ok"), raw)
        self.assertEqual(len(body["results"]), 1, raw)
        item = body["results"][0]
        self.assertEqual(item["status"], "already_stored")
        self.assertTrue(item["stored"])
        self.assertEqual(item["media_type"], "vcard")
        self.assertEqual(item["method"], "existing")
        self.assertIn("[Contact] Alice Example", item["content"])

    def _assert_cached_download(self) -> None:
        code, _, raw = _http_request(
            "POST",
            f"{self.env['base_url']}/api/download",
            body={"message_id": "msg-media", "chat_jid": self.seed["alice_jid"]},
            headers={"X-Bridge-Token": self.env["token"]},
        )
        self.assertEqual(code, 200, raw)
        body = json.loads(raw)
        self.assertTrue(body["success"], raw)
        self.assertEqual(body["filename"], "cached_note.txt")
        self.assertEqual(os.path.realpath(body["path"]), self.seed["cached_file"])

    def test_01_status_endpoint_and_commit(self) -> None:
        body = self.status_body
        self.assertTrue({"ok", "connected", "logged_in", "jid", "commit"}.issubset(body))
        self.assertEqual(body["commit"], self.env["expected_commit"])
        self.assertIs(body["ok"], False)
        self.assertIs(body["connected"], False)
        self.assertIs(body["logged_in"], False)
        self.assertEqual(body["jid"], "")
        pathlib.Path(self.env["evidence"], "status.json").write_text(json.dumps(body, indent=2, sort_keys=True) + "\n", encoding="utf-8")

    def test_02_token_auth_boundary(self) -> None:
        protected = [
            ("/api/send", {"recipient": self.seed["alice_jid"], "message": "x"}),
            ("/api/download", {"message_id": "msg-media", "chat_jid": self.seed["alice_jid"]}),
            ("/api/refetch-caption", {"messages": [{"chat_jid": self.seed["alice_jid"], "message_id": "msg-a1"}]}),
            ("/api/backfill-vcard", {"targets": [{"chat_jid": self.seed["alice_jid"], "message_id": "msg-vcard"}]}),
        ]
        for path, payload in protected:
            for bad_headers in ({}, {"X-Bridge-Token": "wrong-token"}, {"X-Other": self.env["token"]}):
                code, _, raw = _http_request("POST", f"{self.env['base_url']}{path}", body=payload, headers=bad_headers)
                self.assertEqual(code, 401, f"{path} with {bad_headers}: {raw}")
                self.assertEqual(json.loads(raw), {"success": False, "message": "unauthorized"})

        for header_name in ("X-Bridge-Token", "X-Inbox-Live-Token"):
            code, _, raw = _http_request(
                "POST", f"{self.env['base_url']}/api/send", body={}, headers={header_name: self.env["token"]}
            )
            self.assertEqual(code, 400, f"{header_name} should pass auth to validation, got {code}: {raw}")

        # Verify distinct env vs file token precedence in whatsapp._bridge_headers().
        self.assertNotEqual(self.env["token"], self.env["file_token"])
        self.assertEqual(self.wa._bridge_headers(), {"X-Bridge-Token": self.env["token"]})
        saved = os.environ.pop("BRIDGE_TOKEN", None)
        try:
            self.assertEqual(self.wa._bridge_headers(), {"X-Bridge-Token": self.env["file_token"]})
        finally:
            if saved is not None:
                os.environ["BRIDGE_TOKEN"] = saved

    def test_03_sqlite_wal_pragmas_and_concurrency(self) -> None:
        self.assertFalse(
            (pathlib.Path(self.env["store_dir"]) / "whatsapp.db").exists(),
            "offline mode must never create whatsapp.db",
        )
        conn = sqlite3.connect(self.env["db_path"], timeout=15.0)
        try:
            journal_mode = conn.execute("PRAGMA journal_mode").fetchone()[0]
            cols = [row[1] for row in conn.execute("PRAGMA table_info(chats)").fetchall()]
            tables = sorted(row[0] for row in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall())
        finally:
            conn.close()

        self.assertEqual(journal_mode.lower(), "wal")
        self.assertIn("locked", cols)
        self.assertIn("chats", tables)
        self.assertIn("messages", tables)
        pathlib.Path(self.env["evidence"], "db-pragmas.txt").write_text(
            f"db_path={self.env['db_path']}\njournal_mode={journal_mode}\ntables={','.join(tables)}\nchats_cols={','.join(cols)}\n",
            encoding="utf-8",
        )

        # Verify Python MCP reads open messages.db read-only with busy_timeout=15000.
        ro_conn = self.wa._connect_readonly()
        try:
            self.assertEqual(ro_conn.execute("PRAGMA busy_timeout").fetchone()[0], 15000)
            self.assertEqual(ro_conn.execute("PRAGMA query_only").fetchone()[0], 1)
            with self.assertRaises(sqlite3.OperationalError):
                ro_conn.execute("DELETE FROM chats WHERE 1=0")
        finally:
            ro_conn.close()
        missing_db = os.path.join(self.env["scratch"], "must-not-be-created.db")
        with self.assertRaises(sqlite3.OperationalError):
            self.wa._connect_readonly(missing_db)
        self.assertFalse(os.path.exists(missing_db), "read-only MCP connect must not create missing DB")

        # Verify padel read-only tools succeed on a DB without a padel_config table.
        import padel as padel_mod
        padel_matches = padel_mod.find_padel_matches("2026-12-26", "2026-12-27")
        self.assertIsInstance(padel_matches, list)
        self.assertFalse(any(isinstance(m, dict) and "error" in m for m in padel_matches), padel_matches)
        padel_groups = padel_mod.discover_padel_groups()
        self.assertIsInstance(padel_groups, dict)
        self.assertNotIn("error", padel_groups, padel_groups)
        self.assertIn("known_groups", padel_groups)
        self.assertIn("new_groups", padel_groups)

        # Deterministic WAL overlap: hold a real SQLite write transaction open while
        # Python MCP reads and bridge HTTP reads (/api/backfill-vcard, /api/download) complete.
        now_str = dt.datetime.now(dt.timezone.utc).replace(microsecond=0).isoformat(sep=" ")
        writer = sqlite3.connect(self.env["db_path"], timeout=15.0, isolation_level=None)
        try:
            writer.execute("PRAGMA busy_timeout=15000")
            writer.execute("BEGIN IMMEDIATE")
            writer.execute(
                "INSERT OR REPLACE INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, 0)",
                ("wal-held-1", self.seed["bob_jid"], "15550100202", "wal-held-content", now_str),
            )
            # Concurrent reads while write lock is held open.
            wal_stdout = io.StringIO()
            with contextlib.redirect_stdout(wal_stdout):
                chats_during_write = self.wa.list_chats(limit=20)
                bob_msgs_during_write = self.wa.list_messages(chat_jid=self.seed["bob_jid"], include_context=False)
                uncommitted_query = self.wa.list_messages(query="wal-held-content", include_context=False)
            self.assertNotIn("Database error:", wal_stdout.getvalue(), f"MCP swallowed sqlite3.Error: {wal_stdout.getvalue()!r}")
            self.assertGreaterEqual(len(chats_during_write), 3)
            self.assertIn("Hello from Bob", bob_msgs_during_write)
            self.assertNotIn("wal-held-content", bob_msgs_during_write)
            self.assertNotIn("wal-held-content", uncommitted_query)
            self._assert_stored_vcard()
            self._assert_cached_download()
            writer.execute("COMMIT")
        except Exception:
            if writer.in_transaction:
                writer.execute("ROLLBACK")
            raise
        finally:
            writer.close()

        # Independently verify the committed row from a fresh connection and MCP read.
        reader = sqlite3.connect(self.env["db_path"], timeout=15.0)
        try:
            row = reader.execute(
                "SELECT content FROM messages WHERE id = ? AND chat_jid = ?",
                ("wal-held-1", self.seed["bob_jid"]),
            ).fetchone()
        finally:
            reader.close()
        self.assertEqual(row, ("wal-held-content",))
        self.assertIn("wal-held-content", self.wa.list_messages(query="wal-held-content", include_context=False))

    def test_04_storage_and_read_paths_bridge_and_mcp(self) -> None:
        self._assert_stored_vcard()
        self._assert_cached_download()

        # Exercise whatsapp.py's real HTTP client (WHATSAPP_API_BASE_URL + _bridge_headers)
        # while containing requests strictly to the verified test bridge instance (no redirects).
        expected_prefix = f"{self.env['base_url']}/"
        orig_send = self.wa.requests.Session.send

        def _guarded_send(session, request, **kwargs):
            if not request.url.startswith(expected_prefix):
                raise RuntimeError(f"Refusing off-instance download request: {request.url}")
            if kwargs.get("allow_redirects", True):
                raise RuntimeError(f"Refusing download request with redirects enabled: {request.url}")
            resp = orig_send(session, request, **kwargs)
            if resp.is_redirect or resp.is_permanent_redirect:
                raise RuntimeError(f"Refusing redirect from {request.url} (HTTP {resp.status_code})")
            return resp

        dl_buf = io.StringIO()
        with (
            unittest.mock.patch.object(self.wa.requests.Session, "send", _guarded_send),
            contextlib.redirect_stdout(dl_buf),
        ):
            dl_path = self.wa.download_media("msg-media", self.seed["alice_jid"])
        self.assertIsNotNone(dl_path, dl_buf.getvalue())
        self.assertEqual(os.path.realpath(dl_path), self.seed["cached_file"])

        chat_jids = {c.jid for c in self.wa.list_chats(limit=20)}
        self.assertIn(self.seed["alice_jid"], chat_jids)
        self.assertIn(self.seed["group_jid"], chat_jids)

        alice_chat = self.wa.get_chat(self.seed["alice_jid"])
        self.assertIsNotNone(alice_chat)
        self.assertEqual(alice_chat.name, "Alice Synthetic")

        self.assertIn("alice@example.com", self.wa.list_messages(query="[Contact] Alice Example", include_context=False))

        ctx = self.wa.get_message_context("msg-a2", before=1, after=1)
        self.assertEqual(ctx.message.id, "msg-a2")
        self.assertEqual(len(ctx.before), 1)
        self.assertGreaterEqual(len(ctx.after), 1)

        self.assertIn("Follow up question from Alice", self.wa.get_last_interaction(self.seed["alice_jid"]))

        contact_jids = {c.jid for c in self.wa.search_contacts("Synthetic")}
        self.assertIn(self.seed["alice_jid"], contact_jids)
        self.assertNotIn(self.seed["group_jid"], contact_jids)

        direct = self.wa.get_direct_chat_by_contact("15550100101")
        self.assertIsNotNone(direct)
        self.assertEqual(direct.jid, self.seed["alice_jid"])
        self.assertTrue(any(c.jid == self.seed["alice_jid"] for c in self.wa.get_contact_chats(self.seed["alice_jid"])))

        # get_chats_with_context: strict ID/uniqueness/limit check for unique latest timestamp (alice_jid).
        ctx_chats = {c["jid"]: c for c in self.wa.get_chats_with_context(only_incoming=True, context_messages=3)}
        self.assertIn(self.seed["alice_jid"], ctx_chats)
        alice_ids = [m["id"] for m in ctx_chats[self.seed["alice_jid"]]["messages"]]
        self.assertEqual(alice_ids, ["msg-vcard", "msg-media", "msg-a3"])
        self.assertEqual(len(alice_ids), len(set(alice_ids)))

        # Tied last_message_time on group_jid must return unique <=3 messages including msg-g1.
        self.assertIn(self.seed["group_jid"], ctx_chats)
        group_ids = [m["id"] for m in ctx_chats[self.seed["group_jid"]]["messages"]]
        self.assertLessEqual(len(group_ids), 3, f"expected <=3 messages, got {group_ids}")
        self.assertEqual(len(group_ids), len(set(group_ids)), f"duplicate message IDs: {group_ids}")
        self.assertEqual(group_ids, ["msg-g1", "msg-g-locksender", "msg-g2"])

    def test_05_locked_chat_exclusion(self) -> None:
        locked_jid = self.seed["locked_jid"]
        sentinel = self.seed["locked_sentinel"]

        code, _, raw = _http_request(
            "POST",
            f"{self.env['base_url']}/api/backfill-vcard",
            body={"targets": [{"chat_jid": locked_jid, "message_id": "msg-lock1"}]},
            headers={"X-Bridge-Token": self.env["token"]},
        )
        self.assertEqual(code, 200, raw)
        body = json.loads(raw)
        self.assertEqual(len(body["results"]), 1, raw)
        item = body["results"][0]
        self.assertEqual(item["status"], "refused_locked")
        self.assertFalse(item["stored"])
        self.assertEqual(item["error"], "chat is locked")

        # Capture stdout so swallowed sqlite3.Error ("Database error: ...") cannot pass as exclusion.
        stdout_buf = io.StringIO()
        with contextlib.redirect_stdout(stdout_buf):
            listed_jids = {c.jid for c in self.wa.list_chats(limit=50)}
            broad_msgs = self.wa.list_messages(query=self.seed["shared_vault_token"], include_context=False)
            searched_jids = {c.jid for c in self.wa.search_contacts("Vault")}
            contact_chat_jids = {c.jid for c in self.wa.get_contact_chats(locked_jid)}
            ctx_jids = {c["jid"] for c in self.wa.get_chats_with_context(limit=50)}
            explicit = self.wa.list_messages(chat_jid=locked_jid, include_context=False)

        self.assertNotIn("Database error:", stdout_buf.getvalue(), f"MCP swallowed sqlite3.Error: {stdout_buf.getvalue()!r}")
        for present, absent, observed in [
            (self.seed["alice_jid"], locked_jid, listed_jids),
            (self.seed["unlocked_sentinel"], sentinel, broad_msgs),
            (self.seed["unlocked_vault_jid"], locked_jid, searched_jids),
            (self.seed["group_jid"], locked_jid, contact_chat_jids),
            (self.seed["alice_jid"], locked_jid, ctx_jids),
        ]:
            self.assertIn(present, observed)
            self.assertNotIn(absent, observed)
        self.assertIn(sentinel, explicit)


def _validate_go_json(json_path: str, txt_out: str) -> int:
    all_lines: list[str] = []
    passed: set[str] = set()
    non_pass: list[str] = []
    for raw in pathlib.Path(json_path).read_text(encoding="utf-8").splitlines():
        if not raw.strip():
            continue
        ev = json.loads(raw)
        if "Output" in ev:
            all_lines.append(ev["Output"])
        test, action = ev.get("Test"), ev.get("Action")
        if test and action == "pass":
            passed.add(test)
        elif test and action in ("fail", "skip"):
            non_pass.append(f"{test}:{action}")
    pathlib.Path(txt_out).write_text("".join(all_lines), encoding="utf-8")
    missing = sorted(REQUIRED_GO_TESTS - passed)
    if non_pass or missing:
        print(f"FAIL-CLOSED Go suite: passed={len(passed)} non_pass={non_pass} missing={missing}", file=sys.stderr)
        return 1
    return 0


def main() -> int:
    if len(sys.argv) == 2 and sys.argv[1] == "--go-test-pattern":
        top_level = sorted({t.split("/", 1)[0] for t in REQUIRED_GO_TESTS})
        print(f"^({'|'.join(top_level)})$")
        return 0
    if len(sys.argv) == 4 and sys.argv[1] == "--validate-go-json":
        return _validate_go_json(sys.argv[2], sys.argv[3])

    env = _assert_isolation()
    sys.path.insert(0, os.path.join(env["repo_root"], "whatsapp-mcp-server"))
    import whatsapp as wa_mod

    if os.path.realpath(wa_mod.MESSAGES_DB_PATH) != env["db_path"]:
        raise RuntimeError(f"whatsapp.MESSAGES_DB_PATH mismatch: {wa_mod.MESSAGES_DB_PATH}")
    BridgeVerificationTests.env = env
    BridgeVerificationTests.wa = wa_mod

    suite = unittest.defaultTestLoader.loadTestsFromTestCase(BridgeVerificationTests)
    loaded = {t._testMethodName for t in suite}
    buf = io.StringIO()
    result = unittest.TextTestRunner(stream=buf, verbosity=2).run(suite)
    report_text = buf.getvalue()
    if BridgeVerificationTests.known_defects:
        report_text += "\n" + "\n".join(BridgeVerificationTests.known_defects) + "\n"
    print(report_text, end="")
    pathlib.Path(env["evidence"], "e2e-unittest.txt").write_text(report_text, encoding="utf-8")

    missing = sorted(REQUIRED_E2E_TESTS - loaded)
    if (
        result.testsRun != len(REQUIRED_E2E_TESTS)
        or any((result.failures, result.errors, result.skipped, result.expectedFailures, result.unexpectedSuccesses, missing))
    ):
        print(
            f"FAIL-CLOSED E2E suite: run={result.testsRun} failures={len(result.failures)} errors={len(result.errors)} "
            f"skipped={len(result.skipped)} xfail={len(result.expectedFailures)} xpass={len(result.unexpectedSuccesses)} missing={missing}",
            file=sys.stderr,
        )
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
