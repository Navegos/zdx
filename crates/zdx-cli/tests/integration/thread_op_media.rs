//! Tests for the media operations of `zdx engine thread-op`, which a Go
//! coordinator relays: the same replies the engine service gives.

use std::io::Write as _;
use std::process::Stdio;

use tempfile::TempDir;

fn thread_op(home: &TempDir, root: &TempDir, line: &str) -> serde_json::Value {
    // Only a temp home and PATH: no provider key of the caller's
    // environment may reach a provider.
    let mut child = std::process::Command::new(env!("CARGO_BIN_EXE_zdx"))
        .env_clear()
        .env("PATH", std::env::var_os("PATH").unwrap_or_default())
        .env("ZDX_HOME", home.path())
        .env("HOME", home.path())
        .args([
            "--root",
            root.path().to_str().unwrap(),
            "engine",
            "thread-op",
            "--protocol",
            "2",
        ])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();
    writeln!(child.stdin.take().unwrap(), "{line}").unwrap();
    let out = child.wait_with_output().unwrap();
    assert!(out.status.success(), "{out:?}");
    serde_json::from_slice(&out.stdout).unwrap()
}

/// A missing image is `not_found`, a file that is no image is saved only,
/// a missing reply photo is `not_found`, and audio with no transcription
/// configured has no transcript (no provider is called).
#[test]
fn test_thread_op_answers_the_media_operations() {
    let home = TempDir::new().unwrap();
    let root = TempDir::new().unwrap();
    let missing = root.path().join("missing.png");
    let missing = missing.to_str().unwrap();
    let reply = thread_op(
        &home,
        &root,
        &serde_json::json!({"op": "prepare_image", "path": missing}).to_string(),
    );
    assert_eq!(
        (reply["reply"].as_str(), reply["code"].as_str()),
        (Some("error"), Some("not_found")),
        "{reply}"
    );

    let text = root.path().join("note.png");
    std::fs::write(&text, "not an image").unwrap();
    let reply = thread_op(
        &home,
        &root,
        &serde_json::json!({"op": "prepare_image", "path": text}).to_string(),
    );
    assert_eq!(reply["reply"], "prepared_image", "{reply}");
    assert_eq!(reply["delivery"]["type"], "saved_only", "{reply}");

    let reply = thread_op(
        &home,
        &root,
        &serde_json::json!({"op": "prepare_photo", "path": missing}).to_string(),
    );
    assert_eq!(
        (reply["reply"].as_str(), reply["code"].as_str()),
        (Some("error"), Some("not_found")),
        "{reply}"
    );

    let audio = root.path().join("voice.ogg");
    std::fs::write(&audio, "OggS synthetic").unwrap();
    let reply = thread_op(
        &home,
        &root,
        &serde_json::json!({"op": "transcribe_audio", "path": audio, "file_name": "voice.ogg",
            "mime_type": "audio/ogg", "root": root.path()})
        .to_string(),
    );
    assert_eq!(reply["reply"], "transcript", "{reply}");
    assert!(reply["transcript"].is_null(), "{reply}");
}
