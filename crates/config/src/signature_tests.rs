//! Tests of the request signature. Hard-coded tokens and nonces are fine here
//! and only in test files: CodeQL skips its hard-coded key rule in them
//! (.github/workflows/codeql.yml).

use super::*;

const TOKEN: &str = "0123456789abcdef0123456789abcdef";
const NONCE: &str = "00112233445566778899aabbccddeeff";

#[test]
fn a_signature_verifies_only_for_its_request() {
    let header = sign(TOKEN, "POST", "/api/send", 1_800_000_000, NONCE, b"{}");
    let signature = Signature::parse(&header).unwrap();
    assert_eq!(signature.time, 1_800_000_000);
    assert_eq!(signature.nonce, NONCE);
    assert!(signature.verify(TOKEN, "POST", "/api/send", b"{}"));
    assert!(!signature.verify(
        "another token of at least 32 chars",
        "POST",
        "/api/send",
        b"{}"
    ));
    assert!(!signature.verify(TOKEN, "POST", "/api/delete", b"{}"));
    assert!(!signature.verify(TOKEN, "POST", "/api/send", b"{\"a\":1}"));
    // The time and the nonce are signed too.
    let later = header.replacen("t=1800000000", "t=1800000001", 1);
    assert!(
        !Signature::parse(&later)
            .unwrap()
            .verify(TOKEN, "POST", "/api/send", b"{}")
    );
}

#[test]
fn malformed_headers_are_refused() {
    let good = sign(TOKEN, "POST", "/api/send", 1, NONCE, b"");
    assert!(Signature::parse(&good).is_some());
    for bad in [
        "",
        "t=1",
        &good.replacen("t=1", "t=x", 1),
        &good.replacen(NONCE, "short", 1),
        &good.replacen(NONCE, &"g".repeat(32), 1),
        &format!("{good},x=1"),
        &good[..good.len() - 1],
    ] {
        assert_eq!(Signature::parse(bad), None, "{bad}");
    }
}
