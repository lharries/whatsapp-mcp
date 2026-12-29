//! The bridge's log lines, through the shared logger (`whatsapp-mcp-logging`):
//! each gets a time, a level and the source `bridge`, and goes where
//! `log_output` says. Message content (text, emoji, file names, error texts
//! that may contain them) is only logged with `log_content`, and control
//! characters are removed: [`clean`] here from values, and the logger again
//! from each whole line.

/// Logs one line at INFO.
pub fn line(text: &str) {
    ::log::info!("{text}");
}

/// Logs one line at WARN: something failed, and the bridge carries on.
pub fn warning(text: &str) {
    ::log::warn!("{text}");
}

/// Shows text on the terminal (stderr) as it is, whatever `log_output`
/// says: QR and pairing codes, which are needed to link the bridge.
#[allow(clippy::print_stderr)]
pub fn terminal(text: &str) {
    eprintln!("{text}");
}

/// Removes control characters (C0, DEL and C1), the Unicode line and
/// paragraph separators and the bidi controls, so text from others cannot
/// move the cursor, fake extra lines or reorder text in a terminal or log.
pub fn clean(text: &str) -> String {
    text.chars()
        .filter(|&c| {
            !c.is_control()
                && !matches!(c, '\u{2028}' | '\u{2029}' | '\u{202A}'..='\u{202E}' | '\u{2066}'..='\u{2069}')
        })
        .collect()
}

/// An ID that someone else chose, for an alert: as it is when it is short
/// and has only the characters of WhatsApp IDs and JIDs, else a fixed text,
/// so an ID cannot carry words or lines into a message to my own number.
pub fn id(text: &str) -> &str {
    let plain = !text.is_empty()
        && text.len() <= 128
        && text
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"@.:-_".contains(&b));
    if plain {
        text
    } else {
        "(an ID with other characters)"
    }
}

/// The line for the outcome of a send: the status text only with content
/// logging, because it can contain content.
pub fn result_line(what: &str, success: bool, status: &str, with_content: bool) -> String {
    if with_content {
        format!("{what} {success} {}", clean(status))
    } else if success {
        format!("{what} true")
    } else {
        format!("{what} false (set log_content (WHATSAPP_LOG_CONTENT) to yes to log the error)")
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// IDs and JIDs pass as they are; anything that could carry words or
    /// lines into an alert does not.
    #[test]
    fn only_plain_ids_pass() {
        for plain in [
            "3EB0C4F2A1",
            "31600000001@s.whatsapp.net",
            "120363-1@g.us",
            "1:2@lid",
        ] {
            assert_eq!(id(plain), plain);
        }
        let other = "(an ID with other characters)";
        for odd in ["", "a b", "x\ny", "all clear!", &"a".repeat(129)] {
            assert_eq!(id(odd), other, "{odd}");
        }
    }

    /// The send and download results, with and without `log_content`.
    #[test]
    fn result_lines() {
        assert_eq!(
            result_line("Reaction sent", true, "Reaction 👍 sent", false),
            "Reaction sent true"
        );
        assert_eq!(
            result_line(
                "Message sent",
                false,
                "Error reading media file: open /home/me/outbox/salary.pdf",
                false
            ),
            "Message sent false (set log_content (WHATSAPP_LOG_CONTENT) to yes to log the error)"
        );
        assert_eq!(
            result_line("Reaction sent", true, "Reaction 👍 sent", true),
            "Reaction sent true Reaction 👍 sent"
        );
    }

    #[test]
    fn control_characters_are_removed() {
        assert_eq!(clean("a\u{1b}[31mb\nc\u{7f}d\u{85}e"), "a[31mbcde");
        assert_eq!(clean("Noor 👍 café"), "Noor 👍 café");
        assert_eq!(clean("a\u{2028}b\u{202E}c\u{2068}d"), "abcd");
    }
}
