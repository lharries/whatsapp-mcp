//! Sending and media, without a connection: replies and mentions, storing
//! sent messages, the sender of a stored message, media URLs and downloads,
//! voice notes.

use std::path::Path;

use jiff::tz::TimeZone;
use jiff::{SignedDuration, ZonedDateTime};
use whatsapp_mcp_bridge::Jid;
use whatsapp_mcp_bridge::send::{
    EDIT_WINDOW, Kind, SenderError, Uploaded, Voice, analyze_ogg_opus, attach_context_info,
    context_info, direct_path_from_url, edit_refusal, media_kind, media_message, mention_jids,
    message_dir, original_sender, outgoing_chat_jid, placeholder_waveform, safe_chat_dir,
    safe_name, sent_message, stored_chat_jid, stored_sender,
};
use whatsapp_mcp_store::{NewMessage, Writer};
use whatsapp_rust::prelude::wa;
use whatsapp_rust::prelude::wa::message::{DocumentMessage, ImageMessage, ReactionMessage};

macro_rules! make {
    ($t:ty { $($f:ident : $v:expr),* $(,)? }) => {{
        let mut value = <$t>::default();
        $( value.$f = $v; )*
        value
    }};
}

fn s(text: &str) -> Option<String> {
    Some(text.to_string())
}

fn strings(items: &[&str]) -> Vec<String> {
    items.iter().map(|i| i.to_string()).collect()
}

fn now() -> ZonedDateTime {
    jiff::civil::date(2026, 11, 4)
        .at(22, 0, 52, 0)
        .to_zoned_datetime(TimeZone::system())
        .unwrap()
}

fn earlier() -> ZonedDateTime {
    now().checked_sub(SignedDuration::from_hours(1)).unwrap()
}

fn store() -> (tempfile::TempDir, Writer) {
    let dir = tempfile::tempdir().unwrap();
    let writer = Writer::open(dir.path()).unwrap();
    (dir, writer)
}

/// One stored row: chat, sender, content, from me, media type, file name,
/// quoted ID.
fn row(
    writer: &Writer,
    id: &str,
) -> (String, String, String, bool, String, String, Option<String>) {
    writer
        .connection()
        .query_row(
            "SELECT chat_jid, sender, content, is_from_me, media_type, filename, quoted_message_id FROM messages WHERE id = ?",
            [id],
            |r| {
                Ok((
                    r.get(0)?,
                    r.get(1)?,
                    r.get(2)?,
                    r.get(3)?,
                    r.get::<_, Option<String>>(4)?.unwrap_or_default(),
                    r.get::<_, Option<String>>(5)?.unwrap_or_default(),
                    r.get(6)?,
                ))
            },
        )
        .unwrap()
}

fn store_sent(writer: &Writer, id: &str, chat: &Jid, msg: &wa::Message) {
    let chat_jid = outgoing_chat_jid(writer, chat).unwrap();
    writer.store_chat(&chat_jid, "", &now()).unwrap();
    writer
        .store_message(&sent_message(id, &chat_jid, "31600000000", msg, &now()))
        .unwrap();
}

// Replies and mentions.

#[test]
fn mentions_become_jids() {
    assert_eq!(
        mention_jids(&strings(&[
            "31612345678",
            " @31687654321 ",
            "",
            "123@lid",
            "456@s.whatsapp.net"
        ])),
        strings(&[
            "31612345678@s.whatsapp.net",
            "31687654321@s.whatsapp.net",
            "123@lid",
            "456@s.whatsapp.net"
        ])
    );
}

#[test]
fn context_for_replies_and_mentions() {
    assert_eq!(context_info("", "", &[]), None);
    assert_eq!(context_info("", "", &strings(&[" ", "@"])), None);

    let c = context_info("MSG1", "111@lid", &strings(&["222"])).unwrap();
    assert_eq!(c.stanza_id.as_deref(), Some("MSG1"));
    assert_eq!(c.participant.as_deref(), Some("111@lid"));
    assert_eq!(c.mentioned_jid, strings(&["222@s.whatsapp.net"]));

    // A mention alone must not look like a reply.
    let c = context_info("", "", &strings(&["222"])).unwrap();
    assert_eq!((c.stanza_id, c.participant), (None, None));
}

#[test]
fn context_goes_on_the_message() {
    let ctx = context_info("MSG1", "", &strings(&["222"]));

    let mut text = make!(wa::Message {
        conversation: s("hi @222")
    });
    attach_context_info(&mut text, "hi @222", ctx.clone());
    assert_eq!(text.conversation, None);
    let extended = text.extended_text_message.as_option().unwrap();
    assert_eq!(extended.text.as_deref(), Some("hi @222"));
    assert_eq!(extended.context_info.as_option(), ctx.as_ref());

    let mut image = make!(wa::Message {
        image_message: make!(ImageMessage {
            caption: s("look @222")
        })
        .into()
    });
    attach_context_info(&mut image, "look @222", ctx.clone());
    assert_eq!(
        image
            .image_message
            .as_option()
            .unwrap()
            .context_info
            .as_option(),
        ctx.as_ref()
    );
    assert!(image.extended_text_message.as_option().is_none());

    let mut plain = make!(wa::Message {
        conversation: s("hi")
    });
    attach_context_info(&mut plain, "hi", None);
    assert_eq!(plain.conversation.as_deref(), Some("hi"));
    assert!(plain.extended_text_message.as_option().is_none());
}

// Sent messages are stored, in the chat they belong to.

#[test]
fn sent_messages_go_into_the_existing_chat() {
    let (_dir, writer) = store();
    writer
        .store_lid_mapping("123456789012345", "31612345678")
        .unwrap();
    let pn = Jid::parse("31612345678@s.whatsapp.net").unwrap();
    let lid = Jid::parse("123456789012345@lid").unwrap();

    // No chat yet: the recipient as given.
    assert_eq!(outgoing_chat_jid(&writer, &pn).unwrap(), pn.to_string());
    // Received messages are stored under the LID: use that chat.
    writer
        .store_chat(&lid.to_string(), "Maria", &earlier())
        .unwrap();
    assert_eq!(outgoing_chat_jid(&writer, &pn).unwrap(), lid.to_string());
    // And its own chat when that exists.
    writer
        .store_chat(&pn.to_string(), "Maria", &earlier())
        .unwrap();
    assert_eq!(outgoing_chat_jid(&writer, &lid).unwrap(), lid.to_string());
    // A device JID is stored under the user.
    let device = Jid::parse("31612345678:3@s.whatsapp.net").unwrap();
    assert_eq!(outgoing_chat_jid(&writer, &device).unwrap(), pn.to_string());
    // Groups are used as they are.
    let group = Jid::parse("120363000000000000@g.us").unwrap();
    assert_eq!(
        outgoing_chat_jid(&writer, &group).unwrap(),
        group.to_string()
    );
}

/// A message sent to a phone number can be stored in the contact's LID
/// chat; editing, deleting or reacting by either ID finds it (#128).
#[test]
fn stored_messages_are_found_by_phone_number_or_lid() {
    let (_dir, writer) = store();
    writer
        .store_lid_mapping("123456789012345", "31612345678")
        .unwrap();
    let pn = Jid::parse("31612345678@s.whatsapp.net").unwrap();
    let lid = Jid::parse("123456789012345@lid").unwrap();
    writer
        .store_chat(&lid.to_string(), "Maria", &earlier())
        .unwrap();
    let mut msg = wa::Message::default();
    msg.conversation = s("hi");
    store_sent(&writer, "SENT1", &pn, &msg);

    let found = |chat: &Jid, id: &str| stored_chat_jid(&writer, id, chat).unwrap();
    assert_eq!(found(&pn, "SENT1"), Some(lid.to_string()));
    assert_eq!(found(&lid, "SENT1"), Some(lid.to_string()));
    let device = Jid::parse("31612345678:3@s.whatsapp.net").unwrap();
    assert_eq!(found(&device, "SENT1"), Some(lid.to_string()));
    assert_eq!(found(&pn, "OTHER"), None);
    // Another contact's chat does not find it.
    let stranger = Jid::parse("31699999999@s.whatsapp.net").unwrap();
    assert_eq!(found(&stranger, "SENT1"), None);
}

/// A photo sent to a phone number is stored in the contact's LID chat;
/// downloading it by phone number finds it there (#129).
#[test]
fn stored_media_is_found_by_phone_number() {
    let (_dir, writer) = store();
    writer
        .store_lid_mapping("123456789012345", "31612345678")
        .unwrap();
    let pn = Jid::parse("31612345678@s.whatsapp.net").unwrap();
    let lid = Jid::parse("123456789012345@lid").unwrap();
    writer
        .store_chat(&lid.to_string(), "Maria", &earlier())
        .unwrap();
    let image = make!(wa::Message {
        image_message: make!(ImageMessage {
            url: s("https://mmg.whatsapp.net/v/t62/abc"),
            mimetype: s("image/jpeg")
        })
        .into()
    });
    store_sent(&writer, "PHOTO1", &pn, &image);

    assert!(
        writer
            .media_info("PHOTO1", &pn.to_string())
            .unwrap()
            .is_none()
    );
    let chat = stored_chat_jid(&writer, "PHOTO1", &pn).unwrap().unwrap();
    assert_eq!(chat, lid.to_string());
    let info = writer.media_info("PHOTO1", &chat).unwrap().unwrap();
    assert_eq!(info.media_type, "image");
}

#[test]
fn sent_messages_are_stored_like_received_ones() {
    let (_dir, writer) = store();
    let group = Jid::parse("120363000000000000@g.us").unwrap();
    writer
        .store_chat(&group.to_string(), "Book club", &earlier())
        .unwrap();

    // A reply with a mention, as the bridge builds it.
    let mut text = make!(wa::Message {
        conversation: s("Ja @31612345678")
    });
    attach_context_info(
        &mut text,
        "Ja @31612345678",
        context_info("ORIG1", "1@lid", &strings(&["31612345678"])),
    );
    store_sent(&writer, "OUT1", &group, &text);
    assert_eq!(
        row(&writer, "OUT1"),
        (
            group.to_string(),
            "31600000000".into(),
            "Ja @31612345678".into(),
            true,
            String::new(),
            String::new(),
            Some("ORIG1".into())
        )
    );

    // A document with a caption.
    let doc = make!(wa::Message {
        document_message: make!(DocumentMessage {
            file_name: s("menu.pdf"),
            caption: s("the menu"),
            url: s("https://mmg.whatsapp.net/x"),
        })
        .into()
    });
    store_sent(&writer, "OUT2", &group, &doc);
    let (_, _, content, _, media_type, filename, _) = row(&writer, "OUT2");
    assert_eq!(
        (content.as_str(), media_type.as_str(), filename.as_str()),
        ("the menu", "document", "menu.pdf")
    );

    // A reaction, stored like a received one.
    let react = make!(wa::Message {
        reaction_message: make!(ReactionMessage { text: s("👍") }).into()
    });
    store_sent(&writer, "OUT3", &group, &react);
    assert_eq!(row(&writer, "OUT3").2, "[reaction: 👍]");

    // Storing the chat without a name keeps the known name.
    assert_eq!(
        writer.chat_name(&group.to_string()).unwrap().as_deref(),
        Some("Book club")
    );
}

// The sender of a stored message, for reactions and for asking the sender's
// phone to upload expired media again.

#[test]
fn stored_senders_become_jids() {
    let (_dir, writer) = store();
    writer
        .store_lid_mapping("123456789012345", "31612345678")
        .unwrap();
    for (stored, want) in [
        ("31612345678", "31612345678@s.whatsapp.net"), // bare phone number
        ("123456789012345", "123456789012345@lid"),    // bare LID in lid_map
        ("999@lid", "999@lid"),                        // full JID from history sync
        ("31687654321@s.whatsapp.net", "31687654321@s.whatsapp.net"),
        (" 31600000000 ", "31600000000@s.whatsapp.net"),
    ] {
        assert_eq!(
            stored_sender(&writer, stored).unwrap().to_string(),
            want,
            "{stored:?}"
        );
    }
    assert!(stored_sender(&writer, "").is_err());
}

#[test]
fn the_original_sender_of_a_stored_message() {
    let (_dir, writer) = store();
    writer
        .store_lid_mapping("123456789012345", "31612345678")
        .unwrap();
    let group = "120363000000000000@g.us";
    let dm = "31612345678@s.whatsapp.net";
    let photo = |id: &str, chat: &str, sender: &str, from_me: bool| NewMessage {
        id: id.into(),
        chat_jid: chat.into(),
        sender: sender.into(),
        timestamp: Some(now()),
        is_from_me: from_me,
        media_type: "image".into(),
        filename: "a.jpg".into(),
        ..Default::default()
    };
    writer.store_chat(group, "Book club", &earlier()).unwrap();
    writer.store_chat(dm, "Maria", &earlier()).unwrap();
    writer
        .store_message(&photo("G1", group, "123456789012345", false))
        .unwrap();
    writer
        .store_message(&photo("D1", dm, "31600000000", true))
        .unwrap();

    assert_eq!(
        original_sender(&writer, "G1", group).unwrap(),
        Some(Jid::parse("123456789012345@lid").unwrap())
    );
    assert_eq!(original_sender(&writer, "D1", dm).unwrap(), None, "mine");
    assert_eq!(
        original_sender(&writer, "nope", dm),
        Err(SenderError::NotFound)
    );
    assert_eq!(
        original_sender(&writer, "G1", dm),
        Err(SenderError::NotFound),
        "another chat"
    );

    // A damaged row is a store problem, not a sender from someone else.
    writer
        .connection()
        .execute("UPDATE messages SET is_from_me = NULL WHERE id = 'G1'", [])
        .unwrap();
    assert!(matches!(
        original_sender(&writer, "G1", group),
        Err(SenderError::Store(_))
    ));
    writer
        .connection()
        .execute(
            "UPDATE messages SET is_from_me = 0, sender = NULL WHERE id = 'G1'",
            [],
        )
        .unwrap();
    assert_eq!(
        original_sender(&writer, "G1", group),
        Err(SenderError::Sender("message has no sender".into()))
    );
}

// Media URLs and downloads.

#[test]
fn direct_paths_keep_the_query_byte_for_byte() {
    for (url, want) in [
        (
            "https://mmg.whatsapp.net/v/t62/file.enc?ccb=11-4&oh=test-signature&oe=12345678",
            "/v/t62/file.enc?ccb=11-4&oh=test-signature&oe=12345678",
        ),
        (
            "https://media.whatsapp.net/v/file.enc?oh=a%2Fb%2Bc&oe=12345678&token=a+b&token=second",
            "/v/file.enc?oh=a%2Fb%2Bc&oe=12345678&token=a+b&token=second",
        ),
        (
            "https://mmg.whatsapp.net/v/t62.7117-24/100000000_1000000000000000_1000000000000000000_n.enc?ccb=11-4&oh=01_SyntheticFixtureOhTokenNotARealSignatureAAAA&oe=00000000&_nc_sid=000000&mms3=true",
            "/v/t62.7117-24/100000000_1000000000000000_1000000000000000000_n.enc?ccb=11-4&oh=01_SyntheticFixtureOhTokenNotARealSignatureAAAA&oe=00000000&_nc_sid=000000&mms3=true",
        ),
        (
            "https://mmg.whatsapp.net/o1/v/t24/f2/m235/BBBBBBBB?ccb=9-4&oh=01_SyntheticFixtureOhTokenNotARealSignatureBBBB&oe=00000000&_nc_sid=000000&mms3=true",
            "/o1/v/t24/f2/m235/BBBBBBBB?ccb=9-4&oh=01_SyntheticFixtureOhTokenNotARealSignatureBBBB&oe=00000000&_nc_sid=000000&mms3=true",
        ),
        (
            "https://mmg.whatsapp.net/v/t62.7117-24/foo.enc?ccb=11-4&oh=ZZZ&oe=00000000&_nc_sid=000000&mms3=true",
            "/v/t62.7117-24/foo.enc?ccb=11-4&oh=ZZZ&oe=00000000&_nc_sid=000000&mms3=true",
        ),
        ("https://mmg.whatsapp.net/v/file.enc", "/v/file.enc"),
        // Already a direct path.
        (
            "/v/file.enc?oh=test-signature&oe=12345678",
            "/v/file.enc?oh=test-signature&oe=12345678",
        ),
        // Any host, not only *.whatsapp.net.
        (
            "https://example.com/file.enc?oh=test-signature",
            "/file.enc?oh=test-signature",
        ),
        // Not a URL: returned as it is.
        ("://bad url", "://bad url"),
        ("://not a url at all", "://not a url at all"),
    ] {
        assert_eq!(direct_path_from_url(url), want, "{url}");
    }
}

// New: media messages, voice notes, download names.

#[test]
fn media_kinds_from_the_extension() {
    for (path, kind, mime) in [
        ("/m/photo.JPG", Kind::Image, "image/jpeg"),
        ("/m/a.png", Kind::Image, "image/png"),
        ("/m/a.gif", Kind::Image, "image/gif"),
        ("/m/a.webp", Kind::Image, "image/webp"),
        ("/m/voice.ogg", Kind::Audio, "audio/ogg; codecs=opus"),
        ("/m/a.mp4", Kind::Video, "video/mp4"),
        ("/m/a.avi", Kind::Video, "video/avi"),
        ("/m/a.mov", Kind::Video, "video/quicktime"),
        ("/m/menu.pdf", Kind::Document, "application/pdf"),
        ("/m/notes.txt", Kind::Document, "text/plain"),
        (
            "/m/no-extension",
            Kind::Document,
            "application/octet-stream",
        ),
        (
            "/m/a.unknownext",
            Kind::Document,
            "application/octet-stream",
        ),
    ] {
        assert_eq!(
            media_kind(Path::new(path)),
            (kind, mime.to_string()),
            "{path}"
        );
    }
}

fn uploaded() -> Uploaded {
    Uploaded {
        url: "https://mmg.whatsapp.net/v/x.enc?oh=1".into(),
        direct_path: "/v/x.enc?oh=1".into(),
        media_key: vec![1; 32],
        file_sha256: vec![2; 32],
        file_enc_sha256: vec![3; 32],
        file_length: 1234,
        media_key_timestamp: 1_793_829_652,
        streaming_sidecar: Some(vec![4; 10]),
    }
}

#[test]
fn media_messages_carry_the_upload() {
    let image = media_message(Kind::Image, "image/png", &uploaded(), "look", "a.png", None);
    let part = image.image_message.as_option().unwrap();
    assert_eq!(part.caption.as_deref(), Some("look"));
    assert_eq!(part.mimetype.as_deref(), Some("image/png"));
    assert_eq!(
        part.url.as_deref(),
        Some("https://mmg.whatsapp.net/v/x.enc?oh=1")
    );
    assert_eq!(part.direct_path.as_deref(), Some("/v/x.enc?oh=1"));
    assert_eq!(part.media_key.as_deref(), Some(&[1u8; 32][..]));
    assert_eq!(part.file_sha256.as_deref(), Some(&[2u8; 32][..]));
    assert_eq!(part.file_enc_sha256.as_deref(), Some(&[3u8; 32][..]));
    assert_eq!(part.file_length, Some(1234));

    let doc = media_message(
        Kind::Document,
        "application/pdf",
        &uploaded(),
        "the menu",
        "menu.pdf",
        None,
    );
    let part = doc.document_message.as_option().unwrap();
    assert_eq!(part.file_name.as_deref(), Some("menu.pdf"));
    assert_eq!(part.title.as_deref(), Some("menu.pdf"));
    assert_eq!(part.caption.as_deref(), Some("the menu"));
    assert_eq!(part.mimetype.as_deref(), Some("application/pdf"));

    let voice = Voice {
        seconds: 7,
        waveform: placeholder_waveform(7),
    };
    let audio = media_message(
        Kind::Audio,
        "audio/ogg; codecs=opus",
        &uploaded(),
        "",
        "voice.ogg",
        Some(voice.clone()),
    );
    let part = audio.audio_message.as_option().unwrap();
    assert_eq!(part.ptt, Some(true));
    assert_eq!(part.seconds, Some(7));
    assert_eq!(part.waveform.as_deref(), Some(voice.waveform.as_slice()));
    assert_eq!(part.streaming_sidecar.as_deref(), Some(&[4u8; 10][..]));

    let video = media_message(Kind::Video, "video/mp4", &uploaded(), "clip", "a.mp4", None);
    assert_eq!(
        video.video_message.as_option().unwrap().caption.as_deref(),
        Some("clip")
    );

    // Stored like a received message with the same media.
    let stored = sent_message("OUT", "c@g.us", "31600000000", &doc, &now());
    assert_eq!(
        (
            stored.media_type.as_str(),
            stored.filename.as_str(),
            stored.file_length
        ),
        ("document", "menu.pdf", 1234)
    );
    assert_eq!(stored.url, "https://mmg.whatsapp.net/v/x.enc?oh=1");
}

/// One Ogg page: header, segment table, packet.
fn ogg_page(sequence: u32, granule: u64, packet: &[u8]) -> Vec<u8> {
    let mut page = b"OggS".to_vec();
    page.push(0); // version
    page.push(0); // header type
    page.extend(granule.to_le_bytes());
    page.extend(1u32.to_le_bytes()); // serial
    page.extend(sequence.to_le_bytes());
    page.extend(0u32.to_le_bytes()); // checksum, not checked
    let segments: Vec<u8> = packet
        .chunks(255)
        .map(|c| u8::try_from(c.len()).unwrap())
        .collect();
    page.push(u8::try_from(segments.len()).unwrap());
    page.extend(&segments);
    page.extend(packet);
    page
}

/// An Ogg Opus file whose last granule position is `granule`.
fn ogg_opus(pre_skip: u16, granules: &[u64]) -> Vec<u8> {
    let mut head = b"OpusHead".to_vec();
    head.push(1); // version
    head.push(1); // channels
    head.extend(pre_skip.to_le_bytes());
    head.extend(16_000u32.to_le_bytes()); // input rate: informational only
    head.extend(0u16.to_le_bytes()); // gain
    head.push(0); // mapping family
    let mut file = ogg_page(0, 0, &head);
    file.extend(ogg_page(1, 0, b"OpusTags\0\0\0\0\0\0\0\0"));
    for (i, &granule) in granules.iter().enumerate() {
        file.extend(ogg_page(2 + i as u32, granule, &[0xAB; 40]));
    }
    file
}

#[test]
fn voice_note_length_from_the_ogg_file() {
    // 5 s at 48 kHz after a pre-skip of 312 samples; the 16 kHz input rate
    // in the header does not count.
    let five = analyze_ogg_opus(&ogg_opus(312, &[48_000 + 312, 5 * 48_000 + 312])).unwrap();
    assert_eq!(five.seconds, 5);
    assert_eq!(five.waveform, placeholder_waveform(5));
    // Part of a second counts as a second.
    let more = analyze_ogg_opus(&ogg_opus(312, &[5 * 48_000 + 313])).unwrap();
    assert_eq!(more.seconds, 6);
    // At least 1 and at most 300 seconds.
    assert_eq!(analyze_ogg_opus(&ogg_opus(312, &[100])).unwrap().seconds, 1);
    assert_eq!(
        analyze_ogg_opus(&ogg_opus(0, &[3600 * 48_000]))
            .unwrap()
            .seconds,
        300
    );
    // Without a granule position, an estimate from the size.
    assert_eq!(analyze_ogg_opus(&ogg_opus(0, &[])).unwrap().seconds, 1);
    // A page claiming more than the file holds ends the scan, no panic.
    let mut cut = ogg_opus(312, &[2 * 48_000 + 312]);
    cut.truncate(cut.len() - 5);
    assert_eq!(analyze_ogg_opus(&cut).unwrap().seconds, 1);

    assert_eq!(
        analyze_ogg_opus(b"RIFF....WAVE"),
        Err("not a valid Ogg file (missing OggS signature)".to_string())
    );
    assert!(analyze_ogg_opus(b"Og").is_err());
}

#[test]
fn waveforms_are_64_values_up_to_100_and_repeatable() {
    for seconds in [1, 5, 60, 300] {
        let waveform = placeholder_waveform(seconds);
        assert_eq!(waveform.len(), 64);
        assert!(waveform.iter().all(|&v| v <= 100));
        assert_eq!(waveform, placeholder_waveform(seconds));
    }
    assert_ne!(placeholder_waveform(5), placeholder_waveform(6));
}

#[test]
fn download_names_are_safe_and_distinct() {
    assert_eq!(safe_name("photo.jpg"), "photo.jpg");
    assert_eq!(safe_name("../../etc/passwd"), "passwd");
    assert_eq!(safe_name("..\\..\\x.exe"), "x.exe");
    assert_eq!(safe_name("dir/"), "dir");
    assert_eq!(safe_name("a\u{1b}[31m.txt"), "a[31m.txt");
    for bad in ["", ".", "..", "/", "\u{7}", " . "] {
        assert_eq!(safe_name(bad), "file", "{bad:?}");
    }
    // Nothing that Windows reads as a drive, a stream or a device.
    assert_eq!(safe_name("C:evil.dll"), "C_evil.dll");
    assert_eq!(safe_name("a.txt:stream"), "a.txt_stream");
    assert_eq!(safe_name("<>\"|?*.txt"), "______.txt");
    assert_eq!(safe_name("report.pdf. . "), "report.pdf");
    assert_eq!(safe_name("NUL"), "_NUL");
    assert_eq!(safe_name("con.txt"), "_con.txt");
    assert_eq!(safe_name("com1.tar.gz"), "_com1.tar.gz");
    assert_eq!(safe_name("console.txt"), "console.txt");
    assert_eq!(safe_name("COM10"), "COM10");

    assert_eq!(
        safe_chat_dir("31612345678@s.whatsapp.net"),
        "31612345678@s.whatsapp.net"
    );
    assert_eq!(safe_chat_dir("../x/y@g.us"), ".._x_y@g.us");
    assert_eq!(safe_chat_dir(".."), "_");
    assert_eq!(safe_chat_dir(""), "_");

    // Each message has a folder of its own, also for IDs that differ only
    // in case, and an ID cannot leave it.
    assert_eq!(message_dir("3EB0").as_deref(), Some("33454230"));
    assert_ne!(message_dir("abc"), message_dir("ABC"));
    assert_eq!(message_dir("../C").as_deref(), Some("2e2e2f43"));
    assert_eq!(message_dir(""), None);
    assert_eq!(message_dir(&"A".repeat(65)), None);
    assert!(message_dir(&"A".repeat(64)).is_some());
}

/// Downloads are readable by the owner only, in a private chat folder, and
/// appear under their name only when complete.
#[cfg(unix)]
#[test]
fn downloads_are_private() {
    use std::os::unix::fs::PermissionsExt;
    use whatsapp_mcp_bridge::send::save_private;
    use whatsapp_mcp_store::ensure_private_dir;
    let mode = |p: &Path| std::fs::metadata(p).unwrap().permissions().mode() & 0o777;
    let store = tempfile::tempdir().unwrap();
    let chat_dir = store
        .path()
        .join(safe_chat_dir("31612345678@s.whatsapp.net"));
    ensure_private_dir(&chat_dir).unwrap();
    assert_eq!(mode(&chat_dir), 0o700);

    let file = chat_dir.join("image_20261104_220052.jpg");
    save_private(&file, b"photo").unwrap();
    assert_eq!(std::fs::read(&file).unwrap(), b"photo");
    assert_eq!(mode(&file), 0o600);
    assert_eq!(std::fs::read_dir(&chat_dir).unwrap().count(), 1);
}

#[test]
fn concurrent_downloads_publish_one_complete_file_without_temporary_files() {
    use std::sync::Barrier;
    use whatsapp_mcp_bridge::send::save_private;
    let store = tempfile::tempdir().unwrap();
    let path = store.path().join("download.bin");
    let first = vec![b'a'; 1024 * 1024];
    let second = vec![b'b'; 1024 * 1024 + 17];
    let start = Barrier::new(2);
    let save = |data: &[u8]| {
        start.wait();
        save_private(&path, data)
    };
    std::thread::scope(|scope| {
        let a = scope.spawn(|| save(&first));
        let b = scope.spawn(|| save(&second));
        a.join().unwrap().unwrap();
        b.join().unwrap().unwrap();
    });
    let saved = std::fs::read(&path).unwrap();
    assert!(saved == first || saved == second);
    assert_eq!(std::fs::read_dir(store.path()).unwrap().count(), 1);
    save_private(&path, b"a later download must keep the winner").unwrap();
    assert_eq!(std::fs::read(&path).unwrap(), saved);
    assert_eq!(std::fs::read_dir(store.path()).unwrap().count(), 1);
}

#[test]
fn failed_download_publish_cleans_up_its_temporary_file() {
    use whatsapp_mcp_bridge::send::save_private;
    let store = tempfile::tempdir().unwrap();
    let path = store.path().join("destination-is-a-directory");
    std::fs::create_dir(&path).unwrap();
    assert!(save_private(&path, b"complete but cannot be published").is_err());
    assert_eq!(std::fs::read_dir(store.path()).unwrap().count(), 1);
    assert!(path.is_dir());
}

/// Only my own text messages are edited, and only within WhatsApp's edit
/// window: later edits are dropped by the receivers.
#[test]
fn edit_refusals() {
    let sent = Some(
        whatsapp_mcp_store::Timestamp::parse_stored("2026-11-04T22:00:00+01:00")
            .unwrap()
            .0,
    );
    // "Now" in another offset than the stored time, to compare moments.
    let at = |rfc3339: &str| {
        rfc3339
            .parse::<jiff::Timestamp>()
            .unwrap()
            .to_zoned_datetime(TimeZone::system())
    };
    let fresh = &at("2026-11-04T21:19:59Z");
    assert_eq!(EDIT_WINDOW, SignedDuration::from_mins(20));
    assert_eq!(edit_refusal(true, "", sent.clone(), fresh), None);
    assert_eq!(
        edit_refusal(false, "", sent.clone(), fresh),
        Some("Only your own messages can be edited")
    );
    assert_eq!(
        edit_refusal(true, "image", sent.clone(), fresh),
        Some("Only text messages can be edited")
    );
    assert_eq!(
        edit_refusal(true, "", sent.clone(), &at("2026-11-04T21:20:00Z")),
        Some("This message is too old to edit: WhatsApp allows edits for 20 minutes after sending")
    );
    assert!(edit_refusal(true, "", None, fresh).is_some());
}

/// A sender cannot name a file like a download in progress: it would be
/// its own temporary file (saved, then removed), or another download's
/// partial file would pass for it.
#[test]
fn downloads_never_have_a_partial_name() {
    use whatsapp_mcp_bridge::send::{PARTIAL_PREFIX, save_private};
    let own = format!("{PARTIAL_PREFIX}{}.0", std::process::id());
    // In any case: some file systems take .WA-PART. for .wa-part. too.
    let long = format!(".Wa-Part.{}", "a".repeat(246));
    assert_eq!(long.len(), 255);
    for name in [
        own.as_str(),
        ".wa-part.1.0",
        ".WA-PART.1.0",
        "dir/.wa-part.x",
        long.as_str(),
    ] {
        let base = name.rsplit('/').next().unwrap();
        let safe = safe_name(name);
        // The dot becomes `_`: no partial name, and no longer than it was.
        assert_eq!(safe, format!("_{}", &base[1..]), "{name}");
    }
    for name in [
        ".wa-part",
        ".wa-partial.txt",
        "x.wa-part.1.0",
        ".wa-\u{e9}art.1",
    ] {
        assert_eq!(safe_name(name), name, "not the prefix");
    }
    // save_private refuses such a path itself, and leaves nothing behind.
    let store = tempfile::tempdir().unwrap();
    for name in [own.as_str(), ".WA-PART.1.0"] {
        let error = save_private(&store.path().join(name), b"data").unwrap_err();
        assert_eq!(error.kind(), std::io::ErrorKind::InvalidInput, "{name}");
    }
    assert_eq!(std::fs::read_dir(store.path()).unwrap().count(), 0);
    // A name of 255 bytes still saves under its safe name.
    save_private(&store.path().join(safe_name(&long)), b"long").unwrap();
    std::fs::remove_file(store.path().join(safe_name(&long))).unwrap();
    // The safe name saves as usual.
    let path = store.path().join(safe_name(&own));
    save_private(&path, b"data").unwrap();
    assert_eq!(std::fs::read(&path).unwrap(), b"data");
    assert_eq!(std::fs::read_dir(store.path()).unwrap().count(), 1);
}

#[test]
fn downloads_allow_a_250_byte_destination_filename() {
    use whatsapp_mcp_bridge::send::save_private;
    let store = tempfile::tempdir().unwrap();
    let filename = format!("{}.bin", "a".repeat(246));
    assert_eq!(filename.len(), 250);
    let path = store.path().join(filename);
    save_private(&path, b"complete download with a long filename").unwrap();
    assert_eq!(
        std::fs::read(&path).unwrap(),
        b"complete download with a long filename"
    );
    assert_eq!(std::fs::read_dir(store.path()).unwrap().count(), 1);
}
