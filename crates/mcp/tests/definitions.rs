//! The tool definitions and server instructions must stay exactly as
//! recorded in the parity harness's golden files, apart from the random
//! part of the tag that marks text from others (#152).

use std::collections::BTreeMap;

use rmcp::ServerHandler;
use serde_json::Value;
use whatsapp_mcp_config::Config;
use whatsapp_mcp_server::{SEND_TOOLS, SERVER_NAME, SESSION_TAG, ServeOptions, Server};

fn golden(profile: &str) -> Value {
    let path = format!(
        "{}/../../parity/golden/{profile}/_server.json",
        env!("CARGO_MANIFEST_DIR")
    );
    serde_json::from_str(&std::fs::read_to_string(&path).expect(&path)).unwrap()
}

/// `value` with this run's tag in its plain form, as the golden files have
/// it. The plain form must not be served at all.
fn plain(value: Value) -> Value {
    let tagged = value.to_string();
    assert!(!tagged.contains("<message_content>"), "{tagged}");
    serde_json::from_str(&tagged.replace(SESSION_TAG.as_str(), "message_content")).unwrap()
}

/// Tool definitions as JSON, by name.
fn by_name(tools: impl IntoIterator<Item = Value>) -> BTreeMap<String, Value> {
    tools
        .into_iter()
        .map(|t| (t["name"].as_str().unwrap().to_string(), t))
        .collect()
}

fn server(full_control: bool) -> Server {
    let config = Config::load_from(
        |name| Ok((full_control && name == "WHATSAPP_FULL_CONTROL").then(|| "1".to_string())),
        None,
    )
    .unwrap();
    Server::new(
        &config,
        ServeOptions {
            store_dir: "store".into(),
            bridge_url: "http://127.0.0.1:1/api".into(),
        },
    )
}

fn published(server: &Server) -> BTreeMap<String, Value> {
    by_name(
        server
            .tools()
            .iter()
            .map(|t| plain(serde_json::to_value(t).unwrap())),
    )
}

#[test]
fn name_and_instructions_match_the_python_server() {
    let golden = golden("default");
    assert_eq!(golden["name"], SERVER_NAME);
    let instructions = server(true).get_info().instructions.unwrap();
    assert!(instructions.contains(&format!("<{}>", *SESSION_TAG)));
    assert_eq!(golden["instructions"], plain(Value::String(instructions)));
}

#[test]
fn tools_match_the_python_server() {
    let want = by_name(golden("default")["tools"].as_array().unwrap().clone());
    assert_eq!(published(&server(true)), want);
}

/// Without full control (the default) the server is read-only.
#[test]
fn without_full_control_exactly_the_send_tools_are_hidden() {
    let want = by_name(golden("read_only_env")["tools"].as_array().unwrap().clone());
    let got = published(&server(false));
    assert_eq!(got, want);
    let all = published(&server(true));
    let hidden: Vec<&str> = all
        .keys()
        .filter(|name| !got.contains_key(*name))
        .map(String::as_str)
        .collect();
    let mut send = SEND_TOOLS.to_vec();
    send.sort_unstable();
    assert_eq!(hidden, send);
}
