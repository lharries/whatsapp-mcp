//! What the bridge sends and how it stores what it sent: replies and
//! mentions, media messages, voice note details, the chat a sent message is
//! stored in, and where downloads go. Plain functions, so they are tested
//! without a connection; `run` calls them around whatsapp-rust.

use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};

use jiff::{SignedDuration, ZonedDateTime};
use whatsapp_mcp_store::{NewMessage, Result as StoreResult, Writer};
use whatsapp_rust::prelude::wa;
use whatsapp_rust::prelude::wa::message::{
    AudioMessage, DocumentMessage, ExtendedTextMessage, ImageMessage, VideoMessage,
};

use crate::jid::{Jid, LID_SERVER, USER_SERVER};
use crate::{log, receive};

/// Mentions as JIDs: a leading `@` and spaces removed, a bare number taken
/// as a phone number, empty ones left out.
pub fn mention_jids(mentions: &[String]) -> Vec<String> {
    mentions
        .iter()
        .filter_map(|mention| {
            let mention = mention.trim();
            let mention = mention.strip_prefix('@').unwrap_or(mention).trim();
            if mention.is_empty() {
                None
            } else if mention.contains('@') {
                Some(mention.to_string())
            } else {
                Some(format!("{mention}@{USER_SERVER}"))
            }
        })
        .collect()
}

/// The reply and mention details of an outgoing message; `None` when there
/// are none. A reply in a group needs the original sender as participant;
/// in a direct chat it may be left out.
pub fn context_info(
    reply_to_message_id: &str,
    reply_to_sender_jid: &str,
    mentions: &[String],
) -> Option<wa::ContextInfo> {
    let mentioned = mention_jids(mentions);
    if reply_to_message_id.is_empty() && mentioned.is_empty() {
        return None;
    }
    let mut info = wa::ContextInfo::default();
    if !reply_to_message_id.is_empty() {
        info.stanza_id = Some(reply_to_message_id.to_string());
        if !reply_to_sender_jid.is_empty() {
            info.participant = Some(reply_to_sender_jid.to_string());
        }
    }
    info.mentioned_jid = mentioned;
    Some(info)
}

/// Puts the context on the media part of the message, or turns plain text
/// into an extended text message, because plain text cannot carry one.
pub fn attach_context_info(msg: &mut wa::Message, text: &str, info: Option<wa::ContextInfo>) {
    let Some(info) = info else {
        return;
    };
    macro_rules! on_part {
        ($($field:ident),*) => {
            $(
                if let Some(part) = msg.$field.as_option_mut() {
                    part.context_info = info.into();
                    return;
                }
            )*
        };
    }
    on_part!(
        extended_text_message,
        image_message,
        video_message,
        audio_message,
        document_message
    );
    let mut extended = ExtendedTextMessage::default();
    extended.text = Some(text.to_string());
    extended.context_info = info.into();
    msg.extended_text_message = extended.into();
    msg.conversation = None;
}

/// The kind of media a file is sent as.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    Image,
    Video,
    /// Sent as a voice note.
    Audio,
    Document,
}

/// The kind and MIME type of a file, from its extension. Anything that is
/// not a known image, video or Ogg file is a document; its MIME type comes
/// from the extension, because without one WhatsApp shows the document as
/// `.bin`.
pub fn media_kind(path: &Path) -> (Kind, String) {
    let ext = path
        .extension()
        .and_then(|e| e.to_str())
        .unwrap_or_default()
        .to_ascii_lowercase();
    let (kind, mime) = match ext.as_str() {
        "jpg" | "jpeg" => (Kind::Image, "image/jpeg"),
        "png" => (Kind::Image, "image/png"),
        "gif" => (Kind::Image, "image/gif"),
        "webp" => (Kind::Image, "image/webp"),
        "ogg" => (Kind::Audio, "audio/ogg; codecs=opus"),
        "mp4" => (Kind::Video, "video/mp4"),
        "avi" => (Kind::Video, "video/avi"),
        "mov" => (Kind::Video, "video/quicktime"),
        _ => {
            let mime = mime_guess::from_ext(&ext)
                .first_raw()
                .unwrap_or("application/octet-stream");
            return (Kind::Document, mime.to_string());
        }
    };
    (kind, mime.to_string())
}

/// What an upload returned, as the message needs it.
#[derive(Debug, Clone, Default)]
pub struct Uploaded {
    pub url: String,
    pub direct_path: String,
    pub media_key: Vec<u8>,
    pub file_sha256: Vec<u8>,
    pub file_enc_sha256: Vec<u8>,
    pub file_length: u64,
    pub media_key_timestamp: i64,
    pub streaming_sidecar: Option<Vec<u8>>,
}

/// A voice note's length and waveform.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Voice {
    pub seconds: u32,
    pub waveform: Vec<u8>,
}

/// The message for an uploaded file. `caption` is the message text; a
/// voice note has none (WhatsApp shows no caption on one). `file_name` is a
/// document's name.
pub fn media_message(
    kind: Kind,
    mime: &str,
    upload: &Uploaded,
    caption: &str,
    file_name: &str,
    voice: Option<Voice>,
) -> wa::Message {
    macro_rules! fill {
        ($part:expr) => {{
            let mut part = $part;
            part.mimetype = Some(mime.to_string());
            part.url = Some(upload.url.clone());
            part.direct_path = Some(upload.direct_path.clone());
            part.media_key = Some(upload.media_key.clone());
            part.file_sha256 = Some(upload.file_sha256.clone());
            part.file_enc_sha256 = Some(upload.file_enc_sha256.clone());
            part.file_length = Some(upload.file_length);
            part.media_key_timestamp = Some(upload.media_key_timestamp);
            part
        }};
    }
    let mut msg = wa::Message::default();
    match kind {
        Kind::Image => {
            let mut part = fill!(ImageMessage::default());
            part.caption = Some(caption.to_string());
            msg.image_message = part.into();
        }
        Kind::Video => {
            let mut part = fill!(VideoMessage::default());
            part.caption = Some(caption.to_string());
            part.streaming_sidecar = upload.streaming_sidecar.clone();
            msg.video_message = part.into();
        }
        Kind::Audio => {
            let mut part = fill!(AudioMessage::default());
            let voice = voice.unwrap_or(Voice {
                seconds: 30,
                waveform: Vec::new(),
            });
            part.seconds = Some(voice.seconds);
            part.ptt = Some(true);
            part.waveform = (!voice.waveform.is_empty()).then_some(voice.waveform);
            part.streaming_sidecar = upload.streaming_sidecar.clone();
            msg.audio_message = part.into();
        }
        Kind::Document => {
            let mut part = fill!(DocumentMessage::default());
            part.title = Some(file_name.to_string());
            part.file_name = Some(file_name.to_string());
            part.caption = Some(caption.to_string());
            msg.document_message = part.into();
        }
    }
    msg
}

/// The sample rate of every Opus granule position (RFC 7845, section 4).
const OPUS_RATE: u64 = 48_000;

/// A voice note's length in seconds (1 to 300) and a waveform, from an Ogg
/// Opus file: the last page's granule position less the pre-skip, at
/// 48 kHz (RFC 7845). The file is only checked for the Ogg signature, not
/// decoded; without a granule position the length is estimated from the
/// size.
pub fn analyze_ogg_opus(data: &[u8]) -> Result<Voice, String> {
    if data.len() < 4 || &data[..4] != b"OggS" {
        return Err("not a valid Ogg file (missing OggS signature)".into());
    }
    let mut last_granule = 0u64;
    let mut pre_skip = 0u64;
    let mut found_head = false;
    let mut i = 0;
    while i + 27 < data.len() {
        if &data[i..i + 4] != b"OggS" {
            i += 1;
            continue;
        }
        let granule = u64::from_le_bytes(data[i + 6..i + 14].try_into().unwrap_or_default());
        let sequence = u32::from_le_bytes(data[i + 18..i + 22].try_into().unwrap_or_default());
        let segments = usize::from(data[i + 26]);
        if i + 27 + segments >= data.len() {
            break;
        }
        let page_size = 27
            + segments
            + data[i + 27..i + 27 + segments]
                .iter()
                .map(|&len| usize::from(len))
                .sum::<usize>();
        if i + page_size > data.len() {
            break;
        }
        if !found_head && sequence <= 1 {
            let page = &data[i..i + page_size];
            // OpusHead: magic (8), version (1), channels (1), pre-skip (2).
            if let Some(at) = page.windows(8).position(|w| w == b"OpusHead")
                && at + 12 <= page.len()
            {
                pre_skip = u64::from(u16::from_le_bytes([page[at + 10], page[at + 11]]));
                found_head = true;
            }
        }
        if granule != 0 {
            last_granule = granule;
        }
        i += page_size;
    }
    let seconds = if last_granule > 0 {
        last_granule.saturating_sub(pre_skip).div_ceil(OPUS_RATE)
    } else {
        // A very rough estimate: about 16 kbit/s.
        (data.len() / 2000) as u64
    };
    let seconds = u32::try_from(seconds.clamp(1, 300)).unwrap_or(300);
    Ok(Voice {
        seconds,
        waveform: placeholder_waveform(seconds),
    })
}

/// A made-up waveform of 64 values from 0 to 100, the same for the same
/// length: two sine waves with some noise,
/// softer at the start and end. WhatsApp needs a waveform to draw the voice
/// note; the bridge does not decode the audio.
pub fn placeholder_waveform(seconds: u32) -> Vec<u8> {
    const LENGTH: usize = 64;
    let mut seed = u64::from(seconds);
    // splitmix64: a small fixed generator, so the same length gives the
    // same waveform.
    let mut noise = move || {
        seed = seed.wrapping_add(0x9E37_79B9_7F4A_7C15);
        let mut z = seed;
        z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
        z ^= z >> 31;
        (z >> 11) as f64 / (1u64 << 53) as f64
    };
    let amplitude = 35.0;
    let frequency = f64::from(seconds.min(120)) / 30.0;
    (0..LENGTH)
        .map(|i| {
            let pos = i as f64 / LENGTH as f64;
            let mut value = amplitude * (pos * std::f64::consts::PI * frequency * 8.0).sin();
            value += amplitude / 2.0 * (pos * std::f64::consts::PI * frequency * 16.0).sin();
            value += (noise() - 0.5) * 15.0;
            value *= 0.7 + 0.3 * (pos * std::f64::consts::PI).sin();
            (value + 50.0).clamp(0.0, 100.0) as u8
        })
        .collect()
}

/// The chat to store a sent message in. A contact is known by phone number
/// and by LID, and received messages may be stored under either: use the
/// chat that already exists, so a conversation is not split. Without one,
/// the recipient as given.
pub fn outgoing_chat_jid(writer: &Writer, recipient: &Jid) -> StoreResult<String> {
    let recipient = recipient.to_non_ad();
    let own = recipient.to_string();
    if writer.chat_exists(&own)? {
        return Ok(own);
    }
    if let Some(other) = receive::counterpart(writer, &recipient)? {
        let other = other.to_string();
        if writer.chat_exists(&other)? {
            return Ok(other);
        }
    }
    Ok(own)
}

/// The chat a stored message is in: `chat` as given, or the contact's other
/// ID (phone number or LID), since [`outgoing_chat_jid`] and received
/// messages may store it under either. `None` when it is in neither.
pub fn stored_chat_jid(
    writer: &Writer,
    message_id: &str,
    chat: &Jid,
) -> StoreResult<Option<String>> {
    let chat = chat.to_non_ad();
    let given = chat.to_string();
    if writer.message_sender(message_id, &given)?.is_some() {
        return Ok(Some(given));
    }
    if let Some(other) = receive::counterpart(writer, &chat)? {
        let other = other.to_string();
        if writer.message_sender(message_id, &other)?.is_some() {
            return Ok(Some(other));
        }
    }
    Ok(None)
}

/// A sent message as stored: from me, sent by my own number (`own_user`),
/// with the text, media and reply taken from the message as sent, the same
/// way as for a received one.
pub fn sent_message(
    id: &str,
    chat_jid: &str,
    own_user: &str,
    msg: &wa::Message,
    now: &ZonedDateTime,
) -> NewMessage {
    receive::live_message(id, chat_jid, own_user, now.timestamp(), true, msg, now)
}

/// A sender from `messages.db` as a JID. History sync stores the full JID;
/// live messages store only the user part, which may be a phone number or
/// a LID. A bare value counts as a LID when `lid_map` knows a phone number
/// for it.
pub fn stored_sender(writer: &Writer, sender: &str) -> Result<Jid, String> {
    let sender = sender.trim();
    if sender.is_empty() {
        return Err("message has no sender".into());
    }
    if sender.contains('@') {
        return Jid::parse(sender).map_err(|e| e.to_string());
    }
    let lid = Jid::new(sender, LID_SERVER);
    if matches!(receive::counterpart(writer, &lid), Ok(Some(_))) {
        return Ok(lid);
    }
    Ok(Jid::new(sender, USER_SERVER))
}

/// Who sent a stored message, for a reaction or a media request: `None`
/// for my own messages; the sender for others. An error when the message
/// is not stored in the chat.
pub fn original_sender(
    writer: &Writer,
    message_id: &str,
    chat_jid: &str,
) -> Result<Option<Jid>, SenderError> {
    let stored = match writer.message_sender(message_id, chat_jid) {
        Ok(Some(stored)) => stored,
        Ok(None) => return Err(SenderError::NotFound),
        Err(e) => return Err(SenderError::Store(e.to_string())),
    };
    match stored.is_from_me {
        Some(true) => Ok(None),
        Some(false) => stored_sender(writer, stored.sender.as_deref().unwrap_or_default())
            .map(Some)
            .map_err(SenderError::Sender),
        // A damaged row: whether to name a sender cannot be told.
        None => Err(SenderError::Store(
            "the stored message does not say whether it is from me".into(),
        )),
    }
}

/// Why the sender of a stored message is unknown.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SenderError {
    NotFound,
    Store(String),
    Sender(String),
}

/// How long after sending a message can be edited. WhatsApp drops an edit
/// made later than this after the message (WA Web's
/// `message_edit_window_duration_seconds`), so the bridge refuses it rather
/// than report an edit nobody sees.
pub const EDIT_WINDOW: SignedDuration = SignedDuration::from_mins(20);

/// Why a stored message cannot be edited now; `None` when it can. `from_me`
/// and `media_type` are as stored, `sent` the stored time.
pub fn edit_refusal(
    from_me: bool,
    media_type: &str,
    sent: Option<ZonedDateTime>,
    now: &ZonedDateTime,
) -> Option<&'static str> {
    if !from_me {
        return Some("Only your own messages can be edited");
    }
    if !media_type.is_empty() {
        return Some("Only text messages can be edited");
    }
    match sent {
        Some(sent) if now.duration_since(&sent) < EDIT_WINDOW => None,
        Some(_) => Some(
            "This message is too old to edit: WhatsApp allows edits for 20 minutes after sending",
        ),
        None => {
            Some("The stored message has no readable time, so the edit window cannot be checked")
        }
    }
}

/// A sender-supplied file name as one plain path component, on every
/// platform: without the characters Windows does not allow (`C:x` would be
/// a path on drive C), trailing dots and spaces (which Windows drops), and
/// with a `_` before a Windows device name (`NUL`, `COM1`).
pub fn safe_name(name: &str) -> String {
    let name = name.replace('\\', "/");
    let base = name
        .trim_end_matches('/')
        .rsplit('/')
        .next()
        .unwrap_or_default();
    let base: String = log::clean(base)
        .chars()
        .map(|c| {
            if matches!(c, '<' | '>' | ':' | '"' | '|' | '?' | '*') {
                '_'
            } else {
                c
            }
        })
        .collect();
    let base = base.trim_end_matches(['.', ' ']);
    if base.is_empty() {
        return "file".into();
    }
    // A download in progress has a name with this prefix (`save_private`);
    // a sender's file must not pass for one, or be one. `_` replaces the
    // dot, so the name is no longer.
    if is_partial_name(base) {
        return format!("_{}", &base[1..]);
    }
    let stem = base
        .split('.')
        .next()
        .unwrap_or_default()
        .trim_end()
        .to_ascii_uppercase();
    let device = matches!(stem.as_str(), "CON" | "PRN" | "AUX" | "NUL")
        || (stem.len() == 4
            && (stem.starts_with("COM") || stem.starts_with("LPT"))
            && stem.ends_with(|c: char| c.is_ascii_digit()));
    if device {
        return format!("_{base}");
    }
    base.to_string()
}

/// Whether a file name starts as a download in progress does, in any case:
/// some file systems take `.WA-PART.` and `.wa-part.` for the same name.
fn is_partial_name(name: &str) -> bool {
    name.as_bytes()
        .get(..PARTIAL_PREFIX.len())
        .is_some_and(|start| start.eq_ignore_ascii_case(PARTIAL_PREFIX.as_bytes()))
}

/// A chat JID as one safe folder name.
pub fn safe_chat_dir(jid: &str) -> String {
    let dir: String = jid
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() || matches!(c, '@' | '.' | '-' | '_') {
                c
            } else {
                '_'
            }
        })
        .collect();
    if dir.is_empty() || dir == "." || dir == ".." {
        return "_".into();
    }
    dir
}

/// The folder a message's download is saved in, inside its chat folder:
/// the message ID in hex. Each message has a folder of its own, so no other
/// message's file can be found there, also where the file system ignores
/// case or Unicode form; hex keeps IDs that differ only in case apart.
/// `None` for an empty ID or one too long for a folder name.
pub fn message_dir(message_id: &str) -> Option<String> {
    if message_id.is_empty() || message_id.len() > 64 {
        return None;
    }
    Some(message_id.bytes().map(|b| format!("{b:02x}")).collect())
}

/// The path WhatsApp's media servers need from a stored media URL: the path
/// and the query, byte for byte. The query carries the request's signature;
/// re-encoding or reordering it gets the download refused. A value that is
/// not a URL with a host comes back as it is.
pub fn direct_path_from_url(url: &str) -> String {
    let Some((scheme, rest)) = url.split_once("://") else {
        return url.to_string();
    };
    let valid_scheme = !scheme.is_empty()
        && scheme.starts_with(|c: char| c.is_ascii_alphabetic())
        && scheme
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '+' | '-' | '.'));
    let rest = rest.split_once('#').map_or(rest, |(before, _)| before);
    let path_at = rest.find(['/', '?']).unwrap_or(rest.len());
    let (host, path_and_query) = rest.split_at(path_at);
    if !valid_scheme || host.is_empty() || host.contains(' ') || !path_and_query.starts_with('/') {
        return url.to_string();
    }
    path_and_query.to_string()
}

/// Writes a downloaded file readable by the owner only. It appears under
/// its name only when complete: a file that is there counts as downloaded.
pub fn save_private(path: &Path, data: &[u8]) -> std::io::Result<()> {
    let mut partial = PartialDownload::create(path)?;
    let file = partial.file.as_mut().expect("temporary file is open");
    file.write_all(data)?;
    file.sync_all()?;
    // Close before publishing/removing, including on Windows.
    drop(partial.file.take());
    // A hard link publishes the complete inode atomically and never replaces
    // another download's winner. The temporary file is in the same directory.
    match std::fs::hard_link(&partial.path, path) {
        Ok(()) => Ok(()),
        Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists && path.is_file() => Ok(()),
        Err(e) => Err(e),
    }
}

static NEXT_DOWNLOAD: AtomicU64 = AtomicU64::new(0);

/// How the name of a download in progress starts. [`safe_name`] gives no
/// download such a name, so a partial file is never taken for a finished
/// one.
pub const PARTIAL_PREFIX: &str = ".wa-part.";

struct PartialDownload {
    path: PathBuf,
    file: Option<std::fs::File>,
}
impl PartialDownload {
    fn create(destination: &Path) -> std::io::Result<Self> {
        let Some(filename) = destination.file_name() else {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidInput,
                "download path needs a filename",
            ));
        };
        if is_partial_name(&filename.to_string_lossy()) {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidInput,
                "download path has the name of a download in progress",
            ));
        }
        loop {
            let id = NEXT_DOWNLOAD.fetch_add(1, Ordering::Relaxed);
            let name = format!("{PARTIAL_PREFIX}{}.{id}", std::process::id());
            let path = destination.with_file_name(name);
            let mut options = std::fs::OpenOptions::new();
            options.write(true).create_new(true);
            #[cfg(unix)]
            {
                use std::os::unix::fs::OpenOptionsExt;
                options.mode(0o600);
            }
            match options.open(&path) {
                Ok(file) => {
                    return Ok(Self {
                        path,
                        file: Some(file),
                    });
                }
                // A stale file or another process owns this name; never touch it.
                Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => continue,
                Err(e) => return Err(e),
            }
        }
    }
}
impl Drop for PartialDownload {
    fn drop(&mut self) {
        drop(self.file.take());
        let _ = std::fs::remove_file(&self.path);
    }
}
