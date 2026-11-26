//! Search modes of `zdx memory search` and the embedding scope of
//! `zdx memory index --embed`: keyword search of notes by default, explicit
//! thread keyword search, vector search over notes only, and no thread
//! embeddings. Every provider call goes to a local mock that counts them.

use std::fs;
use std::path::Path;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use predicates::prelude::*;
use serde_json::{Value, json};
use tempfile::TempDir;
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, Request, ResponseTemplate};

const THREAD_MARKER: &str = "threadonlymarker";

fn write_note(home: &TempDir, name: &str, body: &str) -> std::path::PathBuf {
    let notes = home.path().join("memory").join("Notes");
    fs::create_dir_all(&notes).unwrap();
    let path = notes.join(name);
    fs::write(&path, body).unwrap();
    path
}

fn set_age(path: &Path, age: Duration) {
    fs::File::options()
        .write(true)
        .open(path)
        .unwrap()
        .set_modified(SystemTime::now() - age)
        .unwrap();
}

fn write_thread(home: &TempDir, thread_id: &str, text: &str) {
    let threads = home.path().join("threads");
    fs::create_dir_all(&threads).unwrap();
    let lines = [
        json!({"type": "meta", "schema_version": 1, "ts": "2026-05-10T00:00:00Z"}),
        json!({"type": "message", "role": "user", "text": text, "ts": "2026-05-10T00:00:01Z"}),
    ];
    let body: Vec<String> = lines.iter().map(ToString::to_string).collect();
    fs::write(
        threads.join(format!("{thread_id}.jsonl")),
        body.join("\n") + "\n",
    )
    .unwrap();
}

fn write_config(home: &TempDir, base_url: &str) {
    fs::write(
        home.path().join("config.toml"),
        format!(
            r#"[memory.embeddings]
provider = "openai"
model = "test-embed"
base_url = "{base_url}"
usd_per_million_tokens = 0.02
max_run_tokens = 1000000
"#
        ),
    )
    .unwrap();
}

/// What the mock embeddings endpoint saw.
#[derive(Default)]
struct Calls {
    count: AtomicUsize,
    inputs: Mutex<Vec<String>>,
}

/// Mock embeddings: an input containing "zzfail" gets a 500; "river" or
/// "zzquery" map to [1, 0]; everything else to [0.6, 0.8].
async fn mount_mock(server: &MockServer) -> Arc<Calls> {
    let calls = Arc::new(Calls::default());
    let seen = Arc::clone(&calls);
    Mock::given(method("POST"))
        .and(path("/embeddings"))
        .respond_with(move |request: &Request| {
            seen.count.fetch_add(1, Ordering::SeqCst);
            let body: Value = serde_json::from_slice(&request.body).unwrap();
            let inputs: Vec<String> = body["input"]
                .as_array()
                .unwrap()
                .iter()
                .map(|input| input.as_str().unwrap_or_default().to_lowercase())
                .collect();
            seen.inputs.lock().unwrap().extend(inputs.iter().cloned());
            if inputs.iter().any(|input| input.contains("zzfail")) {
                return ResponseTemplate::new(500).set_body_string("upstream broke");
            }
            let data: Vec<Value> = inputs
                .iter()
                .enumerate()
                .map(|(index, input)| {
                    let embedding = if input.contains("river") || input.contains("zzquery") {
                        [1.0, 0.0]
                    } else {
                        [0.6, 0.8]
                    };
                    json!({ "index": index, "embedding": embedding })
                })
                .collect();
            ResponseTemplate::new(200).set_body_json(json!({
                "data": data,
                "usage": { "prompt_tokens": 7 }
            }))
        })
        .mount(server)
        .await;
    calls
}

fn zdx(home: &TempDir) -> assert_cmd::Command {
    let mut cmd = crate::fixtures::zdx_cmd();
    cmd.env("ZDX_HOME", home.path())
        .env("OPENAI_API_KEY", "test-key");
    cmd
}

fn json_of(cmd: &mut assert_cmd::Command) -> Value {
    let output = cmd.assert().success();
    serde_json::from_slice(&output.get_output().stdout).unwrap()
}

fn search(home: &TempDir, args: &[&str]) -> Value {
    json_of(zdx(home).args(["memory", "search", "--json"]).args(args))
}

fn sources_of(results: &Value) -> Vec<String> {
    results["results"]
        .as_array()
        .unwrap()
        .iter()
        .map(|hit| hit["source"].as_str().unwrap().to_string())
        .collect()
}

#[tokio::test]
async fn test_default_search_is_local_note_keyword_and_threads_are_explicit() {
    let home = TempDir::new().unwrap();
    let server = MockServer::start().await;
    let calls = mount_mock(&server).await;
    write_config(&home, &server.uri());
    write_note(&home, "Heron.md", "# Heron\n\nheron nesting record\n");
    write_thread(
        &home,
        "heron-thread",
        "we talked about the heron nesting record",
    );
    json_of(zdx(&home).args(["memory", "index", "--json"]));

    let default = search(&home, &["heron nesting"]);
    assert_eq!(sources_of(&default), ["note"]);
    assert!(default["warnings"].as_array().unwrap().is_empty());

    let threads = search(&home, &["heron nesting", "--source", "thread"]);
    assert_eq!(sources_of(&threads), ["thread"]);
    assert_eq!(threads["results"][0]["thread_id"], "heron-thread");

    // Keyword search and a lexical index run never call the provider.
    assert_eq!(calls.count.load(Ordering::SeqCst), 0);
}

#[tokio::test]
async fn test_vector_thread_search_is_rejected_before_any_provider_call() {
    let home = TempDir::new().unwrap();
    let server = MockServer::start().await;
    let calls = mount_mock(&server).await;
    write_config(&home, &server.uri());
    write_note(&home, "Heron.md", "# Heron\n\nheron river note\n");
    write_thread(&home, "heron-thread", "heron chat");
    json_of(zdx(&home).args(["memory", "index", "--embed", "--json"]));
    let after_embed = calls.count.load(Ordering::SeqCst);

    zdx(&home)
        .args([
            "memory",
            "search",
            "heron",
            "--source",
            "thread",
            "--strategy",
            "vector",
        ])
        .assert()
        .failure()
        .stderr(predicate::str::contains("vector search covers notes only"));
    assert_eq!(calls.count.load(Ordering::SeqCst), after_embed);
}

#[tokio::test]
async fn test_embed_uploads_notes_only() {
    let home = TempDir::new().unwrap();
    let server = MockServer::start().await;
    let calls = mount_mock(&server).await;
    write_config(&home, &server.uri());
    write_note(&home, "Heron.md", "# Heron\n\nheron river note\n");
    write_thread(&home, "a-thread", &format!("{THREAD_MARKER} heron chat"));

    let run = json_of(zdx(&home).args(["memory", "index", "--embed", "--json"]));
    assert_eq!(run["embeddings"]["state"], "ready");
    assert!(run["warnings"].as_array().unwrap().is_empty());
    let inputs = calls.inputs.lock().unwrap().clone();
    assert!(!inputs.is_empty());
    assert!(inputs.iter().all(|input| !input.contains(THREAD_MARKER)));

    let status = json_of(zdx(&home).args(["memory", "status", "--json"]));
    assert_eq!(status["embeddings"]["state"], "ready");
    let thread = status["sources"]
        .as_array()
        .unwrap()
        .iter()
        .find(|source| source["source"] == "thread")
        .unwrap();
    assert!(thread.get("embedded_chunks").is_none());
    assert!(thread["chunks"].as_u64().unwrap() > 0);

    let vector = search(&home, &["zzquery heron", "--strategy", "vector"]);
    assert_eq!(sources_of(&vector), ["note"]);
}

#[test]
fn test_removed_sources_setting_is_rejected_by_config_validation() {
    let home = TempDir::new().unwrap();
    write_note(&home, "Heron.md", "# Heron\n\nheron river note\n");
    fs::write(
        home.path().join("config.toml"),
        r#"[memory.embeddings]
provider = "openai"
model = "test-embed"
base_url = "http://127.0.0.1:9/v1"
sources = ["thread"]
usd_per_million_tokens = 0.02
max_run_tokens = 1000000
"#,
    )
    .unwrap();
    zdx(&home)
        .args(["memory", "index", "--embed", "--json"])
        .assert()
        .failure()
        .stderr(predicate::str::contains("unknown field `sources`"));
    assert!(!home.path().join("cache").join("memory.sqlite").exists());
}

#[tokio::test]
async fn test_vector_has_no_note_age_penalty_and_keyword_keeps_recency() {
    let home = TempDir::new().unwrap();
    let server = MockServer::start().await;
    mount_mock(&server).await;
    write_config(&home, &server.uri());
    let old = write_note(&home, "Old.md", "# Kingfisher\n\nkingfisher river\n");
    write_note(&home, "New.md", "# Kingfisher\n\nkingfisher grove\n");
    set_age(&old, Duration::from_hours(3 * 365 * 24));
    json_of(zdx(&home).args(["memory", "index", "--embed", "--json"]));

    // The old note is the semantic match (cosine 1.0 against 0.6). With the
    // keyword age decay applied it would rank below the recent note.
    let vector = search(&home, &["zzquery kingfisher", "--strategy", "vector"]);
    let paths: Vec<&str> = vector["results"]
        .as_array()
        .unwrap()
        .iter()
        .map(|hit| hit["path"].as_str().unwrap())
        .collect();
    assert!(paths[0].ends_with("Notes/Old.md"), "{paths:?}");

    // Keyword ranking is unchanged: equal matches prefer the recent note.
    let keyword = search(&home, &["kingfisher"]);
    assert!(
        keyword["results"][0]["path"]
            .as_str()
            .unwrap()
            .ends_with("Notes/New.md")
    );
}

#[tokio::test]
async fn test_vector_provider_failure_gives_guidance_and_no_fallback_results() {
    let home = TempDir::new().unwrap();
    let server = MockServer::start().await;
    mount_mock(&server).await;
    write_config(&home, &server.uri());
    write_note(&home, "Heron.md", "# Heron\n\nheron river note\n");
    json_of(zdx(&home).args(["memory", "index", "--embed", "--json"]));

    let output = zdx(&home)
        .args([
            "memory",
            "search",
            "zzfail heron",
            "--strategy",
            "vector",
            "--json",
        ])
        .assert()
        .failure()
        .stderr(predicate::str::contains("could not embed the query"))
        .stderr(predicate::str::contains(
            "keyword search (the default) stays available",
        ));
    assert!(output.get_output().stdout.is_empty());
}

#[test]
fn test_vector_without_embeddings_config_points_to_keyword() {
    let home = TempDir::new().unwrap();
    write_note(&home, "Heron.md", "# Heron\n\nheron note\n");
    json_of(zdx(&home).args(["memory", "index", "--json"]));
    zdx(&home)
        .args(["memory", "search", "heron", "--strategy", "vector"])
        .assert()
        .failure()
        .stderr(predicate::str::contains("[memory.embeddings]"))
        .stderr(predicate::str::contains("keyword search"));
}
