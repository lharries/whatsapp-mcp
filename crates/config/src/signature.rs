//! Signed requests to the bridge API. `serve` signs each request with the
//! bridge token instead of sending the token, so a program that listens on
//! the bridge's port while the bridge is down learns no token. The bridge
//! refuses a signature that is old or whose nonce it has already seen, so a
//! captured request cannot be sent again.

use hmac::{Hmac, KeyInit, Mac};
use sha2::Sha256;

/// The header that carries the signature.
pub const SIGNATURE_HEADER: &str = "X-Bridge-Signature";

/// How far, in seconds, the time of a signature may be from the bridge's
/// clock. Both run on one computer, so the clocks agree.
pub const SIGNATURE_WINDOW: i64 = 60;

/// The length of a nonce, in hex digits (16 random bytes).
pub const NONCE_LEN: usize = 32;

fn mac(token: &str, method: &str, path: &str, time: i64, nonce: &str, body: &[u8]) -> Hmac<Sha256> {
    let mut mac = Hmac::<Sha256>::new_from_slice(token.as_bytes()).expect("HMAC takes any key");
    mac.update(format!("{method}\n{path}\n{time}\n{nonce}\n").as_bytes());
    mac.update(body);
    mac
}

/// The header value for one request: `t=<unix seconds>,n=<nonce>,s=<hex
/// HMAC-SHA256 of method, path, time, nonce and body>`.
pub fn sign(token: &str, method: &str, path: &str, time: i64, nonce: &str, body: &[u8]) -> String {
    let digest = mac(token, method, path, time, nonce, body)
        .finalize()
        .into_bytes();
    let hex: String = digest.iter().map(|b| format!("{b:02x}")).collect();
    format!("t={time},n={nonce},s={hex}")
}

/// A signature header, read but not yet checked.
#[derive(Debug, PartialEq)]
pub struct Signature {
    pub time: i64,
    pub nonce: String,
    digest: Vec<u8>,
}

impl Signature {
    /// Reads a header value; `None` when it is not in the form `sign` makes.
    pub fn parse(header: &str) -> Option<Signature> {
        let mut parts = header.split(',');
        let time = parts.next()?.strip_prefix("t=")?.parse().ok()?;
        let nonce = parts.next()?.strip_prefix("n=")?;
        let hex = parts.next()?.strip_prefix("s=")?;
        let is_hex = |s: &str| s.bytes().all(|b| b.is_ascii_hexdigit());
        if parts.next().is_some()
            || nonce.len() != NONCE_LEN
            || !is_hex(nonce)
            || hex.len() != 64
            || !is_hex(hex)
        {
            return None;
        }
        let digest = (0..64)
            .step_by(2)
            .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).ok())
            .collect::<Option<Vec<u8>>>()?;
        Some(Signature {
            time,
            nonce: nonce.to_string(),
            digest,
        })
    }

    /// Whether the request was signed with `token`, compared in constant
    /// time. The caller checks the time and the nonce.
    pub fn verify(&self, token: &str, method: &str, path: &str, body: &[u8]) -> bool {
        mac(token, method, path, self.time, &self.nonce, body)
            .verify_slice(&self.digest)
            .is_ok()
    }
}

#[cfg(test)]
#[path = "signature_tests.rs"]
mod tests;
