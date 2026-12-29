//! The client for the bridge's local API (`/api/send`, `/api/react`,
//! `/api/download`): POST with JSON, signed with the bridge token. The token
//! itself is never sent, so whatever listens on the bridge's port cannot
//! learn it. The bridge reads requests strictly, so send only the fields it
//! knows (`crates/bridge/src/api.rs`).

use std::time::Duration;

use serde_json::{Map, Value};
use whatsapp_mcp_config::{NONCE_LEN, SIGNATURE_HEADER, sign};

/// How long to wait for the bridge to accept the connection.
const CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
/// How long to wait for its answer: generous, because the bridge uploads
/// media to WhatsApp before it responds.
const ANSWER_TIMEOUT: Duration = Duration::from_secs(300);

pub struct Bridge {
    base_url: String,
    token: Option<String>,
    agent: ureq::Agent,
}

/// What the bridge answered.
pub enum Answer {
    /// Any HTTP status, with the body as JSON when it is a JSON object.
    Reply {
        status: u16,
        json: Option<Map<String, Value>>,
        text: String,
    },
    /// No answer in time; a send may still have gone through.
    Timeout,
    /// No answer at all: no token, nothing listening, a broken connection.
    Failed(String),
}

impl Bridge {
    pub fn new(base_url: &str, token: Option<&str>) -> Bridge {
        let config = ureq::Agent::config_builder()
            .timeout_connect(Some(CONNECT_TIMEOUT))
            .timeout_recv_response(Some(ANSWER_TIMEOUT))
            .timeout_recv_body(Some(ANSWER_TIMEOUT))
            .http_status_as_error(false)
            .build();
        Bridge {
            base_url: base_url.trim_end_matches('/').to_string(),
            token: token.filter(|t| !t.is_empty()).map(str::to_string),
            agent: ureq::Agent::new_with_config(config),
        }
    }

    /// POSTs `payload` to `<base>/<path>`.
    pub fn post(&self, path: &str, payload: &Value) -> Answer {
        let Some(token) = &self.token else {
            return Answer::Failed("bridge_token (WHATSAPP_BRIDGE_TOKEN) is not set".to_string());
        };
        let url = format!("{}/{path}", self.base_url);
        let signed_path = match url.parse::<ureq::http::Uri>() {
            Ok(uri) => uri.path().to_string(),
            Err(e) => return Answer::Failed(format!("invalid bridge URL {url}: {e}")),
        };
        let body = serde_json::to_vec(payload).expect("JSON values serialise");
        let time = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map_or(0, |d| d.as_secs() as i64);
        let mut random = [0u8; NONCE_LEN / 2];
        if let Err(e) = getrandom::fill(&mut random) {
            return Answer::Failed(format!("no random number for the request: {e}"));
        }
        let nonce: String = random.iter().map(|b| format!("{b:02x}")).collect();
        let response = self
            .agent
            .post(&url)
            .header(
                SIGNATURE_HEADER,
                sign(token, "POST", &signed_path, time, &nonce, &body),
            )
            .header("Content-Type", "application/json")
            .send(&body[..]);
        let mut response = match response {
            Ok(response) => response,
            Err(ureq::Error::Timeout(_)) => return Answer::Timeout,
            Err(e) => return Answer::Failed(e.to_string()),
        };
        let status = response.status().as_u16();
        let text = match response.body_mut().read_to_string() {
            Ok(text) => text,
            Err(ureq::Error::Timeout(_)) => return Answer::Timeout,
            Err(e) => return Answer::Failed(e.to_string()),
        };
        let json = match serde_json::from_str::<Value>(&text) {
            Ok(Value::Object(map)) => Some(map),
            _ => None,
        };
        Answer::Reply { status, json, text }
    }
}
