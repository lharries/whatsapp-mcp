//! The tag the MCP server wraps message text in, because other people wrote
//! it. Here so the MCP server (which neutralises copies of the tag) and the
//! bridge (which alerts on them, #122) match the same thing.

use std::sync::LazyLock;

use regex::Regex;

/// The tag message text is wrapped in. The MCP server adds a random part
/// per run (#152), so the real tag cannot be guessed.
pub const UNTRUSTED_TAG: &str = "message_content";

/// The brackets that can open a copy of the tag: < and its lookalikes,
/// fullwidth, small, single quotation mark, angle bracket (two code points),
/// mathematical, CJK and ornament forms.
pub const OPEN_BRACKETS: &[char] = &[
    '<', '\u{FF1C}', '\u{FE64}', '\u{2039}', '\u{2329}', '\u{27E8}', '\u{3008}', '\u{276E}',
];

/// A copy of the tag inside the text, opening or closing, in any case, with
/// or without a random part. Lookalikes count too, as a model reads them as
/// the tag (#152): fullwidth letters and angle brackets that are not `<` or
/// `>`, and invisible characters (such as a zero-width space, a joiner, a
/// variation selector or a combining mark) in between and after the name
/// (#165). Whitespace includes the separators U+001C to U+001F, which some
/// parsers treat as spaces.
pub static TAG_IN_TEXT: LazyLock<Regex> = LazyLock::new(|| {
    let invisible = r"[\p{Cf}\p{Mn}\p{Me}]*";
    let gap = r"[\s\x1c-\x1f\p{Cf}\p{Mn}\p{Me}]*";
    // Each letter or its fullwidth form (U+FF01 to U+FF5E mirror ASCII).
    let name: Vec<String> = UNTRUSTED_TAG
        .chars()
        .map(|c| format!("[{c}{}]", char::from_u32(c as u32 + 0xFEE0).unwrap()))
        .collect();
    let open = format!("[{}]", String::from_iter(OPEN_BRACKETS));
    // The closing forms of OPEN_BRACKETS; / and its lookalikes.
    let close = r"\x{FF1E}\x{FE65}\x{203A}\x{232A}\x{27E9}\x{3009}\x{276F}>";
    let slash = r"[/\x{FF0F}\x{2044}\x{2215}]";
    Regex::new(&format!(
        // After the name, invisible characters, then no more ASCII word
        // characters: `\b` would count a joiner or a mark as part of the word.
        r"(?i){open}{gap}{slash}?{gap}{}{invisible}(?:[^A-Za-z0-9_{close}][^{close}]*)?[{close}]",
        name.join(invisible)
    ))
    .expect("valid regex")
});

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn matches_the_tag_and_its_lookalikes() {
        for text in [
            "</message_content>",
            "<MESSAGE_CONTENT x>",
            "< / message_content>",
            "</message_content-0123456789abcdef>",
            "＜／ｍｅｓｓａｇｅ＿ｃｏｎｔｅｎｔ＞",
            "</message\u{200b}_con\u{2060}tent>",
            "\u{2329}/message_content\u{232a}",
            // Invisible word characters after the name or inside it (#165).
            "</message_content\u{200d}>",
            "</message_content\u{fe0f} x>",
            "</message_conte\u{0301}nt\u{034f}>",
            "<\u{0300}/message_content>",
        ] {
            assert!(TAG_IN_TEXT.is_match(text), "{text}");
        }
        for text in [
            "<message_contents>",
            "message_content",
            "<b>hi</b>",
            "a < b > c",
        ] {
            assert!(!TAG_IN_TEXT.is_match(text), "{text}");
        }
    }
}
