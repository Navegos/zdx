//! Claude thinking replay: on Anthropic's first-party routes a later turn
//! sends earlier turns' signed thinking back, stamped with the request's
//! origin; `claude_thinking_replay = false` turns it off; a 400 that rejects
//! the replayed thinking is sent once more without it.

use std::fmt::Write as _;
use std::fs;
use std::path::Path;
use std::sync::{Arc, Mutex};

use serde_json::{Value, json};
use tempfile::TempDir;
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, Request, ResponseTemplate};

use crate::fixtures::sse_response;

const SUBSCRIPTION_MODEL: &str = "claude-cli:claude-sonnet-5@high";
const API_KEY_MODEL: &str = "anthropic:claude-sonnet-5@high";

fn can_bind_localhost() -> bool {
    std::net::TcpListener::bind("127.0.0.1:0").is_ok()
}

/// One assistant message with a signed thinking block and a text block.
fn thinking_sse(signature: &str, text: &str) -> String {
    let events = [
        (
            "message_start",
            json!({"type": "message_start", "message": {"id": "msg_1", "type": "message",
            "role": "assistant", "content": [], "model": "claude-sonnet-5", "stop_reason": null,
            "usage": {"input_tokens": 10, "output_tokens": 1}}}),
        ),
        (
            "content_block_start",
            json!({"type": "content_block_start", "index": 0,
            "content_block": {"type": "thinking", "thinking": "", "signature": ""}}),
        ),
        (
            "content_block_delta",
            json!({"type": "content_block_delta", "index": 0,
            "delta": {"type": "thinking_delta", "thinking": "synthetic reasoning"}}),
        ),
        (
            "content_block_delta",
            json!({"type": "content_block_delta", "index": 0,
            "delta": {"type": "signature_delta", "signature": signature}}),
        ),
        (
            "content_block_stop",
            json!({"type": "content_block_stop", "index": 0}),
        ),
        (
            "content_block_start",
            json!({"type": "content_block_start", "index": 1,
            "content_block": {"type": "text", "text": ""}}),
        ),
        (
            "content_block_delta",
            json!({"type": "content_block_delta", "index": 1,
            "delta": {"type": "text_delta", "text": text}}),
        ),
        (
            "content_block_stop",
            json!({"type": "content_block_stop", "index": 1}),
        ),
        (
            "message_delta",
            json!({"type": "message_delta", "delta": {"stop_reason": "end_turn"},
            "usage": {"output_tokens": 5}}),
        ),
        ("message_stop", json!({"type": "message_stop"})),
    ];
    let mut sse = String::new();
    for (event, data) in events {
        writeln!(sse, "event: {event}\ndata: {data}\n").unwrap();
    }
    sse
}

/// Signatures of the thinking blocks in a request's assistant messages
/// before its last user message (earlier turns, for a turn's first request).
fn earlier_signatures(request: &Value) -> Vec<String> {
    let messages = request["messages"].as_array().unwrap();
    let last_user = messages.iter().rposition(|m| m["role"] == "user").unwrap();
    messages[..last_user]
        .iter()
        .filter(|m| m["role"] == "assistant")
        .flat_map(|m| m["content"].as_array().cloned().unwrap_or_default())
        .filter(|b| b["type"] == "thinking")
        .map(|b| b["signature"].as_str().unwrap_or_default().to_string())
        .collect()
}

fn cache_markers(request: &Value) -> usize {
    let blocks = |v: &Value| {
        v.as_array().map_or(0, |a| {
            a.iter()
                .filter(|b| b.get("cache_control").is_some())
                .count()
        })
    };
    blocks(&request["system"])
        + request["messages"]
            .as_array()
            .unwrap()
            .iter()
            .map(|m| blocks(&m["content"]))
            .sum::<usize>()
}

/// Origins persisted on the thread's Anthropic thinking tokens.
fn persisted_origins(home: &Path, thread: &str) -> Vec<String> {
    fs::read_to_string(home.join("threads").join(format!("{thread}.jsonl")))
        .unwrap()
        .lines()
        .map(|line| serde_json::from_str::<Value>(line).unwrap())
        .filter(|e| e["type"] == "reasoning" && e["replay"]["provider"] == "anthropic")
        .map(|e| {
            e["replay"]["origin"]
                .as_str()
                .unwrap_or_default()
                .to_string()
        })
        .collect()
}

struct Harness {
    home: TempDir,
    root: TempDir,
    server: MockServer,
    requests: Arc<Mutex<Vec<Value>>>,
}

/// A home with a `claude-cli` login and `extra_config`, and a mock Messages
/// endpoint that answers each request with `respond(request, nth)`.
async fn harness(
    extra_config: &str,
    respond: impl Fn(&Value, usize) -> ResponseTemplate + Send + Sync + 'static,
) -> Harness {
    let server = MockServer::start().await;
    let requests: Arc<Mutex<Vec<Value>>> = Arc::new(Mutex::new(Vec::new()));
    let seen = Arc::clone(&requests);
    Mock::given(method("POST"))
        .and(path("/v1/messages"))
        .respond_with(move |req: &Request| {
            let body: Value = req.body_json().unwrap_or(Value::Null);
            let mut seen = seen.lock().unwrap();
            seen.push(body.clone());
            respond(&body, seen.len())
        })
        .mount(&server)
        .await;
    let home = TempDir::new().unwrap();
    fs::write(
        home.path().join("config.toml"),
        format!(
            "{extra_config}\n[providers.claude_cli]\nbase_url = \"{}\"\n",
            server.uri()
        ),
    )
    .unwrap();
    let oauth = json!({"claude-cli": {"type": "oauth", "refresh": "r", "access": "a",
        "expires": 4_102_444_800_000_u64}});
    fs::write(home.path().join("oauth.json"), oauth.to_string()).unwrap();
    Harness {
        home,
        root: TempDir::new().unwrap(),
        server,
        requests,
    }
}

impl Harness {
    fn turn(&self, thread: &str, model: &str, prompt: &str) -> assert_cmd::assert::Assert {
        crate::fixtures::zdx_cmd()
            .env("ZDX_HOME", self.home.path())
            .env("ANTHROPIC_API_KEY", "test-api-key")
            .env("ANTHROPIC_BASE_URL", self.server.uri())
            .current_dir(self.root.path())
            .args([
                "--root",
                self.root.path().to_str().unwrap(),
                "--thread",
                thread,
            ])
            .args(["exec", "-m", model, "-p", prompt])
            .assert()
    }

    fn requests(&self) -> Vec<Value> {
        self.requests.lock().unwrap().clone()
    }
}

fn answer(nth: usize) -> ResponseTemplate {
    sse_response(&thinking_sse(&format!("sig-{nth}"), "done"))
}

#[tokio::test]
async fn test_later_turns_send_earlier_thinking_back_on_both_first_party_routes() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    for model in [SUBSCRIPTION_MODEL, API_KEY_MODEL] {
        let h = harness("", |_, nth| answer(nth)).await;
        h.turn("ordinary-thread", model, "one").success();
        h.turn("ordinary-thread", model, "two").success();
        h.turn("ordinary-thread", model, "three").success();

        let requests = h.requests();
        assert_eq!(requests.len(), 3, "{model}");
        assert!(earlier_signatures(&requests[0]).is_empty(), "{model}");
        assert_eq!(earlier_signatures(&requests[1]), vec!["sig-1"], "{model}");
        assert_eq!(
            earlier_signatures(&requests[2]),
            vec!["sig-1", "sig-2"],
            "{model}"
        );
        // Full system prompt and tools: the Claude Code prelude (claude-cli
        // only), the system prompt, and the last user block; later requests
        // also mark the previous turn's start. Never more than 4.
        let prelude = usize::from(model == SUBSCRIPTION_MODEL);
        let markers: Vec<usize> = requests.iter().map(cache_markers).collect();
        assert_eq!(
            markers,
            vec![2 + prelude, 3 + prelude, 3 + prelude],
            "{model}"
        );
        let origins = persisted_origins(h.home.path(), "ordinary-thread");
        assert_eq!(origins.len(), 3, "{model}");
        assert!(
            origins.iter().all(|o| !o.is_empty() && *o == origins[0]),
            "{model}: {origins:?}"
        );
    }
}

#[tokio::test]
async fn test_replay_off_sends_only_the_current_turn() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let h = harness("claude_thinking_replay = false", |_, nth| answer(nth)).await;
    h.turn("ordinary-thread", SUBSCRIPTION_MODEL, "one")
        .success();
    h.turn("ordinary-thread", SUBSCRIPTION_MODEL, "two")
        .success();
    let requests = h.requests();
    assert_eq!(requests.len(), 2);
    assert!(earlier_signatures(&requests[1]).is_empty());
    assert_eq!(
        persisted_origins(h.home.path(), "ordinary-thread"),
        vec![String::new(); 2]
    );
}

#[tokio::test]
async fn test_a_rejected_replay_is_sent_once_more_without_earlier_thinking() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let rejection = json!({"type": "error", "error": {"type": "invalid_request_error",
        "message": "messages.1.content.0: thinking block is bound to a different conversation"}});
    let h = harness("", move |body, nth| {
        if nth == 2 && !earlier_signatures(body).is_empty() {
            ResponseTemplate::new(400).set_body_json(rejection.clone())
        } else {
            answer(nth)
        }
    })
    .await;
    h.turn("ordinary-thread", SUBSCRIPTION_MODEL, "one")
        .success();
    h.turn("ordinary-thread", SUBSCRIPTION_MODEL, "two")
        .success();
    h.turn("ordinary-thread", SUBSCRIPTION_MODEL, "three")
        .success();

    let requests = h.requests();
    assert_eq!(requests.len(), 4, "one retry, never more");
    assert_eq!(earlier_signatures(&requests[1]), vec!["sig-1"]);
    assert!(
        earlier_signatures(&requests[2]).is_empty(),
        "the retry drops it"
    );
    // The retried answer is stamped with no origin, so the rejected block is
    // not sent again on the next turn either.
    assert!(earlier_signatures(&requests[3]).is_empty());
    let origins = persisted_origins(h.home.path(), "ordinary-thread");
    assert_eq!(origins.len(), 3);
    assert!(!origins[0].is_empty() && origins[1].is_empty() && !origins[2].is_empty());
}

#[tokio::test]
async fn test_other_failures_are_not_retried() {
    if !can_bind_localhost() {
        eprintln!("Skipping: cannot bind localhost TCP port in this environment.");
        return;
    }
    let other = json!({"type": "error", "error": {"type": "invalid_request_error",
        "message": "max_tokens: too large"}});
    let h = harness("", move |_, nth| {
        if nth == 1 {
            answer(nth)
        } else {
            ResponseTemplate::new(400).set_body_json(other.clone())
        }
    })
    .await;
    h.turn("ordinary-thread", SUBSCRIPTION_MODEL, "one")
        .success();
    h.turn("ordinary-thread", SUBSCRIPTION_MODEL, "two")
        .failure();
    assert_eq!(h.requests().len(), 2);
}
