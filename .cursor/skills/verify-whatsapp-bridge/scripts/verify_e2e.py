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
import errno
import io
import json
import os
import pathlib
import sqlite3
import subprocess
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
    "test_06_media_staging_lid_alias_and_account_binding",
    "test_07_graceful_shutdown",
})

REQUIRED_GO_TESTS = frozenset({
    "TestRequireBridgeToken",
    "TestStatusHandlerIncludesCommit",
    "TestStatusHandlerRedactsPhoneAndChecksExpectedIdentity",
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
    "TestDownloadHandlerRefusesLockedChatAndAliases",
    "TestRefetchCaptionRefusesLockedChatAndAliases",
    "TestRefetchCaptionCorrelatesByCanonicalChatAndMessageID",
    "TestSendHandlerAllowsLockedChat",
    "TestSendHandlerMediaPathStagingConfinement",
    "TestPairingQRPermissionsAndLifecycle",
    "TestLockedGuardFailsClosedOnAliasLookupError",
    "TestStartRESTServerEphemeralLoopback",
    "TestOfflineNilClientGuardsDoNotPanic",
    "TestMigrateLidJIDAtomicAndLockPreserving",
    "TestSendHandlerRecordsMessageAndDeduplicatesEcho",
    "TestSendHandlerReconcilesLockedLIDAndPropagatesMigrationFailure",
    "TestHistorySyncReconcilesUnmappedLIDOutboundSend",
    "TestLiveMessageReconcileFailureAbortsWriteAndMasksLogs",
    "TestSQLiteBusyRetryOnRemainingWrites",
    "TestSQLiteBusyRetryOnRemainingWrites/UpdateChatName",
    "TestSQLiteBusyRetryOnRemainingWrites/SetChatLocked",
    "TestSQLiteBusyRetryOnRemainingWrites/StoreMediaInfo",
    "TestSQLiteBusyRetryOnRemainingWrites/MigrateLidJID",
    "TestOpenWhatsAppSessionStoreEnablesWALAndBusyTimeout",
    "TestShutdownBridgeOrderAndCleanup",
    "TestRequestHistorySyncCancelsPromptlyOnShutdown",
    "TestRefetchCaptionExitsPromptlyOnContextCancel",
    "TestShutdownBridgeCancelsSlowHandlerOnDrainTimeout",
    "TestConsumePairingQRContextExitsOnCancel",
    "TestHandleHistorySyncContextCancelsBetweenConversations",
    "TestConnectionLifetimePreservesStartupCancelAndSurvivesHTTPDrain",
    "TestSendHandlerSurvivesCallerDisconnect",
    "TestSendHandlerCancelsOnForcedShutdown",
    "TestDownloadHandlerCancelsOnForcedShutdown",
    "TestHTTPRoutesDeclareAndEnforceLockedChatPolicy",
    "TestSyntheticJIDsDoNotCollideWithRealOrDefaultJIDs",
    "TestLoggedErrorsRedactRawJIDsAndPhoneDigits",
    "TestLogStatementsUseMaskJIDForJIDVariables",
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


def _wait_and_verify_bridge(
    base_url: str,
    expected_commit: str,
    expected_account: str = "",
    expected_phone: str = "",
    expect_identity_configured: bool = True,
    timeout_s: float = 10.0,
) -> dict:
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
                if expected_phone and expected_phone in raw:
                    raise RuntimeError(f"/api/status leaked expected phone digits: {raw!r}")
                body = json.loads(raw)
                expected_id_status = "unlinked" if expect_identity_configured else "unconfigured"
                if (
                    body.get("commit") != expected_commit
                    or body.get("ok") is not False
                    or body.get("connected") is not False
                    or body.get("logged_in") is not False
                    or "jid" in body
                    or body.get("identity_configured") is not expect_identity_configured
                    or body.get("identity_status") != expected_id_status
                    or body.get("identity_match") is not None
                    or (expected_account and body.get("account") != expected_account)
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
        "WHATSAPP_SESSION_DB_PATH": os.path.realpath(os.environ["WHATSAPP_SESSION_DB_PATH"]),
        "WHATSAPP_BRIDGE_ENV": os.path.realpath(os.environ["WHATSAPP_BRIDGE_ENV"]),
        "WHATSAPP_MEDIA_STAGING_DIR": os.path.realpath(os.environ["WHATSAPP_MEDIA_STAGING_DIR"]),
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
        "bridge_bin": os.path.realpath(os.environ["VERIFY_BRIDGE_BIN"]),
        "store_dir": paths["WHATSAPP_STORE_DIR"],
        "staging_dir": paths["WHATSAPP_MEDIA_STAGING_DIR"],
        "db_path": paths["WHATSAPP_MESSAGES_DB_PATH"],
        "base_url": base_url,
        "token": os.environ["BRIDGE_TOKEN"],
        "file_token": os.environ["VERIFY_FILE_TOKEN"],
        "expected_commit": os.environ["VERIFY_EXPECTED_COMMIT"],
        "expected_account": os.environ["WHATSAPP_ACCOUNT"],
        "expected_phone": os.environ["VERIFY_EXPECTED_PHONE"],
        "expected_jid": os.environ["VERIFY_EXPECTED_JID"],
    }


def _seed_synthetic_data(db_path: str, store_dir: str) -> dict[str, str]:
    now = dt.datetime.now(dt.timezone.utc).replace(microsecond=0)
    ts = lambda mins: (now - dt.timedelta(minutes=mins)).isoformat(sep=" ")
    tomorrow = (now + dt.timedelta(days=1)).strftime("%d/%m/%Y")
    tomorrow_iso = (now + dt.timedelta(days=1)).strftime("%Y-%m-%d")

    seed = {
        "alice_jid": "15550100101@s.whatsapp.net",
        "bob_jid": "15550100202@s.whatsapp.net",
        "unlocked_vault_jid": "15550100303@s.whatsapp.net",
        "group_jid": "120363000000009999@g.us",
        "locked_jid": "15550100999@s.whatsapp.net",
        "locked_only_jid": "15550100998@s.whatsapp.net",
        "unlocked_padel_group": "120363000000007601@g.us",
        "locked_padel_group": "120363000000007602@g.us",
        "unlocked_padel_discover_group": "120363000000007701@g.us",
        "locked_padel_discover_group": "120363000000007702@g.us",
        "tomorrow_iso": tomorrow_iso,
        "shared_vault_token": "VAULT_FILTER_TOKEN_7741",
        "unlocked_sentinel": "UNLOCKED_CONTROL_7741",
        "locked_sentinel": "LOCKED_SECRET_SENTINEL_7741",
        "vcard_content": "[Contact] Alice Example | Tel: +1 555-010-0101 | Email: alice@example.com",
    }

    # Fail closed if any seeded synthetic JID collides with production default JIDs.
    import padel as padel_mod
    default_groups = set(padel_mod.DEFAULT_PADEL_MATCH_GROUPS)
    for key, val in seed.items():
        if key.endswith("_jid") or key.endswith("_group"):
            if val in default_groups:
                raise RuntimeError(f"Synthetic seed {key}={val!r} collides with DEFAULT_PADEL_MATCH_GROUPS")
            if val.endswith("@s.whatsapp.net") and not val.startswith("155501"):
                raise RuntimeError(f"Synthetic seed {key}={val!r} must use reserved 155501 prefix")
            if val.endswith("@g.us") and not val.startswith("12036300000000"):
                raise RuntimeError(f"Synthetic seed {key}={val!r} must use reserved 12036300000000 prefix")

    def padel_post(venue: str, code: str) -> str:
        return (
            f"*MATCH IN {venue}*\n"
            f"📅 Sunday, {tomorrow} 18:00 90(min)\n"
            f"📊 Level: 2.5 - 3.5\n"
            f"✅ Player One (3.0)\n"
            f"⚪\n"
            f"https://app.playtomic.io/t/{code}"
        )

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
                (seed["locked_only_jid"], "Locked Direct Only", ts(6), 1),
                (seed["unlocked_padel_group"], "Unlocked Padel Matches", ts(15), 0),
                (seed["locked_padel_group"], "Locked Padel Matches", ts(15), 1),
                (seed["unlocked_padel_discover_group"], "Unlocked New Padel Club", ts(15), 0),
                (seed["locked_padel_discover_group"], "Locked Secret Padel Club", ts(15), 1),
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
                # Shared latest timestamp (10m ago) on group_jid verifies tied-timestamp deduplication.
                msg("msg-g1", seed["group_jid"], "self-user", "Count me in for padel", 20, from_me=1),
                msg("msg-g2", seed["group_jid"], "15550100202", "Court booked at 7pm", 10),
                msg("msg-g-locksender", seed["group_jid"], seed["locked_jid"], "Group update from locked contact", 10),
                msg("msg-dup-id", seed["group_jid"], "15550100202", "UNLOCKED_DUP_GROUP_TEXT", 25),
                msg("msg-dup-id", seed["locked_jid"], "15550100999", f"LOCKED_DUP_SECRET {seed['locked_sentinel']}", 25),
                msg("msg-lock1", seed["locked_jid"], "15550100999", f"Private note {seed['shared_vault_token']} {seed['locked_sentinel']}", 5),
                msg("msg-lock-media", seed["locked_jid"], "15550100999", "Locked file caption", 4, mtype="document", fname="locked_note.txt"),
                msg("msg-lock-only", seed["locked_only_jid"], "15550100998", f"Direct only secret {seed['locked_sentinel']}", 6),
                msg("msg-padel-open", seed["unlocked_padel_group"], "15550100202", padel_post("UNLOCKED SYNTH CLUB", "unlockedmatch1"), 15),
                msg("msg-padel-locked", seed["locked_padel_group"], "15550100999", padel_post("LOCKED SECRET CLUB", "lockedmatch1"), 15),
                msg("msg-padel-disc-open", seed["unlocked_padel_discover_group"], "15550100202", padel_post("UNLOCKED DISCOVER CLUB", "discopen1"), 15),
                msg("msg-padel-disc-locked", seed["locked_padel_discover_group"], "15550100999", padel_post("LOCKED DISCOVER CLUB", "disclock1"), 15),
            ],
        )
        conn.execute(
            "CREATE TABLE IF NOT EXISTS padel_config (key TEXT PRIMARY KEY, value TEXT NOT NULL)"
        )
        conn.execute(
            "INSERT OR REPLACE INTO padel_config (key, value) VALUES (?, ?)",
            (
                "padel_match_groups",
                json.dumps([seed["unlocked_padel_group"], seed["locked_padel_group"]]),
            ),
        )
        conn.commit()
    finally:
        conn.close()

    cached_file = pathlib.Path(store_dir) / seed["alice_jid"] / "cached_note.txt"
    cached_file.parent.mkdir(parents=True, exist_ok=True)
    cached_file.write_text("synthetic cached attachment payload\n", encoding="utf-8")
    seed["cached_file"] = str(cached_file.resolve())

    locked_cached = pathlib.Path(store_dir) / seed["locked_jid"] / "locked_note.txt"
    locked_cached.parent.mkdir(parents=True, exist_ok=True)
    locked_cached.write_text("synthetic locked payload\n", encoding="utf-8")
    return seed


class BridgeVerificationTests(unittest.TestCase):
    env: dict[str, str] = {}
    wa = None

    @classmethod
    def setUpClass(cls) -> None:
        # Validate bridge identity strictly before seeding DB or sending any POST.
        cls.status_body = _wait_and_verify_bridge(
            cls.env["base_url"],
            cls.env["expected_commit"],
            expected_account=cls.env["expected_account"],
            expected_phone=cls.env["expected_phone"],
            expect_identity_configured=True,
        )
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
        self.assertTrue(
            {"ok", "connected", "logged_in", "commit", "account", "identity_configured", "identity_status", "identity_match"}.issubset(body)
        )
        self.assertNotIn("jid", body)
        self.assertNotIn(self.env["expected_phone"], json.dumps(body))
        self.assertEqual(body["commit"], self.env["expected_commit"])
        self.assertEqual(body["account"], self.env["expected_account"])
        self.assertIs(body["ok"], False)
        self.assertIs(body["connected"], False)
        self.assertIs(body["logged_in"], False)
        self.assertIs(body["identity_configured"], True)
        self.assertEqual(body["identity_status"], "unlinked")
        self.assertIsNone(body["identity_match"])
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

        # Verify real binary fails closed when BRIDGE_TOKEN is empty and opt-out is unset.
        fc_dir = pathlib.Path(self.env["scratch"]) / "failclosed-store"
        fc_dir.mkdir(parents=True, exist_ok=True)
        fc_log = pathlib.Path(self.env["scratch"]) / "failclosed.log"
        fc_env = {
            "PATH": os.environ.get("PATH", ""),
            "HOME": os.environ["HOME"],
            "WHATSAPP_STORE_DIR": str(fc_dir),
            "WHATSAPP_PORT": "0",
            "WHATSAPP_OFFLINE": "1",
        }
        with open(fc_log, "w", encoding="utf-8") as log_fh:
            proc = subprocess.Popen([self.env["bridge_bin"]], env=fc_env, stdout=log_fh, stderr=subprocess.STDOUT)
        try:
            fc_url = ""
            deadline = time.monotonic() + 10.0
            while time.monotonic() < deadline:
                if proc.poll() is not None:
                    raise RuntimeError(f"fail-closed bridge exited early ({proc.returncode}): {fc_log.read_text(encoding='utf-8')}")
                for line in fc_log.read_text(encoding="utf-8").splitlines():
                    marker = "REST API server listening on "
                    if marker in line:
                        fc_url = line.split(marker, 1)[1].strip()
                        break
                if fc_url:
                    break
                time.sleep(0.05)
            self.assertTrue(fc_url.startswith("http://127.0.0.1:"), f"missing fail-closed URL: {fc_log.read_text(encoding='utf-8')}")
            _wait_and_verify_bridge(fc_url, self.env["expected_commit"], expect_identity_configured=False)
            for hdrs in ({}, {"X-Bridge-Token": ""}, {"X-Bridge-Token": "anything"}):
                code, _, raw = _http_request(
                    "POST", f"{fc_url}/api/send", body={"recipient": self.seed["alice_jid"], "message": "x"}, headers=hdrs
                )
                self.assertEqual(code, 401, f"empty BRIDGE_TOKEN must fail closed: {code} {raw}")
                self.assertEqual(json.loads(raw), {"success": False, "message": "unauthorized"})
        finally:
            proc.terminate()
            try:
                rc = proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
                raise
            self.assertEqual(rc, 0, f"fail-closed bridge exited with {rc}")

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
        no_cfg_db = pathlib.Path(self.env["scratch"]) / "no-padel-config.db"
        nc_conn = sqlite3.connect(str(no_cfg_db))
        try:
            nc_conn.executescript("""
                CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP, locked BOOLEAN DEFAULT 0);
                CREATE TABLE messages (
                    id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
                    is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT,
                    media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
                    PRIMARY KEY (id, chat_jid)
                );
            """)
            nc_conn.commit()
        finally:
            nc_conn.close()
        orig_padel_db = self.wa.MESSAGES_DB_PATH
        try:
            self.wa.MESSAGES_DB_PATH = str(no_cfg_db)
            padel_matches = padel_mod.find_padel_matches(
                self.seed["tomorrow_iso"], self.seed["tomorrow_iso"]
            )
            self.assertIsInstance(padel_matches, list)
            self.assertFalse(any(isinstance(m, dict) and "error" in m for m in padel_matches), padel_matches)
            padel_groups = padel_mod.discover_padel_groups()
            self.assertIsInstance(padel_groups, dict)
            self.assertNotIn("error", padel_groups, padel_groups)
            self.assertIn("known_groups", padel_groups)
            self.assertIn("new_groups", padel_groups)
        finally:
            self.wa.MESSAGES_DB_PATH = orig_padel_db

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
                padel_matches_during_write = padel_mod.find_padel_matches(
                    self.seed["tomorrow_iso"], self.seed["tomorrow_iso"]
                )
                padel_groups_during_write = padel_mod.discover_padel_groups(lookback_days=7)
            self.assertNotIn("Database error", wal_stdout.getvalue(), f"MCP swallowed sqlite3.Error: {wal_stdout.getvalue()!r}")
            self.assertGreaterEqual(len(chats_during_write), 3)
            self.assertIn("Hello from Bob", bob_msgs_during_write)
            self.assertNotIn("wal-held-content", bob_msgs_during_write)
            self.assertNotIn("wal-held-content", uncommitted_query)
            self.assertIsInstance(padel_matches_during_write, list)
            self.assertFalse(
                any(isinstance(m, dict) and "error" in m for m in padel_matches_during_write),
                padel_matches_during_write,
            )
            self.assertIn("UNLOCKED SYNTH CLUB", {m.get("venue") for m in padel_matches_during_write})
            self.assertIsInstance(padel_groups_during_write, dict)
            self.assertNotIn("error", padel_groups_during_write, padel_groups_during_write)
            self.assertIn(
                self.seed["unlocked_padel_group"],
                {g["jid"] for g in padel_groups_during_write["known_groups"]},
            )
            self.assertIn(
                self.seed["unlocked_padel_discover_group"],
                {g["jid"] for g in padel_groups_during_write["new_groups"]},
            )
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
        import padel as padel_mod

        locked_jid = self.seed["locked_jid"]
        locked_only_jid = self.seed["locked_only_jid"]
        sentinel = self.seed["locked_sentinel"]

        # 1. Go bridge locked-chat guards: /api/backfill-vcard, /api/download, /api/refetch-caption.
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

        # /api/download refuses locked chat (even with a cached file on disk) while unlocked control succeeds.
        code, _, raw = _http_request(
            "POST",
            f"{self.env['base_url']}/api/download",
            body={"message_id": "msg-lock-media", "chat_jid": locked_jid},
            headers={"X-Bridge-Token": self.env["token"]},
        )
        self.assertEqual(code, 403, raw)
        self.assertEqual(json.loads(raw), {"success": False, "message": "chat is locked"})
        self._assert_cached_download()

        # /api/refetch-caption refuses locked chat while unlocked control reaches offline guard.
        code, _, raw = _http_request(
            "POST",
            f"{self.env['base_url']}/api/refetch-caption",
            body={
                "messages": [
                    {"chat_jid": self.seed["alice_jid"], "message_id": "msg-a1"},
                    {"chat_jid": locked_jid, "message_id": "msg-lock1"},
                ]
            },
            headers={"X-Bridge-Token": self.env["token"]},
        )
        self.assertEqual(code, 200, raw)
        cap_results = json.loads(raw)["results"]
        self.assertEqual(cap_results[0]["source"], "not_fetched")
        self.assertEqual(cap_results[0]["error"], "client not connected")
        self.assertEqual(cap_results[1]["source"], "refused_locked")
        self.assertEqual(cap_results[1]["error"], "chat is locked")

        # 2. Python MCP reads: capture stdout so swallowed sqlite3.Error cannot pass as exclusion.
        stdout_buf = io.StringIO()
        with contextlib.redirect_stdout(stdout_buf):
            listed_jids = {c.jid for c in self.wa.list_chats(limit=50)}
            broad_msgs = self.wa.list_messages(query=self.seed["shared_vault_token"], include_context=False)
            searched_jids = {c.jid for c in self.wa.search_contacts("Vault")}
            contact_chat_jids = {c.jid for c in self.wa.get_contact_chats(locked_jid)}
            ctx_jids = {c["jid"] for c in self.wa.get_chats_with_context(limit=50)}
            explicit = self.wa.list_messages(chat_jid=locked_jid, include_context=False)
            explicit_with_ctx = self.wa.list_messages(chat_jid=locked_jid, include_context=True)

            # Phase 4 newly protected MCP reads + unlocked controls.
            unlocked_chat = self.wa.get_chat(self.seed["alice_jid"])
            locked_chat = self.wa.get_chat(locked_jid)
            unlocked_direct = self.wa.get_direct_chat_by_contact("15550100101")
            locked_direct = self.wa.get_direct_chat_by_contact("15550100999")
            unlocked_last = self.wa.get_last_interaction(self.seed["alice_jid"])
            locked_only_last = self.wa.get_last_interaction(locked_only_jid)
            locked_group_last = self.wa.get_last_interaction(locked_jid)
            unlocked_msg_ctx = self.wa.get_message_context("msg-a2", before=1, after=1)
            with self.assertRaises(ValueError):
                self.wa.get_message_context("msg-lock1", before=1, after=1)

            unlocked_sender_name = self.wa.get_sender_name(self.seed["alice_jid"])
            locked_sender_name = self.wa.get_sender_name(locked_jid)
            padel_matches = padel_mod.find_padel_matches(
                self.seed["tomorrow_iso"], self.seed["tomorrow_iso"]
            )
            padel_groups = padel_mod.discover_padel_groups(lookback_days=7)

        self.assertNotIn("Database error", stdout_buf.getvalue(), f"MCP swallowed sqlite3.Error: {stdout_buf.getvalue()!r}")
        self.assertEqual(unlocked_sender_name, "Alice Synthetic")
        self.assertEqual(locked_sender_name, locked_jid)
        self.assertNotIn("Locked Vault Contact", locked_sender_name)
        for present, absent, observed in [
            (self.seed["alice_jid"], locked_jid, listed_jids),
            (self.seed["unlocked_sentinel"], sentinel, broad_msgs),
            (self.seed["unlocked_vault_jid"], locked_jid, searched_jids),
            (self.seed["group_jid"], locked_jid, contact_chat_jids),
            (self.seed["alice_jid"], locked_jid, ctx_jids),
        ]:
            self.assertIn(present, observed)
            self.assertNotIn(absent, observed)

        self.assertIsNotNone(unlocked_chat)
        self.assertIsNone(locked_chat)
        self.assertIsNotNone(unlocked_direct)
        self.assertEqual(unlocked_direct.jid, self.seed["alice_jid"])
        self.assertIsNone(locked_direct)
        self.assertIsNotNone(unlocked_last)
        self.assertIn("Follow up question from Alice", unlocked_last)
        self.assertIsNone(locked_only_last)
        self.assertIsNotNone(locked_group_last)
        self.assertIn("Group update from locked contact", locked_group_last)
        self.assertNotIn(sentinel, locked_group_last)
        self.assertNotIn("Locked Vault Contact", locked_group_last)
        self.assertEqual(unlocked_msg_ctx.message.id, "msg-a2")

        # Duplicate message ID across unlocked group and locked chat must stay isolated (R4).
        dup_explicit = self.wa.list_messages(chat_jid=self.seed["group_jid"], query="UNLOCKED_DUP_GROUP_TEXT", include_context=True)
        self.assertIn("UNLOCKED_DUP_GROUP_TEXT", dup_explicit)
        self.assertNotIn("LOCKED_DUP_SECRET", dup_explicit)
        self.assertNotIn("Locked Vault Contact", dup_explicit)
        dup_broad = self.wa.list_messages(query="UNLOCKED_DUP_GROUP_TEXT", include_context=True)
        self.assertIn("UNLOCKED_DUP_GROUP_TEXT", dup_broad)
        self.assertNotIn("LOCKED_DUP_SECRET", dup_broad)

        match_venues = {m.get("venue") for m in padel_matches}
        self.assertIn("UNLOCKED SYNTH CLUB", match_venues)
        self.assertNotIn("LOCKED SECRET CLUB", match_venues)
        known_padel_jids = {g["jid"] for g in padel_groups["known_groups"]}
        new_padel_jids = {g["jid"] for g in padel_groups["new_groups"]}
        self.assertIn(self.seed["unlocked_padel_group"], known_padel_jids)
        self.assertNotIn(self.seed["locked_padel_group"], known_padel_jids)
        self.assertIn(self.seed["unlocked_padel_discover_group"], new_padel_jids)
        self.assertNotIn(self.seed["locked_padel_discover_group"], new_padel_jids)

        # Deliberate explicit single-chat lookup (commit 879620b) keeps working.
        self.assertIn(sentinel, explicit)
        self.assertIn(sentinel, explicit_with_ctx)

    def test_06_media_staging_lid_alias_and_account_binding(self) -> None:
        # 1. /api/send media_path confinement against real running bridge.
        staging_dir = pathlib.Path(self.env["staging_dir"])
        outside_file = pathlib.Path(self.env["scratch"]) / "outside_secret.txt"
        outside_file.write_text("do-not-exfiltrate\n", encoding="utf-8")
        staged_file = staging_dir / "allowed.txt"
        staged_file.write_text("allowed-payload\n", encoding="utf-8")
        escape_link = staging_dir / "escape.txt"
        escape_link.symlink_to(outside_file)

        for bad_path in (
            str(outside_file),
            self.env["db_path"],
            f"{staging_dir}/../store/messages.db",
            str(escape_link),
            "allowed.txt",
        ):
            code, _, raw = _http_request(
                "POST",
                f"{self.env['base_url']}/api/send",
                body={"recipient": self.seed["alice_jid"], "message": "x", "media_path": bad_path},
                headers={"X-Bridge-Token": self.env["token"]},
            )
            self.assertEqual(code, 403, f"media_path={bad_path!r} must be refused with 403: {code} {raw}")
            self.assertIn("outside allowed staging directory", json.loads(raw)["message"])

        # Allowed staged file passes staging guard and reaches offline client check (500).
        code, _, raw = _http_request(
            "POST",
            f"{self.env['base_url']}/api/send",
            body={"recipient": self.seed["alice_jid"], "message": "x", "media_path": str(staged_file)},
            headers={"X-Bridge-Token": self.env["token"]},
        )
        self.assertEqual(code, 500, f"allowed staged file should pass staging guard to offline check: {code} {raw}")
        self.assertEqual(json.loads(raw)["message"], "Not connected to WhatsApp")

        # 1b. send_audio_message must validate staging BEFORE ffmpeg conversion and clean up temp output (R6).
        outside_wav = pathlib.Path(self.env["scratch"]) / "outside.wav"
        outside_wav.write_bytes(b"RIFF-outside")
        staged_wav = staging_dir / "staged.wav"
        staged_wav.write_bytes(b"RIFF-staged")
        escape_wav = staging_dir / "escape.wav"
        escape_wav.symlink_to(outside_wav)

        convert_calls: list[tuple[str, str | None]] = []
        created_temps: list[pathlib.Path] = []

        def _fake_convert(src: str, output_dir=None, **_kwargs):
            convert_calls.append((src, output_dir))
            out = pathlib.Path(output_dir) / "converted-synth.ogg"
            out.write_bytes(b"OggS-synth")
            created_temps.append(out)
            return str(out)

        with unittest.mock.patch.object(self.wa.audio, "convert_to_opus_ogg_temp", side_effect=_fake_convert):
            for bad_audio in (str(outside_wav), str(escape_wav), f"{staging_dir}/../outside.wav"):
                ok, msg_text = self.wa.send_audio_message(self.seed["alice_jid"], bad_audio)
                self.assertFalse(ok)
                self.assertIn("outside allowed staging directory", msg_text)
            self.assertEqual(convert_calls, [], "refused audio paths must never reach ffmpeg conversion")

            ok, msg_text = self.wa.send_audio_message(self.seed["alice_jid"], str(staged_wav))
            self.assertFalse(ok)
            self.assertIn("Not connected to WhatsApp", msg_text)
            self.assertEqual(len(convert_calls), 1)
            self.assertEqual(os.path.realpath(convert_calls[0][1]), os.path.realpath(str(staging_dir)))
            self.assertFalse(created_temps[0].exists(), "temporary converted .ogg must be removed after request")

        # 2. Locked @lid alias exclusion in Python MCP reads via sibling synthetic whatsapp.db.
        alias_dir = pathlib.Path(self.env["scratch"]) / "alias-store"
        alias_dir.mkdir(parents=True, exist_ok=True)
        alias_msg_db = alias_dir / "messages.db"
        alias_sess_db = alias_dir / "whatsapp.db"
        now_str = dt.datetime.now(dt.timezone.utc).replace(microsecond=0).isoformat(sep=" ")
        ctrl_pn = "15550100801@s.whatsapp.net"
        alias_pn = "15550100802@s.whatsapp.net"
        alias_lid = "980000000802@lid"

        conn = sqlite3.connect(str(alias_msg_db))
        try:
            conn.executescript("""
                CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP, locked BOOLEAN DEFAULT 0);
                CREATE TABLE messages (
                    id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
                    is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT,
                    media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
                    PRIMARY KEY (id, chat_jid)
                );
            """)
            conn.executemany(
                "INSERT INTO chats (jid, name, last_message_time, locked) VALUES (?, ?, ?, ?)",
                [
                    (ctrl_pn, "Alias Unlocked Control", now_str, 0),
                    (alias_pn, "Alias PN Row Unlocked", now_str, 0),
                    (alias_lid, "Alias LID Row Locked", now_str, 1),
                ],
            )
            conn.executemany(
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, 0)",
                [
                    ("m-ctrl-1", ctrl_pn, "15550100801", "ALIAS_SHARED_TOK UNLOCKED_CTRL", now_str),
                    ("m-alias-pn-1", alias_pn, "15550100802", "ALIAS_SHARED_TOK LOCKED_ALIAS_SECRET", now_str),
                ],
            )
            conn.commit()
        finally:
            conn.close()

        sconn = sqlite3.connect(str(alias_sess_db))
        try:
            sconn.executescript("""
                CREATE TABLE whatsmeow_device (jid TEXT PRIMARY KEY);
                CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE NOT NULL);
            """)
            sconn.execute("INSERT INTO whatsmeow_device (jid) VALUES (?)", (f"{self.env['expected_phone']}:1@s.whatsapp.net",))
            sconn.execute("INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)", ("980000000802", "15550100802"))
            sconn.commit()
        finally:
            sconn.close()

        orig_db = self.wa.MESSAGES_DB_PATH
        alias_stdout = io.StringIO()
        try:
            self.wa.MESSAGES_DB_PATH = str(alias_msg_db)
            with contextlib.redirect_stdout(alias_stdout):
                self.assertIsNotNone(self.wa.get_chat(ctrl_pn))
                self.assertIsNone(self.wa.get_chat(alias_pn))
                self.assertIsNotNone(self.wa.get_direct_chat_by_contact("15550100801"))
                self.assertIsNone(self.wa.get_direct_chat_by_contact("15550100802"))
                self.assertIn("UNLOCKED_CTRL", self.wa.get_last_interaction(ctrl_pn))
                self.assertIsNone(self.wa.get_last_interaction(alias_pn))
                self.assertEqual(self.wa.get_message_context("m-ctrl-1").message.id, "m-ctrl-1")
                with self.assertRaises(ValueError):
                    self.wa.get_message_context("m-alias-pn-1")
                broad = self.wa.list_messages(query="ALIAS_SHARED_TOK", include_context=False)
                self.assertIn("UNLOCKED_CTRL", broad)
                self.assertNotIn("LOCKED_ALIAS_SECRET", broad)
                listed = {c.jid for c in self.wa.list_chats(limit=20)}
                self.assertIn(ctrl_pn, listed)
                self.assertNotIn(alias_pn, listed)
                self.assertNotIn(alias_lid, listed)
                searched = {c.jid for c in self.wa.search_contacts("Alias")}
                self.assertIn(ctrl_pn, searched)
                self.assertNotIn(alias_pn, searched)
                self.assertNotIn(alias_lid, searched)
                self.assertEqual({c.jid for c in self.wa.get_contact_chats(ctrl_pn)}, {ctrl_pn})
                self.assertEqual(self.wa.get_contact_chats(alias_pn), [])
                self.assertEqual(self.wa.get_sender_name(ctrl_pn), "Alias Unlocked Control")
                alias_sender_name = self.wa.get_sender_name(alias_pn)
                self.assertEqual(alias_sender_name, alias_pn)
                self.assertNotIn("Alias PN Row Unlocked", alias_sender_name)
                self.assertNotIn("Alias LID Row Locked", alias_sender_name)
                ctx_alias = {c["jid"] for c in self.wa.get_chats_with_context(limit=20)}
                self.assertIn(ctrl_pn, ctx_alias)
                self.assertNotIn(alias_pn, ctx_alias)
                self.assertNotIn(alias_lid, ctx_alias)
            self.assertNotIn("Database error", alias_stdout.getvalue(), alias_stdout.getvalue())
        finally:
            self.wa.MESSAGES_DB_PATH = orig_db

        # 3. Account configuration and identity binding verification (R1, R2, R3; no phone leakage).
        default_cfg = self.wa.load_account_config({})
        self.assertTrue(default_cfg.messages_db_path.endswith(os.path.join("whatsapp-bridge", "store", "messages.db")))
        self.assertEqual(default_cfg.api_base_url, "http://localhost:8080/api")
        self.assertEqual(default_cfg.config_errors, ())

        # 3a. Conflicting store/messages/session overrides fail closed (R1, R3).
        conflict_cfg = self.wa.load_account_config({
            "WHATSAPP_STORE_DIR": str(alias_dir),
            "WHATSAPP_MESSAGES_DB_PATH": self.env["db_path"],
            "WHATSAPP_API_BASE_URL": f"{self.env['base_url']}/api",
        })
        self.assertTrue(conflict_cfg.config_errors)
        conflict_res = self.wa.verify_account_binding(conflict_cfg, check_bridge=False)
        self.assertFalse(conflict_res["ok"], conflict_res)
        self.assertEqual(os.path.realpath(conflict_cfg.session_db_path), os.path.realpath(os.path.join(self.env["store_dir"], "whatsapp.db")))

        ext_sess_cfg = self.wa.load_account_config({
            "WHATSAPP_STORE_DIR": self.env["store_dir"],
            "WHATSAPP_SESSION_DB_PATH": str(alias_sess_db),
        })
        self.assertTrue(ext_sess_cfg.config_errors)
        self.assertFalse(self.wa.verify_account_binding(ext_sess_cfg, check_bridge=False)["ok"])
        saved_ext_sess = os.environ.get("WHATSAPP_SESSION_DB_PATH")
        try:
            os.environ["WHATSAPP_SESSION_DB_PATH"] = str(alias_sess_db)
            self.assertEqual(
                os.path.realpath(self.wa._session_db_path_for(self.env["db_path"])),
                os.path.realpath(os.path.join(self.env["store_dir"], "whatsapp.db")),
            )
        finally:
            if saved_ext_sess is None:
                os.environ.pop("WHATSAPP_SESSION_DB_PATH", None)
            else:
                os.environ["WHATSAPP_SESSION_DB_PATH"] = saved_ext_sess

        # 3b. Offline unlinked bridge with WHATSAPP_EXPECTED_JID MUST NOT pass binding or guard (R2).
        unlinked_cfg = self.wa.load_account_config({
            "WHATSAPP_ACCOUNT": self.env["expected_account"],
            "WHATSAPP_STORE_DIR": str(alias_dir),
            "WHATSAPP_API_BASE_URL": f"{self.env['base_url']}/api",
            "WHATSAPP_EXPECTED_JID": self.env["expected_jid"],
        })
        unlinked_res = self.wa.verify_account_binding(unlinked_cfg, check_bridge=True)
        self.assertFalse(unlinked_res["ok"], unlinked_res)
        self.assertEqual(unlinked_res["store_identity_status"], "matched")
        self.assertEqual(unlinked_res["bridge_identity_status"], "unlinked")
        self.assertIs(unlinked_res["bridge_account_match"], True)
        self.assertNotIn(self.env["expected_phone"], json.dumps(unlinked_res))

        # 3c. Genuinely matched synthetic status passes; absent account or mismatched store fails both binding and guard (R2, R3).
        class _FakeStatusResp:
            def __init__(self, payload: dict):
                self.status_code = 200
                self._payload = payload
            def json(self):
                return self._payload

        matched_status = {
            "ok": True,
            "connected": True,
            "logged_in": True,
            "commit": self.env["expected_commit"],
            "account": self.env["expected_account"],
            "identity_configured": True,
            "identity_status": "matched",
            "identity_match": True,
        }
        with unittest.mock.patch.object(self.wa.requests, "get", return_value=_FakeStatusResp(matched_status)):
            matched_res = self.wa.verify_account_binding(unlinked_cfg, check_bridge=True)
            self.assertTrue(matched_res["ok"], matched_res)
            self.assertEqual(matched_res["store_identity_status"], "matched")
            self.assertEqual(matched_res["bridge_identity_status"], "matched")
            self.assertIs(matched_res["bridge_identity_match"], True)
            self.assertIs(matched_res["bridge_account_match"], True)
            self.assertNotIn(self.env["expected_phone"], json.dumps(matched_res))

        no_acct_status = dict(matched_status)
        no_acct_status.pop("account")
        with unittest.mock.patch.object(self.wa.requests, "get", return_value=_FakeStatusResp(no_acct_status)):
            no_acct_res = self.wa.verify_account_binding(unlinked_cfg, check_bridge=True)
            self.assertFalse(no_acct_res["ok"], no_acct_res)
            self.assertIs(no_acct_res["bridge_account_match"], False)

        # 3d. Independently matched synthetic accounts with a crossed API address must fail
        # both when WHATSAPP_ACCOUNT is omitted (R2-1) and when WHATSAPP_ACCOUNT is set.
        beta_matched_status = {
            "ok": True,
            "connected": True,
            "logged_in": True,
            "commit": self.env["expected_commit"],
            "account": "beta-synthetic",
            "identity_configured": True,
            "identity_status": "matched",
            "identity_match": True,
        }
        expected_only_crossed_cfg = self.wa.load_account_config({
            "WHATSAPP_STORE_DIR": str(alias_dir),
            "WHATSAPP_API_BASE_URL": "https://bridge-b.invalid/api",
            "WHATSAPP_EXPECTED_JID": self.env["expected_jid"],
        })
        with unittest.mock.patch.object(self.wa.requests, "get", return_value=_FakeStatusResp(beta_matched_status)):
            expected_only_res = self.wa.verify_account_binding(expected_only_crossed_cfg, check_bridge=True)
            self.assertFalse(expected_only_res["ok"], expected_only_res)
            self.assertIs(expected_only_res["bridge_account_match"], False)
            self.assertTrue(
                any("WHATSAPP_ACCOUNT must be configured" in e for e in expected_only_res["errors"]),
                expected_only_res,
            )

            alpha_crossed_cfg = self.wa.load_account_config({
                "WHATSAPP_ACCOUNT": "alpha-synthetic",
                "WHATSAPP_STORE_DIR": str(alias_dir),
                "WHATSAPP_API_BASE_URL": "https://bridge-b.invalid/api",
                "WHATSAPP_EXPECTED_JID": self.env["expected_jid"],
            })
            alpha_crossed_res = self.wa.verify_account_binding(alpha_crossed_cfg, check_bridge=True)
            self.assertFalse(alpha_crossed_res["ok"], alpha_crossed_res)
            self.assertIs(alpha_crossed_res["bridge_account_match"], False)

            saved_guard_env = {
                k: os.environ.get(k)
                for k in (
                    "WHATSAPP_ACCOUNT",
                    "WHATSAPP_EXPECTED_JID",
                    "WHATSAPP_STORE_DIR",
                    "WHATSAPP_MESSAGES_DB_PATH",
                    "WHATSAPP_SESSION_DB_PATH",
                    "WHATSAPP_API_BASE_URL",
                )
            }
            orig_db_r2 = self.wa.MESSAGES_DB_PATH
            orig_acct_r2 = self.wa.WHATSAPP_ACCOUNT
            orig_exp_r2 = self.wa.WHATSAPP_EXPECTED_JID
            orig_api_r2 = self.wa.WHATSAPP_API_BASE_URL
            try:
                self.wa.MESSAGES_DB_PATH = str(alias_msg_db)
                self.wa.WHATSAPP_ACCOUNT = ""
                self.wa.WHATSAPP_EXPECTED_JID = self.env["expected_jid"]
                self.wa.WHATSAPP_API_BASE_URL = "https://bridge-b.invalid/api"
                os.environ.pop("WHATSAPP_ACCOUNT", None)
                os.environ.pop("WHATSAPP_MESSAGES_DB_PATH", None)
                os.environ.pop("WHATSAPP_SESSION_DB_PATH", None)
                os.environ["WHATSAPP_STORE_DIR"] = str(alias_dir)
                os.environ["WHATSAPP_EXPECTED_JID"] = self.env["expected_jid"]
                os.environ["WHATSAPP_API_BASE_URL"] = "https://bridge-b.invalid/api"
                guard_ok, guard_err = self.wa._verify_bridge_account_guard()
                self.assertFalse(guard_ok, "guard must reject expected-identity-only crossed bridge")
                self.assertIn("WHATSAPP_ACCOUNT must be configured", guard_err)

                # Legacy behavior: when both WHATSAPP_ACCOUNT and WHATSAPP_EXPECTED_JID are unset,
                # the pre-request guard stays open.
                self.wa.WHATSAPP_EXPECTED_JID = ""
                os.environ.pop("WHATSAPP_EXPECTED_JID", None)
                legacy_ok, legacy_err = self.wa._verify_bridge_account_guard()
                self.assertTrue(legacy_ok, legacy_err)
                self.assertEqual(legacy_err, "")
            finally:
                self.wa.MESSAGES_DB_PATH = orig_db_r2
                self.wa.WHATSAPP_ACCOUNT = orig_acct_r2
                self.wa.WHATSAPP_EXPECTED_JID = orig_exp_r2
                self.wa.WHATSAPP_API_BASE_URL = orig_api_r2
                for k, v in saved_guard_env.items():
                    if v is None:
                        os.environ.pop(k, None)
                    else:
                        os.environ[k] = v

        # Crossed local store + matched bridge must fail BOTH verify_account_binding AND _verify_bridge_account_guard (R3).
        crossed_store_cfg = self.wa.load_account_config({
            "WHATSAPP_ACCOUNT": self.env["expected_account"],
            "WHATSAPP_STORE_DIR": str(alias_dir),
            "WHATSAPP_API_BASE_URL": f"{self.env['base_url']}/api",
            "WHATSAPP_EXPECTED_JID": "15550100999@s.whatsapp.net",
        })
        with unittest.mock.patch.object(self.wa.requests, "get", return_value=_FakeStatusResp(matched_status)):
            crossed_res = self.wa.verify_account_binding(crossed_store_cfg, check_bridge=True)
            self.assertFalse(crossed_res["ok"], crossed_res)
            self.assertEqual(crossed_res["store_identity_status"], "mismatch")
            self.assertNotIn(self.env["expected_phone"], json.dumps(crossed_res))
            self.assertNotIn("15550100999", json.dumps(crossed_res))

            saved_env = {k: os.environ.get(k) for k in ("WHATSAPP_EXPECTED_JID", "WHATSAPP_STORE_DIR", "WHATSAPP_MESSAGES_DB_PATH", "WHATSAPP_SESSION_DB_PATH")}
            orig_db2 = self.wa.MESSAGES_DB_PATH
            try:
                self.wa.MESSAGES_DB_PATH = str(alias_msg_db)
                os.environ["WHATSAPP_EXPECTED_JID"] = "15550100999@s.whatsapp.net"
                ok, msg_text = self.wa.send_message(self.seed["alice_jid"], "blocked by local mismatch")
                self.assertFalse(ok)
                self.assertIn("local session store linked identity", msg_text)
            finally:
                self.wa.MESSAGES_DB_PATH = orig_db2
                for k, v in saved_env.items():
                    if v is None:
                        os.environ.pop(k, None)
                    else:
                        os.environ[k] = v

        # Conflicting WHATSAPP_STORE_DIR vs WHATSAPP_MESSAGES_DB_PATH also blocks send_message guard (R3).
        saved_store_dir = os.environ.get("WHATSAPP_STORE_DIR")
        try:
            os.environ["WHATSAPP_STORE_DIR"] = str(alias_dir)
            ok, msg_text = self.wa.send_message(self.seed["alice_jid"], "blocked by store conflict")
            self.assertFalse(ok)
            self.assertIn("point to different directories", msg_text)
        finally:
            if saved_store_dir is None:
                os.environ.pop("WHATSAPP_STORE_DIR", None)
            else:
                os.environ["WHATSAPP_STORE_DIR"] = saved_store_dir

        # Bridge account guard blocks send_message when WHATSAPP_ACCOUNT mismatches the real offline bridge.
        saved_acct = os.environ.get("WHATSAPP_ACCOUNT")
        try:
            os.environ["WHATSAPP_ACCOUNT"] = "wrong-account"
            ok, msg_text = self.wa.send_message(self.seed["alice_jid"], "blocked by guard")
            self.assertFalse(ok)
            self.assertIn("does not match expected", msg_text.lower())
        finally:
            if saved_acct is None:
                os.environ.pop("WHATSAPP_ACCOUNT", None)
            else:
                os.environ["WHATSAPP_ACCOUNT"] = saved_acct

    def test_07_graceful_shutdown(self) -> None:
        sd_dir = pathlib.Path(self.env["scratch"]) / "shutdown-store"
        sd_dir.mkdir(parents=True, exist_ok=True)
        sd_log = pathlib.Path(self.env["evidence"]) / "shutdown.log"
        sd_env = {
            "PATH": os.environ.get("PATH", ""),
            "HOME": os.environ["HOME"],
            "WHATSAPP_STORE_DIR": str(sd_dir),
            "WHATSAPP_PORT": "0",
            "WHATSAPP_OFFLINE": "1",
            "BRIDGE_TOKEN": self.env["token"],
        }
        with open(sd_log, "w", encoding="utf-8") as log_fh:
            proc = subprocess.Popen([self.env["bridge_bin"]], env=sd_env, stdout=log_fh, stderr=subprocess.STDOUT)
        try:
            sd_url = ""
            deadline = time.monotonic() + 10.0
            while time.monotonic() < deadline:
                if proc.poll() is not None:
                    raise RuntimeError(f"shutdown bridge exited early ({proc.returncode}): {sd_log.read_text(encoding='utf-8')}")
                for line in sd_log.read_text(encoding="utf-8").splitlines():
                    marker = "REST API server listening on "
                    if marker in line:
                        sd_url = line.split(marker, 1)[1].strip()
                        break
                if sd_url:
                    break
                time.sleep(0.05)
            self.assertTrue(sd_url.startswith("http://127.0.0.1:"), f"missing shutdown URL: {sd_log.read_text(encoding='utf-8')}")
            _wait_and_verify_bridge(sd_url, self.env["expected_commit"], expect_identity_configured=False)

            proc.terminate()
            rc = proc.wait(timeout=7)
            self.assertEqual(rc, 0, f"graceful SIGTERM shutdown exited with {rc}: {sd_log.read_text(encoding='utf-8')}")
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=5)

        with self.assertRaises((ConnectionRefusedError, urllib.error.URLError)) as refused_cm:
            _http_request("GET", f"{sd_url}/api/status", timeout=2.0)
        exc = refused_cm.exception
        if isinstance(exc, urllib.error.URLError):
            reason = exc.reason
            self.assertTrue(
                isinstance(reason, ConnectionRefusedError) or getattr(reason, "errno", None) == errno.ECONNREFUSED,
                f"expected ECONNREFUSED after shutdown, got URLError(reason={reason!r})",
            )

        sd_db = sd_dir / "messages.db"
        self.assertTrue(sd_db.is_file(), "shutdown bridge must initialize messages.db")
        conn = sqlite3.connect(str(sd_db), timeout=5.0, isolation_level=None)
        try:
            self.assertEqual(conn.execute("PRAGMA integrity_check").fetchone()[0], "ok")
            conn.execute("BEGIN IMMEDIATE")
            conn.execute("ROLLBACK")
        finally:
            conn.close()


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
    if not os.path.realpath(wa_mod.SESSION_DB_PATH).startswith(env["scratch"] + os.sep):
        raise RuntimeError(f"whatsapp.SESSION_DB_PATH outside scratch: {wa_mod.SESSION_DB_PATH}")
    BridgeVerificationTests.env = env
    BridgeVerificationTests.wa = wa_mod

    suite = unittest.defaultTestLoader.loadTestsFromTestCase(BridgeVerificationTests)
    loaded = {t._testMethodName for t in suite}
    buf = io.StringIO()
    result = unittest.TextTestRunner(stream=buf, verbosity=2).run(suite)
    report_text = buf.getvalue()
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
