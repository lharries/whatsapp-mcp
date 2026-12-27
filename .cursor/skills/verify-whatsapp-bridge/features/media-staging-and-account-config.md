# Media staging, pairing QR, and account configuration

Outbound `media_path` on `/api/send` is confined to an allowed staging directory, pairing QR files (`last-qr.txt`) are written with `0600` permissions and cleaned up once paired or logged in, and each account's store, API address, and expected linked identity are explicit configuration checked without leaking phone numbers.

## Sub-features

- `media-staging-confinement`: `POST /api/send` only reads regular files inside `WHATSAPP_MEDIA_STAGING_DIR` (default `<WHATSAPP_STORE_DIR>/staging`) via `os.OpenRoot`, rejecting outside paths, `..` traversal, relative paths, escaping symlinks, and dangling symlinks with HTTP `403` before reading (symlinks resolving inside staging are allowed; nonexistent staged files return `400`; non-regular entries inside staging fail in `readStagedMediaFile`). Python `send_audio_message()` validates `media_path` against staging before invoking `ffmpeg` conversion and removes the temporary `.ogg` written inside staging.
- `pairing-qr-lifecycle`: `last-qr.txt` is written atomically with `0600` permissions (tightening legacy `0644` files) and deleted on pairing success, pairing exit/cancel, or already-logged-in startup.
- `account-config-and-binding`: `whatsapp.load_account_config()` resolves `WHATSAPP_ACCOUNT`, `WHATSAPP_STORE_DIR`, `WHATSAPP_MESSAGES_DB_PATH`, `WHATSAPP_SESSION_DB_PATH`, `WHATSAPP_API_BASE_URL`/`WHATSAPP_PORT`, `WHATSAPP_EXPECTED_JID`, `WHATSAPP_BRIDGE_ENV`, and `WHATSAPP_MEDIA_STAGING_DIR` (keeping legacy defaults when unset and recording conflicting store/messages/session dirs in `config_errors`); `verify_account_binding()` (requiring `WHATSAPP_ACCOUNT` whenever `WHATSAPP_EXPECTED_JID` is set) and the pre-request bridge guard on `send_message()`, `send_file()`, `send_audio_message()`, and `download_media()` detect crossed accounts without exposing phone digits.

## How to get to it (user POV)

- Callers place outbound attachments in the configured staging directory before calling `POST /api/send`.
- Operators configure `WHATSAPP_ACCOUNT` and `WHATSAPP_EXPECTED_JID` per bridge/MCP instance so `/api/status` and `verify_account_binding()` detect crossed accounts.

## Driving it with the verification harness

Preconditions: Isolated offline bridge configured with `WHATSAPP_MEDIA_STAGING_DIR="$SCRATCH/staging"`, `WHATSAPP_ACCOUNT`, and `WHATSAPP_EXPECTED_JID`, plus an isolated synthetic `alias-store` containing `whatsapp.db` (`whatsmeow_device`).

- **Staging confinement**: `POST /api/send` with an outside file, `messages.db`, `../` traversal, symlink pointing outside, or relative path -> HTTP `403` (`outside allowed staging directory`); valid file inside staging -> passes staging guard to offline check (`HTTP 500` `Not connected to WhatsApp`). `send_audio_message()` rejects outside/traversal/escaping-symlink audio before `ffmpeg` conversion and cleans up the temporary `.ogg` written inside staging.
- **Account binding & guard**: `load_account_config({})` preserves legacy defaults; conflicting `WHATSAPP_STORE_DIR`/`WHATSAPP_MESSAGES_DB_PATH`/`WHATSAPP_SESSION_DB_PATH` overrides fail closed; offline unlinked bridge with `WHATSAPP_EXPECTED_JID` fails binding (`store_identity_status="matched"`, `bridge_identity_status="unlinked"`); mocked matched `/api/status` passes (`ok=True, store_identity_status="matched"`); crossed bridge fails (`bridge_account_match=False`, including when `WHATSAPP_ACCOUNT` is omitted alongside `WHATSAPP_EXPECTED_JID`); crossed local store fails (`store_identity_status="mismatch"`); no phone digits appear in results; `send_message()` guard refuses mismatched `WHATSAPP_ACCOUNT`, conflicting store dirs, and local identity mismatch.
- **Go unit tests**: `TestSendHandlerMediaPathStagingConfinement`, `TestPairingQRPermissionsAndLifecycle`, `TestStatusHandlerRedactsPhoneAndChecksExpectedIdentity`.

## Gotchas

- Default staging dir is `<WHATSAPP_STORE_DIR>/staging`, never `<WHATSAPP_STORE_DIR>` itself, so `messages.db`, `whatsapp.db`, and `last-qr.txt` stay outside the staging boundary.
