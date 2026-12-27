import sqlite3
from datetime import datetime
from dataclasses import dataclass
from typing import Optional, List, Tuple, Set, Mapping
import hmac
import os
import os.path
import pathlib
import requests
import json
import audio

SQLITE_BUSY_TIMEOUT_MS = 15000

_DEFAULT_STORE_DIR = os.path.join(
    os.path.dirname(os.path.abspath(__file__)), "..", "whatsapp-bridge", "store"
)
_DEFAULT_API_BASE_URL = "http://localhost:8080/api"
_DEFAULT_BRIDGE_ENV_PATH = os.path.join(
    os.path.expanduser("~"), ".config", "whatsapp-bridge", "bridge.env"
)


@dataclass(frozen=True)
class AccountConfig:
    account: str
    store_dir: str
    messages_db_path: str
    session_db_path: str
    api_base_url: str
    expected_identity: str
    bridge_env_path: str
    media_staging_dir: str
    config_errors: Tuple[str, ...] = ()


def load_account_config(env: Optional[Mapping[str, str]] = None) -> AccountConfig:
    """Resolve explicit account configuration (store, API address, expected
    linked identity, and staging dir), falling back to legacy defaults when
    unset. Conflicting store/messages/session overrides are recorded in
    config_errors so binding checks fail closed."""
    src = os.environ if env is None else env
    account = src.get("WHATSAPP_ACCOUNT", "").strip()
    raw_store_dir = src.get("WHATSAPP_STORE_DIR", "").strip()
    raw_messages_db = src.get("WHATSAPP_MESSAGES_DB_PATH", "").strip()
    raw_session_db = src.get("WHATSAPP_SESSION_DB_PATH", "").strip()
    config_errors: List[str] = []

    if raw_messages_db:
        messages_db_path = raw_messages_db
        effective_store_dir = os.path.dirname(os.path.abspath(messages_db_path))
        if raw_store_dir and os.path.realpath(raw_store_dir) != os.path.realpath(
            effective_store_dir
        ):
            config_errors.append(
                "WHATSAPP_STORE_DIR and WHATSAPP_MESSAGES_DB_PATH point to different directories"
            )
    elif raw_store_dir:
        effective_store_dir = raw_store_dir
        messages_db_path = os.path.join(effective_store_dir, "messages.db")
    else:
        effective_store_dir = _DEFAULT_STORE_DIR
        messages_db_path = os.path.join(effective_store_dir, "messages.db")

    if raw_session_db:
        session_db_path = raw_session_db
        session_dir = os.path.dirname(os.path.abspath(session_db_path))
        if os.path.realpath(session_dir) != os.path.realpath(effective_store_dir):
            config_errors.append(
                "WHATSAPP_SESSION_DB_PATH points outside the effective messages.db directory"
            )
    else:
        session_db_path = os.path.join(effective_store_dir, "whatsapp.db")

    raw_api_url = src.get("WHATSAPP_API_BASE_URL", "").strip()
    if raw_api_url:
        api_base_url = raw_api_url.rstrip("/")
    else:
        raw_port = src.get("WHATSAPP_PORT", "").strip()
        if raw_port.isdigit() and int(raw_port) > 0:
            api_base_url = f"http://127.0.0.1:{int(raw_port)}/api"
        else:
            api_base_url = _DEFAULT_API_BASE_URL

    expected_identity = src.get("WHATSAPP_EXPECTED_JID", "").strip()
    bridge_env_path = src.get("WHATSAPP_BRIDGE_ENV", "").strip() or _DEFAULT_BRIDGE_ENV_PATH
    media_staging_dir = (
        src.get("WHATSAPP_MEDIA_STAGING_DIR", "").strip()
        or os.path.join(effective_store_dir, "staging")
    )

    return AccountConfig(
        account=account,
        store_dir=effective_store_dir,
        messages_db_path=messages_db_path,
        session_db_path=session_db_path,
        api_base_url=api_base_url,
        expected_identity=expected_identity,
        bridge_env_path=bridge_env_path,
        media_staging_dir=media_staging_dir,
        config_errors=tuple(config_errors),
    )


ACCOUNT_CONFIG = load_account_config()
STORE_DIR = ACCOUNT_CONFIG.store_dir
MESSAGES_DB_PATH = ACCOUNT_CONFIG.messages_db_path
SESSION_DB_PATH = ACCOUNT_CONFIG.session_db_path
WHATSAPP_API_BASE_URL = ACCOUNT_CONFIG.api_base_url
BRIDGE_ENV_PATH = ACCOUNT_CONFIG.bridge_env_path
WHATSAPP_ACCOUNT = ACCOUNT_CONFIG.account
WHATSAPP_EXPECTED_JID = ACCOUNT_CONFIG.expected_identity
WHATSAPP_MEDIA_STAGING_DIR = ACCOUNT_CONFIG.media_staging_dir


def _normalize_identity(raw: str) -> str:
    """Normalize a JID or phone number to a canonical identity string."""
    s = (raw or "").strip()
    if not s:
        return ""
    if "@" in s:
        user, server = s.split("@", 1)
        user = user.split(":", 1)[0].strip()
        server = server.strip()
        if user and server:
            if server == "s.whatsapp.net":
                return user
            return f"{user}@{server}"
    if ":" in s:
        s = s.split(":", 1)[0]
    return "".join(ch for ch in s if ch not in "+ -()")


def _strip_device(jid: str) -> str:
    s = (jid or "").strip()
    if "@" in s:
        user, server = s.split("@", 1)
        return f"{user.split(':', 1)[0]}@{server}"
    return s.split(":", 1)[0]


def _connect_readonly(db_path: Optional[str] = None) -> sqlite3.Connection:
    """Open messages.db read-only with a busy timeout so concurrent bridge
    writes do not fail reads and MCP reads can never create or mutate the DB."""
    path = db_path if db_path is not None else MESSAGES_DB_PATH
    uri = f"{pathlib.Path(path).resolve().as_uri()}?mode=ro"
    conn = sqlite3.connect(uri, uri=True, timeout=SQLITE_BUSY_TIMEOUT_MS / 1000.0)
    conn.execute(f"PRAGMA busy_timeout = {SQLITE_BUSY_TIMEOUT_MS}")
    conn.execute("PRAGMA query_only = ON")
    return conn


def _session_db_path_for(messages_db_path: Optional[str] = None) -> str:
    resolved_msg = messages_db_path if messages_db_path is not None else MESSAGES_DB_PATH
    msg_dir = os.path.dirname(os.path.abspath(resolved_msg))
    explicit_session = os.environ.get("WHATSAPP_SESSION_DB_PATH", "").strip()
    if explicit_session:
        session_dir = os.path.dirname(os.path.abspath(explicit_session))
        if os.path.realpath(session_dir) == os.path.realpath(msg_dir):
            return explicit_session
    return os.path.join(msg_dir, "whatsapp.db")


def _get_locked_chat_jids(
    conn: sqlite3.Connection, db_path: Optional[str] = None
) -> Set[str]:
    """Return all JIDs that must be treated as locked, expanding locked chats
    across @lid <-> @s.whatsapp.net aliases from sibling whatsapp.db when present."""
    cursor = conn.cursor()
    cursor.execute("SELECT jid FROM chats WHERE COALESCE(locked, 0) != 0")
    locked: Set[str] = set()
    for (jid,) in cursor.fetchall():
        if jid:
            locked.add(jid)
            locked.add(_strip_device(jid))

    if not locked:
        return locked

    session_db = _session_db_path_for(db_path)
    if not os.path.isfile(session_db):
        return locked

    session_conn = None
    try:
        uri = f"{pathlib.Path(session_db).resolve().as_uri()}?mode=ro"
        session_conn = sqlite3.connect(
            uri, uri=True, timeout=SQLITE_BUSY_TIMEOUT_MS / 1000.0
        )
        session_conn.execute(f"PRAGMA busy_timeout = {SQLITE_BUSY_TIMEOUT_MS}")
        session_conn.execute("PRAGMA query_only = ON")
        scur = session_conn.cursor()
        scur.execute(
            "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'whatsmeow_lid_map'"
        )
        if not scur.fetchone():
            return locked

        lid_users = sorted(
            {j.split("@", 1)[0] for j in locked if j.endswith("@lid")}
        )
        pn_users = sorted(
            {j.split("@", 1)[0] for j in locked if j.endswith("@s.whatsapp.net")}
        )

        for i in range(0, len(lid_users), 500):
            batch = lid_users[i : i + 500]
            placeholders = ",".join("?" for _ in batch)
            scur.execute(
                f"SELECT pn FROM whatsmeow_lid_map WHERE lid IN ({placeholders})",
                batch,
            )
            for (pn,) in scur.fetchall():
                if pn:
                    locked.add(f"{pn}@s.whatsapp.net")

        for i in range(0, len(pn_users), 500):
            batch = pn_users[i : i + 500]
            placeholders = ",".join("?" for _ in batch)
            scur.execute(
                f"SELECT lid FROM whatsmeow_lid_map WHERE pn IN ({placeholders})",
                batch,
            )
            for (lid,) in scur.fetchall():
                if lid:
                    locked.add(f"{lid}@lid")
    finally:
        if session_conn is not None:
            session_conn.close()

    return locked


def _locked_clause(alias: str, locked_jids: Set[str]) -> Tuple[str, List[str]]:
    """Build a parameterized SQL predicate excluding locked chats and aliases."""
    jid_col = f"{alias}.jid" if alias else "jid"
    locked_col = f"{alias}.locked" if alias else "locked"
    if not locked_jids:
        return f"COALESCE({locked_col}, 0) = 0", []
    ordered = sorted(locked_jids)
    placeholders = ",".join("?" for _ in ordered)
    return f"COALESCE({locked_col}, 0) = 0 AND {jid_col} NOT IN ({placeholders})", ordered


def _read_store_linked_identity(session_db_path: str) -> Optional[str]:
    if not os.path.isfile(session_db_path):
        return None
    conn = None
    try:
        uri = f"{pathlib.Path(session_db_path).resolve().as_uri()}?mode=ro"
        conn = sqlite3.connect(uri, uri=True, timeout=SQLITE_BUSY_TIMEOUT_MS / 1000.0)
        conn.execute(f"PRAGMA busy_timeout = {SQLITE_BUSY_TIMEOUT_MS}")
        conn.execute("PRAGMA query_only = ON")
        cur = conn.cursor()
        cur.execute(
            "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'whatsmeow_device'"
        )
        if not cur.fetchone():
            return None
        cur.execute(
            "SELECT jid FROM whatsmeow_device WHERE jid IS NOT NULL AND jid != '' LIMIT 1"
        )
        row = cur.fetchone()
        return row[0] if row else None
    finally:
        if conn is not None:
            conn.close()


def verify_account_binding(
    config: Optional[AccountConfig] = None,
    check_bridge: bool = True,
    timeout: float = 5.0,
) -> dict:
    """Verify that the local store, bridge API address, and expected linked
    identity belong together without exposing any phone number. Requires
    positive identity evidence and a non-empty matching account label on both
    sides whenever expected_identity is configured, and a present, matching
    bridge account label whenever account is configured."""
    cfg = config if config is not None else load_account_config()
    errors: List[str] = list(cfg.config_errors)

    exp_norm = _normalize_identity(cfg.expected_identity)
    if not exp_norm:
        store_status = "unconfigured"
        store_match: Optional[bool] = None
    else:
        if not cfg.account:
            errors.append(
                "WHATSAPP_ACCOUNT must be configured when WHATSAPP_EXPECTED_JID is set"
            )
        linked_raw = _read_store_linked_identity(cfg.session_db_path)
        linked_norm = _normalize_identity(linked_raw or "")
        if not linked_norm:
            store_status = "unlinked"
            store_match = None
            errors.append(
                "local session store is not linked; expected identity cannot be verified"
            )
        elif hmac.compare_digest(linked_norm, exp_norm):
            store_status = "matched"
            store_match = True
        else:
            store_status = "mismatch"
            store_match = False
            errors.append(
                "local session store linked identity does not match expected identity"
            )

    bridge_status = "skipped"
    bridge_match: Optional[bool] = None
    bridge_account_match: Optional[bool] = None

    if check_bridge:
        status_url = f"{cfg.api_base_url.rstrip('/')}/status"
        try:
            resp = requests.get(status_url, allow_redirects=False, timeout=timeout)
            if resp.status_code != 200:
                bridge_status = "error"
                errors.append(f"bridge /api/status returned HTTP {resp.status_code}")
            else:
                body = resp.json()
                bridge_status = str(body.get("identity_status", "unknown"))
                bridge_match = body.get("identity_match")
                reported_account = str(body.get("account") or "").strip()
                if cfg.account:
                    if not reported_account:
                        bridge_account_match = False
                        errors.append(
                            f"bridge did not report expected account {cfg.account!r}"
                        )
                    elif reported_account != cfg.account:
                        bridge_account_match = False
                        errors.append(
                            f"bridge account {reported_account!r} does not match expected {cfg.account!r}"
                        )
                    else:
                        bridge_account_match = True
                elif exp_norm:
                    bridge_account_match = False
                    if not reported_account:
                        errors.append(
                            "bridge did not report an account label for expected-identity verification"
                        )
                if bridge_match is False or bridge_status == "mismatch":
                    errors.append("bridge linked identity does not match expected identity")
                elif exp_norm:
                    if not body.get("identity_configured", False):
                        errors.append(
                            "bridge does not have WHATSAPP_EXPECTED_JID configured"
                        )
                    elif bridge_match is not True or bridge_status != "matched":
                        errors.append(
                            f"bridge linked identity is not verified (status={bridge_status})"
                        )
        except (requests.RequestException, ValueError) as exc:
            bridge_status = "unreachable"
            errors.append(f"bridge status check failed: {exc}")

    return {
        "ok": len(errors) == 0,
        "account": cfg.account,
        "store_identity_status": store_status,
        "store_identity_match": store_match,
        "bridge_identity_status": bridge_status,
        "bridge_identity_match": bridge_match,
        "bridge_account_match": bridge_account_match,
        "errors": errors,
    }


def _effective_runtime_config() -> AccountConfig:
    env = dict(os.environ)
    if MESSAGES_DB_PATH != ACCOUNT_CONFIG.messages_db_path:
        env["WHATSAPP_MESSAGES_DB_PATH"] = MESSAGES_DB_PATH
        env.pop("WHATSAPP_STORE_DIR", None)
        env.pop("WHATSAPP_SESSION_DB_PATH", None)
    if WHATSAPP_API_BASE_URL != ACCOUNT_CONFIG.api_base_url:
        env["WHATSAPP_API_BASE_URL"] = WHATSAPP_API_BASE_URL
    if "WHATSAPP_ACCOUNT" not in env and WHATSAPP_ACCOUNT:
        env["WHATSAPP_ACCOUNT"] = WHATSAPP_ACCOUNT
    if "WHATSAPP_EXPECTED_JID" not in env and WHATSAPP_EXPECTED_JID:
        env["WHATSAPP_EXPECTED_JID"] = WHATSAPP_EXPECTED_JID
    if (
        "WHATSAPP_MEDIA_STAGING_DIR" not in env
        and WHATSAPP_MEDIA_STAGING_DIR != ACCOUNT_CONFIG.media_staging_dir
    ):
        env["WHATSAPP_MEDIA_STAGING_DIR"] = WHATSAPP_MEDIA_STAGING_DIR
    return load_account_config(env)


def _verify_bridge_account_guard() -> Tuple[bool, str]:
    """When WHATSAPP_ACCOUNT, WHATSAPP_EXPECTED_JID, or conflicting store paths
    are configured, enforce the full account binding check before mutating or
    downloading."""
    cfg = _effective_runtime_config()
    if not (cfg.account or cfg.expected_identity or cfg.config_errors):
        return True, ""

    result = verify_account_binding(cfg, check_bridge=True, timeout=5.0)
    if not result["ok"]:
        return (
            False,
            "Bridge account/identity verification failed: "
            + "; ".join(result["errors"]),
        )
    return True, ""


def _is_path_strictly_inside(target: str, root: str) -> bool:
    try:
        rel = os.path.relpath(target, root)
    except ValueError:
        return False
    if rel in (".", "..") or os.path.isabs(rel):
        return False
    return not rel.startswith(".." + os.sep)


def _validate_staged_media_path(
    media_path: str, staging_dir: Optional[str] = None
) -> Tuple[bool, str, str]:
    """Confirm media_path is an absolute regular file inside the configured
    staging directory (with no '..' segments or escaping symlinks)."""
    if not media_path or not media_path.strip() or "\x00" in media_path:
        return False, "", "media_path is outside allowed staging directory"
    if not os.path.isabs(media_path):
        return False, "", "media_path is outside allowed staging directory"
    if ".." in media_path.replace("\\", "/").split("/"):
        return False, "", "media_path is outside allowed staging directory"

    raw_staging = (
        staging_dir
        if staging_dir is not None
        else _effective_runtime_config().media_staging_dir
    )
    if not raw_staging or not raw_staging.strip():
        return False, "", "media_path is outside allowed staging directory"
    abs_root = os.path.abspath(raw_staging)
    if not os.path.isdir(abs_root):
        return False, "", "media_path is outside allowed staging directory"
    real_root = os.path.realpath(abs_root)
    if not os.path.isdir(real_root):
        return False, "", "media_path is outside allowed staging directory"

    norm_target = os.path.normpath(media_path)
    if not (
        _is_path_strictly_inside(norm_target, abs_root)
        or _is_path_strictly_inside(norm_target, real_root)
    ):
        return False, "", "media_path is outside allowed staging directory"

    if os.path.islink(norm_target) and not os.path.exists(norm_target):
        return False, "", "media_path is outside allowed staging directory"
    real_target = os.path.realpath(norm_target)
    if not _is_path_strictly_inside(real_target, real_root):
        return False, "", "media_path is outside allowed staging directory"
    if not os.path.isfile(real_target):
        return False, "", f"Media file not found: {media_path}"
    return True, real_root, ""


def _bridge_headers() -> dict:
    """X-Bridge-Token for the bridge's mutating endpoints. Token comes from
    BRIDGE_TOKEN in the env or the 0600 bridge.env file; never logged."""
    token = os.environ.get("BRIDGE_TOKEN", "").strip()
    if not token:
        try:
            with open(BRIDGE_ENV_PATH, encoding="utf-8") as fh:
                for line in fh:
                    line = line.strip()
                    if line.startswith("BRIDGE_TOKEN="):
                        token = line.split("=", 1)[1].strip().strip("\"'")
                        break
        except OSError:
            token = ""
    return {"X-Bridge-Token": token} if token else {}

@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: List[Message]
    after: List[Message]

def get_sender_name(sender_jid: str) -> str:
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()
        locked_jids = _get_locked_chat_jids(conn)
        lock_sql, lock_params = _locked_clause("", locked_jids)
        
        # First try matching by exact JID (excluding locked chats and aliases)
        cursor.execute(f"""
            SELECT name
            FROM chats
            WHERE jid = ? AND {lock_sql}
            LIMIT 1
        """, (sender_jid, *lock_params))
        
        result = cursor.fetchone()
        
        # If no result, try looking for the number within unlocked JIDs
        if not result:
            # Extract the phone number part if it's a JID
            if '@' in sender_jid:
                phone_part = sender_jid.split('@')[0]
            else:
                phone_part = sender_jid
                
            cursor.execute(f"""
                SELECT name
                FROM chats
                WHERE jid LIKE ? AND {lock_sql}
                LIMIT 1
            """, (f"%{phone_part}%", *lock_params))
            
            result = cursor.fetchone()
        
        if result and result[0]:
            return result[0]
        else:
            return sender_jid
        
    except sqlite3.Error as e:
        print(f"Database error while getting sender name: {e}")
        return sender_jid
    finally:
        if 'conn' in locals():
            conn.close()

def format_message(message: Message, show_chat_info: bool = True) -> None:
    """Print a single message with consistent formatting."""
    output = ""
    
    if show_chat_info and message.chat_name:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] Chat: {message.chat_name} "
    else:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "
        
    content_prefix = ""
    if hasattr(message, 'media_type') and message.media_type:
        content_prefix = f"[{message.media_type} - Message ID: {message.id} - Chat JID: {message.chat_jid}] "
    
    try:
        sender_name = get_sender_name(message.sender) if not message.is_from_me else "Me"
        output += f"From: {sender_name}: {content_prefix}{message.content}\n"
    except Exception as e:
        print(f"Error formatting message: {e}")
    return output

def format_messages_list(messages: List[Message], show_chat_info: bool = True) -> None:
    output = ""
    if not messages:
        output += "No messages to display."
        return output
    
    for message in messages:
        output += format_message(message, show_chat_info)
    return output

def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> List[Message]:
    """Get messages matching the specified criteria with optional context."""
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()
        
        # Build base query
        query_parts = ["SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type FROM messages"]
        query_parts.append("JOIN chats ON messages.chat_jid = chats.jid")
        # Only filter locked chats for broad queries, not when a specific chat is requested
        where_clauses = []
        params = []
        if not chat_jid:
            locked_jids = _get_locked_chat_jids(conn)
            lock_sql, lock_params = _locked_clause("chats", locked_jids)
            where_clauses.append(lock_sql)
            params.extend(lock_params)

        # Add filters
        if after:
            try:
                after = datetime.fromisoformat(after)
            except ValueError:
                raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp > ?")
            params.append(after)

        if before:
            try:
                before = datetime.fromisoformat(before)
            except ValueError:
                raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp < ?")
            params.append(before)

        if sender_phone_number:
            where_clauses.append("messages.sender = ?")
            params.append(sender_phone_number)
            
        if chat_jid:
            where_clauses.append("messages.chat_jid = ?")
            params.append(chat_jid)
            
        if query:
            where_clauses.append("LOWER(messages.content) LIKE LOWER(?)")
            params.append(f"%{query}%")
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add pagination
        offset = page * limit
        query_parts.append("ORDER BY messages.timestamp DESC")
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        messages = cursor.fetchall()
        
        result = []
        for msg in messages:
            message = Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            )
            result.append(message)
            
        if include_context and result:
            # Add context for each message, always scoped to the message's own chat_jid
            messages_with_context = []
            for msg in result:
                context = _get_message_context(
                    msg.id,
                    context_before,
                    context_after,
                    allow_locked=bool(chat_jid) and msg.chat_jid == chat_jid,
                    chat_jid=msg.chat_jid,
                )
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)
            
            return format_messages_list(messages_with_context, show_chat_info=True)
            
        # Format and display messages without context
        return format_messages_list(result, show_chat_info=True)    
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def _get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5,
    allow_locked: bool = False,
    chat_jid: Optional[str] = None,
) -> MessageContext:
    """Get context around a specific message, excluding locked chats unless
    explicitly permitted for single-chat list_messages(chat_jid=...)."""
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()

        permit_locked = allow_locked and chat_jid is not None
        lock_sql = ""
        lock_params: List[str] = []
        if not permit_locked:
            locked_jids = _get_locked_chat_jids(conn)
            clause, lock_params = _locked_clause("chats", locked_jids)
            lock_sql = f" AND {clause}"

        target_where = ["messages.id = ?"]
        target_params: List[object] = [message_id]
        if chat_jid is not None:
            target_where.append("messages.chat_jid = ?")
            target_params.append(chat_jid)
        target_sql = " AND ".join(target_where) + lock_sql
        target_params.extend(lock_params)

        # Get the target message first
        cursor.execute(f"""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE {target_sql}
        """, tuple(target_params))
        msg_data = cursor.fetchone()
        
        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")
            
        target_message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[8]
        )
        
        # Get messages before
        cursor.execute(f"""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp < ?{lock_sql}
            ORDER BY messages.timestamp DESC
            LIMIT ?
        """, (msg_data[7], msg_data[0], *lock_params, before))
        
        before_messages = []
        for msg in cursor.fetchall():
            before_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))
        
        # Get messages after
        cursor.execute(f"""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp > ?{lock_sql}
            ORDER BY messages.timestamp ASC
            LIMIT ?
        """, (msg_data[7], msg_data[0], *lock_params, after))
        
        after_messages = []
        for msg in cursor.fetchall():
            after_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))
        
        return MessageContext(
            message=target_message,
            before=before_messages,
            after=after_messages
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> MessageContext:
    """Get context around a specific message (excludes locked chats)."""
    return _get_message_context(message_id, before, after, allow_locked=False)


def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Chat]:
    """Get chats matching the specified criteria."""
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()
        
        # Build base query
        query_parts = ["""
            SELECT 
                chats.jid,
                chats.name,
                chats.last_message_time,
                messages.content as last_message,
                messages.sender as last_sender,
                messages.is_from_me as last_is_from_me
            FROM chats
        """]
        
        if include_last_message:
            query_parts.append("""
                LEFT JOIN messages ON chats.jid = messages.chat_jid 
                AND chats.last_message_time = messages.timestamp
            """)
            
        locked_jids = _get_locked_chat_jids(conn)
        lock_sql, lock_params = _locked_clause("chats", locked_jids)
        where_clauses = [lock_sql]
        params = list(lock_params)

        if query:
            where_clauses.append("(LOWER(chats.name) LIKE LOWER(?) OR chats.jid LIKE ?)")
            params.extend([f"%{query}%", f"%{query}%"])

        query_parts.append("WHERE " + " AND ".join(where_clauses))

        # Add sorting
        order_by = "chats.last_message_time DESC" if sort_by == "last_active" else "chats.name"
        query_parts.append(f"ORDER BY {order_by}")
        
        # Add pagination
        offset = (page ) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def search_contacts(query: str) -> List[Contact]:
    """Search contacts by name or phone number."""
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()
        
        # Split query into characters to support partial matching
        search_pattern = '%' +query + '%'
        locked_jids = _get_locked_chat_jids(conn)
        lock_sql, lock_params = _locked_clause("", locked_jids)
        
        cursor.execute(f"""
            SELECT DISTINCT 
                jid,
                name
            FROM chats
            WHERE
                (LOWER(name) LIKE LOWER(?) OR LOWER(jid) LIKE LOWER(?))
                AND jid NOT LIKE '%@g.us'
                AND {lock_sql}
            ORDER BY name, jid
            LIMIT 50
        """, (search_pattern, search_pattern, *lock_params))
        
        contacts = cursor.fetchall()
        
        result = []
        for contact_data in contacts:
            contact = Contact(
                phone_number=contact_data[0].split('@')[0],
                name=contact_data[1],
                jid=contact_data[0]
            )
            result.append(contact)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all chats involving the contact.
    
    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()
        
        locked_jids = _get_locked_chat_jids(conn)
        lock_sql, lock_params = _locked_clause("c", locked_jids)
        cursor.execute(f"""
            SELECT DISTINCT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            JOIN messages m ON c.jid = m.chat_jid
            WHERE (m.sender = ? OR c.jid = ?) AND {lock_sql}
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """, (jid, jid, *lock_params, limit, page * limit))
        
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_last_interaction(jid: str) -> str:
    """Get most recent message involving the contact."""
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()
        
        locked_jids = _get_locked_chat_jids(conn)
        lock_sql, lock_params = _locked_clause("c", locked_jids)
        cursor.execute(f"""
            SELECT 
                m.timestamp,
                m.sender,
                c.name,
                m.content,
                m.is_from_me,
                c.jid,
                m.id,
                m.media_type
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE (m.sender = ? OR c.jid = ?) AND {lock_sql}
            ORDER BY m.timestamp DESC
            LIMIT 1
        """, (jid, jid, *lock_params))
        
        msg_data = cursor.fetchone()
        
        if not msg_data:
            return None
            
        message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[7]
        )
        
        return format_message(message)
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID."""
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()
        
        query = """
            SELECT 
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
        """
        
        if include_last_message:
            query += """
                LEFT JOIN messages m ON c.jid = m.chat_jid 
                AND c.last_message_time = m.timestamp
            """
            
        locked_jids = _get_locked_chat_jids(conn)
        lock_sql, lock_params = _locked_clause("c", locked_jids)
        query += f" WHERE c.jid = ? AND {lock_sql}"
        
        cursor.execute(query, (chat_jid, *lock_params))
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by sender phone number."""
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()
        
        locked_jids = _get_locked_chat_jids(conn)
        lock_sql, lock_params = _locked_clause("c", locked_jids)
        cursor.execute(f"""
            SELECT 
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON c.jid = m.chat_jid 
                AND c.last_message_time = m.timestamp
            WHERE c.jid LIKE ? AND c.jid NOT LIKE '%@g.us' AND {lock_sql}
            LIMIT 1
        """, (f"%{sender_phone_number}%", *lock_params))
        
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()

def get_chats_with_context(
    limit: int = 30,
    context_messages: int = 5,
    since: Optional[str] = None,
    only_incoming: bool = False,
    include_groups: bool = True,
    group_require_my_activity: bool = True,
    group_activity_days: int = 7
) -> List[dict]:
    """Get chats with their recent context messages in a single efficient query.

    Args:
        limit: Maximum number of chats to return (default 30)
        context_messages: Number of recent messages per chat (default 5)
        since: Optional ISO-8601 date cutoff for chat last_message_time
        only_incoming: If True, only chats where last message is NOT from me
        include_groups: Whether to include group chats (default True)
        group_require_my_activity: For groups, require recent activity from me (default True)
        group_activity_days: Lookback window in days for group activity check (default 7)
    """
    try:
        conn = _connect_readonly()
        cursor = conn.cursor()

        # Build WHERE conditions for filtered_chats CTE
        locked_jids = _get_locked_chat_jids(conn)
        lock_sql, lock_params = _locked_clause("c", locked_jids)
        chat_conditions = [lock_sql]
        params = list(lock_params)

        if since:
            chat_conditions.append("c.last_message_time >= ?")
            params.append(since)

        if only_incoming:
            chat_conditions.append("last_msg.is_from_me = 0")

        if not include_groups:
            chat_conditions.append("c.jid NOT LIKE '%@g.us'")

        chat_where = " AND ".join(chat_conditions)

        # Build optional group activity subquery
        group_activity_join = ""
        group_activity_condition = ""
        if include_groups and group_require_my_activity:
            group_activity_join = f"""
                LEFT JOIN (
                    SELECT DISTINCT chat_jid
                    FROM messages
                    WHERE is_from_me = 1
                      AND timestamp >= datetime('now', '-{int(group_activity_days)} days')
                ) my_activity ON c.jid = my_activity.chat_jid
            """
            group_activity_condition = """
                AND (c.jid NOT LIKE '%@g.us' OR my_activity.chat_jid IS NOT NULL)
            """

        query = f"""
            WITH last_msg AS (
                SELECT
                    m.chat_jid,
                    m.content,
                    m.sender,
                    m.is_from_me,
                    ROW_NUMBER() OVER (
                        PARTITION BY m.chat_jid
                        ORDER BY m.timestamp DESC, m.id DESC
                    ) AS rn
                FROM messages m
                INNER JOIN chats c ON c.jid = m.chat_jid
                    AND c.last_message_time = m.timestamp
            ),
            filtered_chats AS (
                SELECT
                    c.jid,
                    c.name,
                    c.last_message_time,
                    last_msg.content AS last_message,
                    last_msg.sender AS last_sender,
                    last_msg.is_from_me AS last_is_from_me
                FROM chats c
                LEFT JOIN last_msg ON c.jid = last_msg.chat_jid AND last_msg.rn = 1
                {group_activity_join}
                WHERE {chat_where}
                {group_activity_condition}
                ORDER BY c.last_message_time DESC
                LIMIT ?
            ),
            ranked_messages AS (
                SELECT
                    m.chat_jid,
                    m.timestamp,
                    m.sender,
                    m.content,
                    m.is_from_me,
                    m.id,
                    m.media_type,
                    ROW_NUMBER() OVER (
                        PARTITION BY m.chat_jid
                        ORDER BY m.timestamp DESC, m.id DESC
                    ) AS rn
                FROM messages m
                INNER JOIN filtered_chats fc ON m.chat_jid = fc.jid
            )
            SELECT
                fc.jid,
                fc.name,
                fc.last_message_time,
                fc.last_message,
                fc.last_sender,
                fc.last_is_from_me,
                rm.timestamp AS msg_timestamp,
                rm.sender AS msg_sender,
                rm.content AS msg_content,
                rm.is_from_me AS msg_is_from_me,
                rm.id AS msg_id,
                rm.media_type AS msg_media_type
            FROM filtered_chats fc
            LEFT JOIN ranked_messages rm ON fc.jid = rm.chat_jid AND rm.rn <= ?
            ORDER BY fc.last_message_time DESC, fc.jid, rm.timestamp ASC, rm.id ASC
        """
        params.extend([limit, context_messages])

        cursor.execute(query, tuple(params))
        rows = cursor.fetchall()

        # Group results by chat
        chats_dict = {}
        for row in rows:
            jid = row[0]
            if jid not in chats_dict:
                chats_dict[jid] = {
                    "jid": jid,
                    "name": row[1],
                    "last_message_time": row[2],
                    "last_message": row[3],
                    "last_sender": row[4],
                    "last_is_from_me": row[5],
                    "is_group": jid.endswith("@g.us"),
                    "messages": []
                }
            # Add context message if present
            if row[6] is not None:
                sender_name = get_sender_name(row[7]) if not row[9] else "Me"
                chats_dict[jid]["messages"].append({
                    "timestamp": row[6],
                    "sender": row[7],
                    "sender_name": sender_name,
                    "content": row[8],
                    "is_from_me": row[9],
                    "id": row[10],
                    "media_type": row[11]
                })

        return list(chats_dict.values())

    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def send_message(recipient: str, message: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"

        ok, guard_err = _verify_bridge_account_guard()
        if not ok:
            return False, guard_err

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "message": message,
        }
        
        response = requests.post(url, json=payload, headers=_bridge_headers(), allow_redirects=False)
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_file(recipient: str, media_path: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"
        
        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"

        ok, guard_err = _verify_bridge_account_guard()
        if not ok:
            return False, guard_err

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }
        
        response = requests.post(url, json=payload, headers=_bridge_headers(), allow_redirects=False)
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    converted_path: Optional[str] = None
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"

        staged_ok, real_staging_dir, stage_err = _validate_staged_media_path(media_path)
        if not staged_ok:
            return False, stage_err

        ok, guard_err = _verify_bridge_account_guard()
        if not ok:
            return False, guard_err

        send_path = media_path
        if not media_path.endswith(".ogg"):
            try:
                converted_path = audio.convert_to_opus_ogg_temp(
                    media_path, output_dir=real_staging_dir
                )
                send_path = converted_path
            except Exception as e:
                return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": send_path
        }
        
        response = requests.post(url, json=payload, headers=_bridge_headers(), allow_redirects=False)
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"
    finally:
        if converted_path and os.path.exists(converted_path):
            try:
                os.unlink(converted_path)
            except OSError:
                pass

def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    """Download media from a message and return the local file path.
    
    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
    
    Returns:
        The local file path if download was successful, None otherwise
    """
    try:
        ok, guard_err = _verify_bridge_account_guard()
        if not ok:
            print(f"Download refused: {guard_err}")
            return None

        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }
        
        response = requests.post(url, json=payload, headers=_bridge_headers(), allow_redirects=False)
        
        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                path = result.get("path")
                print(f"Media downloaded successfully: {path}")
                return path
            else:
                print(f"Download failed: {result.get('message', 'Unknown error')}")
                return None
        else:
            print(f"Error: HTTP {response.status_code} - {response.text}")
            return None
            
    except requests.RequestException as e:
        print(f"Request error: {str(e)}")
        return None
    except json.JSONDecodeError:
        print(f"Error parsing response: {response.text}")
        return None
    except Exception as e:
        print(f"Unexpected error: {str(e)}")
        return None
