//! The API's backend on the WhatsApp connection: sending text and files,
//! reactions, downloading media, and reading groups. The plain parts are in [`crate::send`].

use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use whatsapp_mcp_store::ensure_private_dir;
use whatsapp_rust::download::{ClientDownloadError, DownloadLimits, DownloadParams, MediaType};
use whatsapp_rust::prelude::*;
use whatsapp_rust::{
    EditRequest, GroupError, GroupMetadata, IqError, MediaKey, MediaRetryResult,
    MediaReuploadRequest, MessageId, MessageRef, SendRequest as WaSendRequest, UploadOptions,
};

use crate::api::{Backend, Downloaded, GroupInfo, GroupMember, SendRequest, allowed_media_path};
use crate::jid::{GROUP_SERVER, Jid as TextJid};
use crate::log;
use crate::receive;
use crate::run::Shared;
use crate::send::{self, Kind, SenderError, Uploaded};

/// How long the sender's phone gets to upload expired media again: 45 s,
/// plus 15 s for the download.
const MEDIA_RETRY_TIMEOUT: Duration = Duration::from_secs(60);

pub(crate) struct Live {
    pub(crate) shared: Arc<Shared>,
    pub(crate) client: Arc<Client>,
    /// The folder downloads go into, one subfolder per chat.
    pub(crate) store_dir: PathBuf,
    /// The only folder files may be sent from.
    pub(crate) media_dir: Option<String>,
}

impl Backend for Live {
    async fn send(&self, request: SendRequest) -> (bool, String, Option<String>) {
        match self.send_message(&request).await {
            Ok(id) => (
                true,
                format!("Message sent to {}", request.recipient),
                Some(id),
            ),
            Err(reason) => (false, reason, None),
        }
    }

    async fn edit(&self, message_id: String, chat_jid: String, message: String) -> (bool, String) {
        match self.edit_message(&message_id, &chat_jid, &message).await {
            Ok(()) => (true, "Message edited".into()),
            Err(reason) => (false, reason),
        }
    }

    async fn delete(&self, message_id: String, chat_jid: String) -> (bool, String) {
        match self.delete_message(&message_id, &chat_jid).await {
            Ok(()) => (true, "Message deleted for everyone".into()),
            Err(reason) => (false, reason),
        }
    }

    async fn react(&self, message_id: String, chat_jid: String, emoji: String) -> (bool, String) {
        match self.send_reaction(&message_id, &chat_jid, &emoji).await {
            Ok(()) if emoji.is_empty() => (true, "Reaction removed".into()),
            Ok(()) => (true, format!("Reaction {emoji} sent")),
            Err(reason) => (false, reason),
        }
    }

    async fn download(&self, message_id: String, chat_jid: String) -> Result<Downloaded, String> {
        self.download_media(&message_id, &chat_jid).await
    }

    async fn group_info(&self, group: TextJid) -> Result<GroupInfo, String> {
        self.check_connected()?;
        let jid = library_jid(&group)?;
        let groups = self.client.groups();
        let mut metadata = groups.fetch_metadata(&jid).await.map_err(group_error)?;
        // LID-addressed groups often leave out members' phone numbers.
        groups.resolve_participant_addresses(&mut metadata).await;
        let own: Vec<String> = [self.client.pn(), self.client.lid()]
            .into_iter()
            .flatten()
            .map(|jid| jid.user.to_string())
            .collect();
        Ok(group_info(&group, metadata, &own))
    }

    fn counterpart(&self, jid: &TextJid) -> Option<TextJid> {
        receive::counterpart(&self.shared.writer(), jid)
            .ok()
            .flatten()
    }

    fn alert(&self, what: &str) {
        crate::run::security_alert(&self.shared, &self.client, what);
    }
}

impl Live {
    fn check_connected(&self) -> Result<(), String> {
        if self.shared.is_connected() {
            Ok(())
        } else {
            Err("Not connected to WhatsApp".into())
        }
    }

    /// Sends a message; its ID.
    async fn send_message(&self, request: &SendRequest) -> Result<String, String> {
        self.check_connected()?;
        let recipient = TextJid::parse_recipient(&request.recipient)
            .map_err(|e| format!("Error parsing JID: {e}"))?;
        let to = library_jid(&recipient).map_err(|e| format!("Error parsing JID: {e}"))?;

        let mut msg = if request.media_path.is_empty() {
            let mut msg = wa::Message::default();
            msg.conversation = Some(request.message.clone());
            msg
        } else {
            self.media_message(&request.media_path, &request.message)
                .await?
        };
        send::attach_context_info(
            &mut msg,
            &request.message,
            send::context_info(
                &request.reply_to_message_id,
                &request.reply_to_sender_jid,
                &request.mentions,
            ),
        );

        let sent = self
            .client
            .send(WaSendRequest::new(&to, msg))
            .await
            .map_err(|e| format!("Error sending message: {e}"))?;
        self.store_sent(&recipient, &sent, "send");
        Ok(sent.message_id.to_string())
    }

    /// Reads, uploads and describes a file from the media folder.
    async fn media_message(&self, media_path: &str, caption: &str) -> Result<wa::Message, String> {
        let (file, path) = allowed_media_path(self.media_dir.as_deref(), media_path)
            .map_err(|e| format!("Media path rejected: {e}"))?;
        let mut data = Vec::new();
        tokio::io::AsyncReadExt::read_to_end(&mut tokio::fs::File::from_std(file), &mut data)
            .await
            .map_err(|e| format!("Error reading media file: {e}"))?;
        let (kind, mime) = send::media_kind(&path);
        let voice = match kind {
            Kind::Audio => Some(
                send::analyze_ogg_opus(&data)
                    .map_err(|e| format!("Failed to analyze Ogg Opus file: {e}"))?,
            ),
            _ => None,
        };
        let media_type = match kind {
            Kind::Image => MediaType::Image,
            Kind::Video => MediaType::Video,
            Kind::Audio => MediaType::Audio,
            Kind::Document => MediaType::Document,
        };
        let upload = self
            .client
            .upload(data, media_type, UploadOptions::default())
            .await
            .map_err(|e| format!("Error uploading media: {e}"))?;
        // Never log the upload itself: its URL and key together open the file.
        log::line(&format!("Media uploaded ({} bytes)", upload.file_length));
        let uploaded = Uploaded {
            url: upload.url,
            direct_path: upload.direct_path,
            media_key: upload.media_key.as_bytes().to_vec(),
            file_sha256: upload.file_sha256.as_bytes().to_vec(),
            file_enc_sha256: upload.file_enc_sha256.as_bytes().to_vec(),
            file_length: upload.file_length,
            media_key_timestamp: upload.media_key_timestamp,
            streaming_sidecar: upload.streaming_sidecar.map(|s| s.into_vec()),
        };
        let file_name = path
            .file_name()
            .map(|n| n.to_string_lossy().into_owned())
            .unwrap_or_default();
        Ok(send::media_message(
            kind, &mime, &uploaded, caption, &file_name, voice,
        ))
    }

    async fn send_reaction(
        &self,
        message_id: &str,
        chat_jid: &str,
        emoji: &str,
    ) -> Result<(), String> {
        self.check_connected()?;
        let (chat_text, chat, sender) = self.stored_target(message_id, chat_jid)?;
        let from_me = sender.is_none();
        let id = MessageId::new(message_id).map_err(|e| format!("Error sending reaction: {e}"))?;
        let target = MessageRef::new(&chat, id, sender.as_ref(), from_me)
            .map_err(|e| format!("Error sending reaction: {e}"))?;
        let sent = self
            .client
            .send_reaction(&target, emoji)
            .await
            .map_err(|e| format!("Error sending reaction: {e}"))?;
        // Stored like a received reaction, as "[reaction: 👍]".
        self.store_sent(&chat_text, &sent, "react");
        Ok(())
    }

    /// Replaces the text of one of my own text messages, within WhatsApp's
    /// edit window. Checked against the stored message before sending.
    async fn edit_message(
        &self,
        message_id: &str,
        chat_jid: &str,
        text: &str,
    ) -> Result<(), String> {
        self.check_connected()?;
        let (chat_text, chat, sender) = self.stored_target(message_id, chat_jid)?;
        let (media_type, sent) = {
            let writer = self.shared.writer();
            let stored_chat = chat_text.to_string();
            let media = writer
                .media_info(message_id, &stored_chat)
                .map_err(|e| format!("Error finding message: {e}"))?;
            let sent = writer
                .message_time(message_id, &stored_chat)
                .map_err(|e| format!("Error finding message: {e}"))?;
            (media.map(|m| m.media_type).unwrap_or_default(), sent)
        };
        if let Some(refusal) = send::edit_refusal(
            sender.is_none(),
            &media_type,
            sent,
            &jiff::ZonedDateTime::now(),
        ) {
            return Err(refusal.into());
        }
        let mut msg = wa::Message::default();
        msg.conversation = Some(text.to_string());
        let id = MessageId::new(message_id).map_err(|e| format!("Error editing message: {e}"))?;
        let target = MessageRef::new(&chat, id, None, true)
            .map_err(|e| format!("Error editing message: {e}"))?;
        let sent = self
            .client
            .edit_message(EditRequest::new(target, msg))
            .await
            .map_err(|e| format!("Error editing message: {e}"))?;
        // Stored like a received edit, as "[edited] …".
        self.store_sent(&chat_text, &sent, "edit");
        Ok(())
    }

    /// Deletes a message for everyone: my own, or someone else's in a group
    /// (WhatsApp checks that I am an admin there).
    async fn delete_message(&self, message_id: &str, chat_jid: &str) -> Result<(), String> {
        self.check_connected()?;
        let (chat_text, chat, sender) = self.stored_target(message_id, chat_jid)?;
        if sender.is_some() && chat_text.server != GROUP_SERVER {
            return Err(
                "Only your own messages can be deleted, or someone else's in a group where you are an admin"
                    .into(),
            );
        }
        let id = MessageId::new(message_id).map_err(|e| format!("Error deleting message: {e}"))?;
        let target = MessageRef::new(&chat, id, sender.as_ref(), sender.is_none())
            .map_err(|e| format!("Error deleting message: {e}"))?;
        let sent = self
            .client
            .revoke_message(&target)
            .await
            .map_err(|e| format!("Error deleting message: {e}"))?;
        // Stored like a received delete, as "[message deleted]".
        self.store_sent(&chat_text, &sent, "delete");
        Ok(())
    }

    /// The chat a stored message is in, as text and for the library, and
    /// its sender: `None` for my own messages. `chat_jid` may name the
    /// contact by phone number or by LID; the message may be stored under
    /// the other.
    fn stored_target(
        &self,
        message_id: &str,
        chat_jid: &str,
    ) -> Result<(TextJid, Jid, Option<Jid>), String> {
        let given = TextJid::parse(chat_jid).map_err(|e| format!("Error parsing chat JID: {e}"))?;
        let (stored, sender) = {
            let writer = self.shared.writer();
            let stored = send::stored_chat_jid(&writer, message_id, &given)
                .map_err(|e| format!("Error finding message: {e}"))?
                .ok_or("Message not found in this chat")?;
            let sender = send::original_sender(&writer, message_id, &stored);
            (stored, sender)
        };
        let chat_text =
            TextJid::parse(&stored).map_err(|e| format!("Error parsing chat JID: {e}"))?;
        let chat = library_jid(&chat_text).map_err(|e| format!("Error parsing chat JID: {e}"))?;
        let sender = match sender {
            Ok(sender) => sender,
            Err(SenderError::NotFound) => return Err("Message not found in this chat".into()),
            Err(SenderError::Store(e)) => return Err(format!("Error finding message: {e}")),
            Err(SenderError::Sender(e)) => return Err(format!("Error parsing sender: {e}")),
        };
        let sender = sender
            .map(|s| library_jid(&s))
            .transpose()
            .map_err(|e| format!("Error parsing sender: {e}"))?;
        Ok((chat_text, chat, sender))
    }

    /// Stores a sent message in the chat that already exists for the
    /// recipient (phone number or LID). The library reports no event for
    /// messages this client sends. Also records the `action` (`send`,
    /// `react`, `edit` or `delete`) for the activity report (#141).
    fn store_sent(&self, recipient: &TextJid, sent: &SendResult, action: &str) {
        let Some(own) = self.client.pn() else {
            return;
        };
        let writer = self.shared.writer();
        let chat_jid = match send::outgoing_chat_jid(&writer, recipient) {
            Ok(chat_jid) => chat_jid,
            Err(e) => {
                log::warning(&format!(
                    "Failed to store sent message: {}",
                    log::clean(&e.to_string())
                ));
                return;
            }
        };
        let now = jiff::ZonedDateTime::now();
        let row = send::sent_message(
            sent.message_id.as_str(),
            &chat_jid,
            &own.user,
            &sent.message,
            &now,
        );
        if let Err(e) = writer.store_chat(&chat_jid, "", &now) {
            log::warning(&format!(
                "Failed to store chat for sent message: {}",
                log::clean(&e.to_string())
            ));
            return;
        }
        if let Err(e) = writer.store_message(&row) {
            log::warning(&format!(
                "Failed to store sent message: {}",
                log::clean(&e.to_string())
            ));
        }
        if let Err(e) = writer.store_action(action, &chat_jid, sent.message_id.as_str(), &now) {
            log::warning(&format!(
                "Failed to record the {action} for the activity report: {}",
                log::clean(&e.to_string())
            ));
        }
    }

    async fn download_media(&self, message_id: &str, chat_jid: &str) -> Result<Downloaded, String> {
        // The message may be stored under the contact's other ID (phone
        // number or LID): use the stored one for the lookup, folder and file
        // name, so either ID finds the same download (#129).
        let stored = match TextJid::parse(chat_jid) {
            Ok(given) => send::stored_chat_jid(&self.shared.writer(), message_id, &given)
                .map_err(|e| format!("failed to find message: {e}"))?,
            Err(_) => None,
        };
        let chat_jid = stored.as_deref().unwrap_or(chat_jid);
        let info = self
            .shared
            .writer()
            .media_info(message_id, chat_jid)
            .map_err(|e| format!("failed to find message: {e}"))?
            .ok_or("failed to find message: sql: no rows in result set")?;
        if info.media_type.is_empty() {
            return Err("not a media message".into());
        }
        let chat_dir = self.store_dir.join(send::safe_chat_dir(chat_jid));
        let message_dir = send::message_dir(message_id)
            .ok_or("the message ID is empty or too long to save its media")?;
        let dir = std::path::absolute(chat_dir.join(message_dir))
            .map_err(|e| format!("failed to get absolute path: {e}"))?;
        ensure_private_dir(&chat_dir)
            .and_then(|()| ensure_private_dir(&dir))
            .map_err(|e| format!("failed to create chat directory: {e}"))?;
        let name = send::safe_name(&info.filename);
        let path = dir.join(&name);
        // safe_name keeps the name one plain component; this keeps it so.
        if path.parent() != Some(dir.as_path()) {
            return Err("unsafe media file name".into());
        }
        let found = || Downloaded {
            media_type: info.media_type.clone(),
            filename: name.clone(),
            path: path.to_string_lossy().into_owned(),
        };
        if path.exists() {
            return Ok(found());
        }

        if info.url.is_empty()
            || info.media_key.is_empty()
            || info.file_sha256.is_empty()
            || info.file_enc_sha256.is_empty()
            || info.file_length == 0
        {
            return Err("incomplete media information for download".into());
        }
        log::line(&format!(
            "Attempting to download media for message {} in chat {}...",
            log::clean(message_id),
            log::clean(chat_jid)
        ));
        let media_type = match info.media_type.as_str() {
            "image" => MediaType::Image,
            "video" => MediaType::Video,
            "audio" => MediaType::Audio,
            "document" => MediaType::Document,
            other => return Err(format!("unsupported media type: {}", log::clean(other))),
        };
        let params = |direct_path: &str| {
            DownloadParams::encrypted(
                direct_path,
                &info.media_key,
                &info.file_sha256,
                &info.file_enc_sha256,
                info.file_length,
                media_type,
            )
            .map_err(|e| format!("failed to download media: {e}"))
        };

        let first = self
            .client
            .download(
                &params(&send::direct_path_from_url(&info.url))?,
                DownloadLimits::default(),
            )
            .await;
        let data = match first {
            Ok(data) => data,
            Err(ClientDownloadError::ReferenceRejected(e)) => {
                // Expired on WhatsApp's servers: ask the sender's phone.
                log::warning(&format!(
                    "Media download failed ({}); asking the sender's phone to upload it again...",
                    log::clean(&e.to_string())
                ));
                let direct_path = tokio::time::timeout(
                    MEDIA_RETRY_TIMEOUT,
                    self.reupload(message_id, chat_jid, &info.media_key),
                )
                .await
                .map_err(|_| {
                    "failed to download media: timed out waiting for the sender's phone to upload the media again (it must be online)".to_string()
                })?
                .map_err(|e| format!("failed to download media: {e}"))?;
                self.client
                    .download(&params(&direct_path)?, DownloadLimits::default())
                    .await
                    .map_err(|e| format!("failed to download media: {e}"))?
            }
            Err(e) => return Err(format!("failed to download media: {e}")),
        };

        send::save_private(&path, &data).map_err(|e| format!("failed to save media file: {e}"))?;
        if self.shared.log_content {
            log::line(&format!(
                "Successfully downloaded {} media to {} ({} bytes)",
                info.media_type,
                path.display(),
                data.len()
            ));
        } else {
            log::line(&format!(
                "Successfully downloaded {} media ({} bytes)",
                info.media_type,
                data.len()
            ));
        }
        Ok(found())
    }

    /// Asks the sender's phone to upload a message's media again; the new
    /// direct path. The phone must be online.
    async fn reupload(
        &self,
        message_id: &str,
        chat_jid: &str,
        media_key: &[u8],
    ) -> Result<String, String> {
        let chat = TextJid::parse(chat_jid)
            .ok()
            .and_then(|c| library_jid(&c).ok())
            .ok_or("invalid chat JID")?;
        let sender = {
            let writer = self.shared.writer();
            send::original_sender(&writer, message_id, chat_jid)
        };
        let sender = match sender {
            Ok(sender) => sender,
            Err(SenderError::NotFound) => {
                return Err("failed to look up message sender: not found".into());
            }
            Err(SenderError::Store(e)) => {
                return Err(format!("failed to look up message sender: {e}"));
            }
            Err(SenderError::Sender(e)) => return Err(format!("invalid sender: {e}")),
        };
        let sender = sender
            .map(|s| library_jid(&s))
            .transpose()
            .map_err(|e| format!("invalid sender: {e}"))?;
        let media_key =
            MediaKey::try_from(media_key).map_err(|_| "the stored media key is not 32 bytes")?;
        let id = MessageId::new(message_id).map_err(|e| e.to_string())?;
        let target = MessageRef::new(&chat, id, sender.as_ref(), sender.is_none())
            .map_err(|e| e.to_string())?;
        let result = self
            .client
            .media_reupload()
            .request(&MediaReuploadRequest {
                target,
                media_key: &media_key,
            })
            .await
            .map_err(|e| format!("failed to request media retry: {e}"))?;
        match result {
            MediaRetryResult::Success { direct_path, .. } if direct_path.is_empty() => {
                Err("media retry returned an empty path".into())
            }
            MediaRetryResult::Success { direct_path, .. } => Ok(direct_path),
            other => Err(format!(
                "the sender's phone could not provide the media: {other:?}"
            )),
        }
    }
}

/// A group for the API. `own` has this account's phone number and LID
/// (user parts), to mark which member is me.
fn group_info(group: &TextJid, metadata: GroupMetadata, own: &[String]) -> GroupInfo {
    let participants = metadata
        .participants
        .iter()
        .map(|p| {
            let ids = [Some(&p.jid), p.phone_number.as_ref(), p.lid.as_ref()];
            GroupMember {
                jid: p.jid.to_string(),
                phone_number: p.phone_number.as_ref().map(ToString::to_string),
                lid: p.lid.as_ref().map(ToString::to_string),
                role: if p.is_super_admin() {
                    "superadmin"
                } else if p.is_admin() {
                    "admin"
                } else {
                    "member"
                }
                .into(),
                is_me: ids
                    .into_iter()
                    .flatten()
                    .any(|id| own.iter().any(|user| *user == *id.user)),
            }
        })
        .collect();
    GroupInfo {
        jid: group.to_string(),
        subject: metadata.subject.filter(|s| !s.is_empty()),
        description: metadata.description.filter(|d| !d.is_empty()),
        creation_time: metadata.creation_time,
        announce: metadata.is_announcement,
        locked: metadata.is_locked,
        participant_count: metadata.participant_count,
        participants,
    }
}

/// Why a group could not be read, in words for the model.
fn group_error(error: GroupError) -> String {
    match &error {
        GroupError::Iq(IqError::ServerError { code: 403, .. }) => {
            "this account is not in the group (any more)".into()
        }
        GroupError::Iq(IqError::ServerError { code: 404, .. }) => "there is no such group".into(),
        GroupError::Iq(IqError::NotConnected) => "Not connected to WhatsApp".into(),
        _ => error.to_string(),
    }
}

/// whatsapp-rust's JID for one of the bridge's.
fn library_jid(jid: &TextJid) -> Result<Jid, String> {
    jid.to_string().parse::<Jid>().map_err(|e| e.to_string())
}
