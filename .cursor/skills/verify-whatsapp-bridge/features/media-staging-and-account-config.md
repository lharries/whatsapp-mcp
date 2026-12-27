# Media staging, pairing QR, and account configuration

Outbound `media_path` on `/api/send` is confined to an allowed staging directory, pairing QR files (`last-qr.txt`) are written with `0600` permissions and cleaned up once paired or logged in, and each account's store, API address, and expected linked identity are explicit configuration checked without leaking phone numbers.

## Sub-features

- `media-staging-confinement`: `POST /api/send` only reads regular files inside `WHATSAPP_MEDIA_STAGING_DIR` (default `<WHATSAPP_STORE_DIR>/staging`), rejecting outside paths, `..` traversal, relative paths, and symlinks with HTTP `403` before reading any file.
- `pairing-qr-lifecycle`: `last-qr.txt` is written atomically with `0600` permissions (tightening legacy `0644` files) and deleted on pairing success, pairing exit, or already-logged-in startup.
- `account-config-and-binding`: `whatsapp.load_account_config()` resolves `WHATSAPP_ACCOUNT`, `WHATSAPP_STORE_DIR`, `WHATSAPP_MESSAGES_DB_PATH`, `WHATSAPP_API_BASE_URL`/`WHATSAPP_PORT`, `WHATSAPP_EXPECTED_JID`, and `WHATSAPP_MEDIA_STAGING_DIR` (keeping legacy defaults when unset); `verify_account_binding()` and the pre-request bridge guard detect crossed accounts without exposing phone digits.

## How to get to it (user POV)

- Callers place outbound attachments in the configured staging directory before calling `POST /api/send`.
- Operators configure `WHATSAPP_ACCOUNT` and `WHATSAPP_EXPECTED_JID` per bridge/MCP instance so `/api/status` and `verify_account_binding()` detect crossed accounts.

## Driving it with the verification harness

Preconditions: Isolated offline bridge configured with `WHATSAPP_MEDIA_STAGING_DIR="$SCRATCH/staging"`, `WHATSAPP_ACCOUNT`, and `WHATSAPP_EXPECTED_JID`, plus an isolated synthetic `alias-store` containing `whatsapp.db` (`whatsmeow_device`).

- **Staging confinement**: `POST /api/send` with an outside file, `messages.db`, `../` traversal, symlink pointing outside, or relative path -> HTTP `403` (`outside allowed staging directory`); valid file inside staging -> passes staging guard to offline check (`HTTP 500` `Not connected to WhatsApp`).
- **Account binding & guard**: `load_account_config({})` preserves legacy defaults; `verify_account_binding()` returns `ok=True, store_identity_status="matched"` when aligned and `ok=False, store_identity_status="mismatch", bridge_account_match=False` when crossed, with no phone digits in the result; `send_message()` refuses mismatched `WHATSAPP_ACCOUNT`.
- **Go unit tests**: `TestSendHandlerMediaPathStagingConfinement`, `TestPairingQRPermissionsAndLifecycle`, `TestStatusHandlerRedactsPhoneAndChecksExpectedIdentity`.

## Gotchas

- Default staging dir is `<WHATSAPP_STORE_DIR>/staging`, never `<WHATSAPP_STORE_DIR>` itself, so `messages.db`, `whatsapp.db`, and `last-qr.txt` stay outside the staging boundary.
