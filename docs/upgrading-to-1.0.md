# Upgrading to 1.0

In 1.0 the Go bridge in `whatsapp-bridge/` is replaced by `whatsapp-mcp bridge`, part of the same program as the MCP server. This guide moves an existing setup over. It takes a few minutes, and you link WhatsApp again once.

Coming from the Python MCP server (before 0.9)? Do [Upgrading from the Python MCP server](#upgrading-from-the-python-mcp-server) first, then this guide.

## Upgrading from the Python MCP server

Before version 0.9, the MCP server was a Python program run with `uv`. From 0.9 it is `whatsapp-mcp serve`, with the same tools and the same configuration. In your MCP client's configuration, replace `"command"` and `"args"` with the ones in step 5 of the [README](../README.md#steps), keep the `env` block if you have one, and restart the client. Then follow the rest of this guide for the bridge.

A few error messages are clearer than in the Python server; see [Behaviour that improves](archive/rust-1.0/interface.md#5-behaviour-that-improves-in-10).

## What stays

- **Your message history.** `messages.db` is kept and used as it is. The Rust bridge applies the same schema and migrations as the Go bridge.
- **Your configuration.** The same configuration file (`~/.config/whatsapp-mcp/config.yaml`) and the same environment variables, with the same rules. The bridge token, the media folder and the send allowlist work as before.
- **Your MCP client's configuration**, if you already run `whatsapp-mcp serve` (0.9). The local API between `serve` and the bridge is the same.

## What changes

- **Nothing is sent until you turn on full control.** In 1.0 the model can read and search, but sending is off unless you set `full_control: yes` (or `WHATSAPP_FULL_CONTROL=1`). If you used `read_only: no` before, that still turns sending on, with a warning to rename it; `read_only: yes` can go. See [Full control (sending)](../README.md#full-control-sending).
- **You link WhatsApp again, once.** The Rust bridge keeps its session in its own format, in `store/session.db`. The Go bridge's link (`store/whatsapp.db`) cannot be carried over. After linking, WhatsApp sends the recent history again. Messages already in `messages.db` are replaced by the same message, not added twice.
- **Build requirements.** Go is no longer needed. Building needs Rust (`rustup`) and a C compiler; or download a release binary. FFmpeg is still needed to convert audio to voice messages.
- **No `sqlite_fts5` tag.** Full-text search is always built in.
- **Logs go to stderr** by default, with a time, a level and a source on every line. Set `log_output` to send them to a file or syslog; see [Logs](../README.md#logs).
- **Contact names** come from `messages.db`, which the Rust bridge fills. `serve` still reads the Go bridge's `whatsapp.db` for names when it is there.
- **Time of sent messages:** the local time of sending, instead of WhatsApp's server time. The two differ by the time a send takes.

## Steps

1. **Stop the Go bridge.** Both bridges use port 8080 and the same `messages.db`; only one may run at a time. Stop it in its terminal (Ctrl-C). If you set it up as a service yourself (launchd, systemd, a scheduled task), stop and remove that service, or it starts the Go bridge again at the next login.

2. **Back up the store folder.** Copy `whatsapp-bridge/store` (or the folder you use) somewhere safe. It holds `messages.db` with your history.

   ```bash
   cp -Rp whatsapp-bridge/store ~/whatsapp-store-backup
   ```

3. **Get the 1.0 program.** Either download it for your platform from the [releases page](https://github.com/erwinvaneijk/whatsapp-mcp/releases) and check it against `SHA256SUMS`:

   ```bash
   shasum -a 256 -c SHA256SUMS --ignore-missing
   chmod +x whatsapp-mcp-*
   ```

   On Linux, `sha256sum -c SHA256SUMS --ignore-missing` does the same.

   Or pull the new version and build it with `cargo build --release`, which makes `target/release/whatsapp-mcp`.

   If your MCP client points at a binary path, put the new program at that path, or update the path in the client's configuration.

4. **Set the store folder and link WhatsApp again.** Add `store_dir` to the configuration file, with the absolute path of your existing store folder (such as `store_dir: ~/src/whatsapp-mcp/whatsapp-bridge/store`); every command then uses it, and you can leave `--store` out of your MCP client's configuration. Then, in a terminal:

   ```bash
   whatsapp-mcp link
   ```

   It shows a QR code. On your phone open WhatsApp > Linked devices > Link a device, and scan it. To link with a code instead, set `pair_phone` (or `WHATSAPP_PAIR_PHONE`) to your number with country code; it then prints an 8-character code to enter under Link with phone number instead. `link` stops by itself once the history sync is in.

5. **Run the bridge.** On macOS and Linux, as a service that starts when you log in:

   ```bash
   whatsapp-mcp service install
   ```

   The service reads only the configuration file, so move settings you kept in environment variables (such as the bridge token) into it. Or run `whatsapp-mcp bridge` in a terminal, as you did the Go bridge. See [Run the bridge](../README.md#steps) for details and Windows.

6. **Remove the old link.** Your phone now lists two linked devices. Log out the older one, which was the Go bridge, under Linked devices.

7. **Restart your MCP client** and try a tool, such as `list_chats`.

## Going back

The Rust bridge does not touch `whatsapp.db`, so the Go bridge can still run on the same store folder. Stop `whatsapp-mcp bridge` (`whatsapp-mcp service uninstall` if it runs as a service), check out `v0.9.0` and start the Go bridge as before. If you removed its link in step 6, it asks you to link again. Messages received by the Rust bridge stay in `messages.db`.

If something is wrong with `messages.db`, stop the bridge and put back the backup from step 2.
