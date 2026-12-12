//! The tag the MCP server wraps message text in, because other people wrote
//! it. Here so the MCP server (which neutralises copies of the tag) and the
//! bridge (which alerts on them, #122) match the same thing.

use std::sync::LazyLock;

use regex::Regex;

/// The tag message text is wrapped in.
pub const UNTRUSTED_TAG: &str = "message_content";

/// A copy of the tag inside the text, opening or closing, in any case.
/// Whitespace includes the separators U+001C to U+001F, which some
/// parsers treat as spaces.
pub static TAG_IN_TEXT: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(&format!(
        r"(?i)<[\s\x1c-\x1f]*/?[\s\x1c-\x1f]*{UNTRUSTED_TAG}\b[^>]*>"
    ))
    .expect("valid regex")
});
