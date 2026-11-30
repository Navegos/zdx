//! Integration tests for `zdx threads export`.

use std::fs;
use std::time::Duration;

use predicates::prelude::*;
use serde_json::json;
use tempfile::TempDir;

fn create_thread(temp_dir: &TempDir, thread_id: &str) {
    let threads_dir = temp_dir.path().join("threads");
    fs::create_dir_all(&threads_dir).unwrap();

    let events = [
        json!({
            "type": "meta",
            "schema_version": 1,
            "ts": "2026-05-10T00:00:00Z"
        }),
        json!({
            "type": "message",
            "role": "user",
            "text": "hello\nthere",
            "ts": "2026-05-10T00:00:01Z"
        }),
        json!({
            "type": "tool_use",
            "id": "tool-1",
            "name": "read",
            "input": { "file_path": "notes.md" },
            "ts": "2026-05-10T00:00:02Z"
        }),
        json!({
            "type": "message",
            "role": "assistant",
            "text": "answer\twith   spaces",
            "ts": "2026-05-10T00:00:03Z"
        }),
    ];

    let content = events
        .iter()
        .map(|event| serde_json::to_string(event).unwrap())
        .collect::<Vec<_>>()
        .join("\n")
        + "\n";
    fs::write(threads_dir.join(format!("{thread_id}.jsonl")), content).unwrap();
}

fn export(temp_dir: &TempDir, extra: &[&str], summary: &str) {
    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", temp_dir.path())
        .args(["threads", "export"])
        .args(extra)
        .assert()
        .success()
        .stdout(predicate::str::contains(summary));
}

/// One export lifecycle: a dry run writes nothing, the first export writes
/// the Markdown transcript, an unchanged thread is skipped, `--force`
/// regenerates it, and an export without a thread is removed.
#[test]
fn test_threads_export_lifecycle() {
    let temp_dir = TempDir::new().unwrap();
    create_thread(&temp_dir, "thread-export");
    let exports_dir = temp_dir.path().join("exports").join("threads");
    let transcript_path = exports_dir.join("thread-export.md");

    export(
        &temp_dir,
        &["--dry-run"],
        "exported=1, skipped=0, removed=0, failed=0",
    );
    assert!(!transcript_path.exists());

    export(&temp_dir, &[], "exported=1, skipped=0, removed=0, failed=0");
    assert_eq!(
        fs::read_to_string(&transcript_path).unwrap(),
        "# Thread thread-export\n\nUser: hello there\nAssistant: answer with spaces\n"
    );

    export(&temp_dir, &[], "exported=0, skipped=1, removed=0, failed=0");

    std::thread::sleep(Duration::from_millis(20));
    export(
        &temp_dir,
        &["--force"],
        "exported=1, skipped=0, removed=0, failed=0",
    );

    let stale_path = exports_dir.join("stale-thread.md");
    fs::write(&stale_path, "# stale").unwrap();
    export(&temp_dir, &[], "exported=0, skipped=1, removed=1, failed=0");
    assert!(!stale_path.exists());
}

/// `memory index` exports threads and builds the native index; a second run
/// reads no unchanged thread file; a deleted derived cache is rebuilt without
/// export work; search returns the thread id and the canonical export path.
#[test]
fn test_memory_index_exports_builds_and_reindexes_incrementally() {
    let temp_dir = TempDir::new().unwrap();
    create_thread(&temp_dir, "thread-incremental");

    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", temp_dir.path())
        .args(["memory", "index"])
        .assert()
        .success()
        .stdout(predicate::str::contains(
            "exported=1, skipped=0, removed=0, failed=0",
        ))
        .stdout(predicate::str::contains("Native memory: documents=1"));
    assert!(
        temp_dir
            .path()
            .join("exports")
            .join("threads")
            .join("thread-incremental.md")
            .exists()
    );
    assert!(temp_dir.path().join("cache").join("memory.sqlite").exists());

    let second = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", temp_dir.path())
        .args(["memory", "index", "--json"])
        .assert()
        .success();
    let second: serde_json::Value = serde_json::from_slice(&second.get_output().stdout).unwrap();
    assert_eq!(second["thread_cache"]["files_enumerated"], 1);
    assert_eq!(second["thread_cache"]["metas_read"], 0);
    assert_eq!(second["thread_exports"]["exported"], 0);
    assert_eq!(second["thread_exports"]["skipped"], 1);

    // Deleting the derived cache rebuilds it without inventing export work:
    // the transcript on disk is still current, so it is skipped, and search
    // still resolves it afterwards.
    fs::remove_file(temp_dir.path().join("cache").join("threads.sqlite")).unwrap();
    let rebuilt = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", temp_dir.path())
        .args(["memory", "index", "--json"])
        .assert()
        .success();
    let rebuilt: serde_json::Value = serde_json::from_slice(&rebuilt.get_output().stdout).unwrap();
    assert_eq!(rebuilt["thread_cache"]["metas_read"], 1);
    assert_eq!(rebuilt["thread_exports"]["exported"], 0);
    assert_eq!(rebuilt["thread_exports"]["skipped"], 1);

    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", temp_dir.path())
        .args(["memory", "search", "hello", "--source", "thread", "--json"])
        .assert()
        .success()
        .stdout(predicate::str::contains(r#""source": "thread""#))
        .stdout(predicate::str::contains(
            r#""thread_id": "thread-incremental""#,
        ))
        .stdout(predicate::str::contains(
            r#"exports/threads/thread-incremental.md""#,
        ));
}

#[test]
fn test_memory_index_reexports_changed_thread_only() {
    let temp_dir = TempDir::new().unwrap();
    create_thread(&temp_dir, "thread-a");
    create_thread(&temp_dir, "thread-b");

    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", temp_dir.path())
        .args(["memory", "index"])
        .assert()
        .success();

    std::thread::sleep(Duration::from_millis(20));
    let thread_a = temp_dir.path().join("threads").join("thread-a.jsonl");
    let mut content = fs::read_to_string(&thread_a).unwrap();
    content.push_str(
        &serde_json::to_string(&json!({
            "type": "message",
            "role": "user",
            "text": "a brand new message",
            "ts": "2026-05-10T00:00:04Z"
        }))
        .unwrap(),
    );
    content.push('\n');
    fs::write(&thread_a, content).unwrap();

    let summary = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", temp_dir.path())
        .args(["memory", "index", "--json"])
        .assert()
        .success();
    let summary: serde_json::Value = serde_json::from_slice(&summary.get_output().stdout).unwrap();
    assert_eq!(summary["thread_cache"]["files_enumerated"], 2);
    assert_eq!(summary["thread_cache"]["metas_read"], 1);
    assert_eq!(summary["thread_exports"]["exported"], 1);
    assert_eq!(summary["thread_exports"]["skipped"], 1);
}
