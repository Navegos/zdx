//! Index coverage safeguards for `zdx memory index`: files the index cannot
//! read or see keep their last indexed content; only confirmed deletions
//! remove documents; coverage and failures are reported per source.

use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};

use predicates::prelude::*;
use tempfile::TempDir;
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, Request, ResponseTemplate};

fn notes_dir(home: &TempDir) -> PathBuf {
    home.path().join("memory").join("Notes")
}

fn write_note(home: &TempDir, relative: &str, body: &str) -> PathBuf {
    let path = notes_dir(home).join(relative);
    fs::create_dir_all(path.parent().unwrap()).unwrap();
    fs::write(&path, body).unwrap();
    path
}

fn set_mode(path: &Path, mode: u32) {
    fs::set_permissions(path, fs::Permissions::from_mode(mode)).unwrap();
}

/// Makes `path` unreadable. Returns false when the process can still read it
/// (for example when tests run as root), so the caller can skip.
fn make_unreadable(path: &Path) -> bool {
    set_mode(path, 0o000);
    if path.is_dir() {
        fs::read_dir(path).is_err()
    } else {
        fs::read(path).is_err()
    }
}

fn index_json(home: &TempDir, extra: &[&str]) -> serde_json::Value {
    let mut args = vec!["memory", "index", "--json"];
    args.extend_from_slice(extra);
    let output = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", home.path())
        .args(&args)
        .assert()
        .success();
    serde_json::from_slice(&output.get_output().stdout).unwrap()
}

fn status_json(home: &TempDir) -> serde_json::Value {
    let output = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", home.path())
        .args(["memory", "status", "--json"])
        .assert()
        .success();
    serde_json::from_slice(&output.get_output().stdout).unwrap()
}

fn search_json(home: &TempDir, query: &str) -> serde_json::Value {
    let output = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", home.path())
        .args(["memory", "search", query, "--source", "note", "--json"])
        .assert()
        .success();
    serde_json::from_slice(&output.get_output().stdout).unwrap()
}

fn hit_paths(search: &serde_json::Value) -> Vec<String> {
    search["results"]
        .as_array()
        .unwrap()
        .iter()
        .map(|hit| hit["path"].as_str().unwrap().to_string())
        .collect()
}

fn source<'a>(value: &'a serde_json::Value, name: &str) -> &'a serde_json::Value {
    value["sources"]
        .as_array()
        .unwrap()
        .iter()
        .find(|source| source["source"] == name)
        .unwrap_or_else(|| panic!("no {name} source in {value}"))
}

#[test]
fn test_changed_unreadable_note_keeps_last_indexed_copy() {
    let home = TempDir::new().unwrap();
    let alpha = write_note(&home, "Alpha.md", "# Alpha\n\nzebrafinch migration notes\n");
    write_note(&home, "Beta.md", "# Beta\n\nunrelated content\n");
    index_json(&home, &[]);

    fs::write(
        &alpha,
        "# Alpha\n\nrewritten and longer text that cannot be read\n",
    )
    .unwrap();
    if !make_unreadable(&alpha) {
        return;
    }
    let run = index_json(&home, &[]);
    let notes = source(&run, "note");
    assert_eq!(notes["stale"], 1);
    assert_eq!(notes["deleted"], 0);
    assert_eq!(notes["read_errors"]["PermissionDenied"], 1);
    assert!(
        run["warnings"]
            .as_array()
            .unwrap()
            .iter()
            .any(|w| w.as_str().unwrap().contains("could not be read"))
    );

    // The last indexed copy is still searchable, with a coverage warning.
    let search = search_json(&home, "zebrafinch");
    assert!(hit_paths(&search)[0].ends_with("Notes/Alpha.md"));
    assert!(search["warnings"].as_array().unwrap().iter().any(|w| {
        w.as_str()
            .unwrap()
            .contains("could not be read or verified")
    }));

    let status = status_json(&home);
    assert_eq!(status["readiness"], "partial");
    let note_status = source(&status, "note");
    assert_eq!(note_status["state"], "partial");
    assert_eq!(note_status["stale"], 1);
    assert_eq!(note_status["documents"], 2);

    // Readable again: the new content replaces the stale copy and the issue clears.
    set_mode(&alpha, 0o644);
    let run = index_json(&home, &[]);
    assert_eq!(source(&run, "note")["updated"], 1);
    assert_eq!(source(&run, "note")["stale"], 0);
    assert!(hit_paths(&search_json(&home, "zebrafinch")).is_empty());
    assert_eq!(source(&status_json(&home), "note")["state"], "ready");
}

#[test]
fn test_unchanged_unreadable_note_is_not_read_and_force_preserves_it() {
    let home = TempDir::new().unwrap();
    let alpha = write_note(&home, "Alpha.md", "# Alpha\n\nkestrel field guide\n");
    index_json(&home, &[]);

    // Same token (an evicted iCloud file keeps its size and time): no read.
    if !make_unreadable(&alpha) {
        return;
    }
    let run = index_json(&home, &[]);
    let notes = source(&run, "note");
    assert_eq!(notes["unchanged"], 1);
    assert_eq!(notes["read_errors"], serde_json::json!({}));
    assert!(run["warnings"].as_array().unwrap().is_empty());

    // A forced re-read fails but keeps the current copy as preserved.
    let forced = index_json(&home, &["--force"]);
    assert_eq!(source(&forced, "note")["preserved"], 1);
    assert_eq!(source(&forced, "note")["deleted"], 0);
    assert!(hit_paths(&search_json(&home, "kestrel"))[0].ends_with("Notes/Alpha.md"));
    set_mode(&alpha, 0o644);
}

#[test]
fn test_new_unreadable_note_is_pending_and_deleted_note_is_removed() {
    let home = TempDir::new().unwrap();
    write_note(&home, "Keep.md", "# Keep\n\nosprey keep note\n");
    let gone = write_note(&home, "Gone.md", "# Gone\n\nheron gone note\n");
    index_json(&home, &[]);

    let fresh = write_note(&home, "Fresh.md", "# Fresh\n\nplover fresh note\n");
    if !make_unreadable(&fresh) {
        return;
    }
    fs::remove_file(&gone).unwrap();
    let run = index_json(&home, &[]);
    let notes = source(&run, "note");
    assert_eq!(notes["pending"], 1);
    assert_eq!(notes["deleted"], 1);
    assert!(hit_paths(&search_json(&home, "heron")).is_empty());
    assert!(hit_paths(&search_json(&home, "plover")).is_empty());
    assert_eq!(source(&status_json(&home), "note")["pending"], 1);
    set_mode(&fresh, 0o644);
}

#[test]
fn test_missing_notes_root_keeps_every_note() {
    let home = TempDir::new().unwrap();
    write_note(&home, "One.md", "# One\n\nalbatross one\n");
    write_note(&home, "Sub/Two.md", "# Two\n\nalbatross two\n");
    index_json(&home, &[]);

    let moved = home.path().join("memory").join("Notes-moved");
    fs::rename(notes_dir(&home), &moved).unwrap();
    let run = index_json(&home, &[]);
    let notes = source(&run, "note");
    assert_eq!(notes["root_present"], false);
    assert_eq!(notes["deleted"], 0);
    assert_eq!(notes["unverified"], 2);
    assert!(
        run["warnings"]
            .as_array()
            .unwrap()
            .iter()
            .any(|w| w.as_str().unwrap().contains("note root is missing"))
    );
    assert_eq!(hit_paths(&search_json(&home, "albatross")).len(), 2);
    assert_eq!(source(&status_json(&home), "note")["state"], "partial");

    fs::rename(&moved, notes_dir(&home)).unwrap();
    let run = index_json(&home, &[]);
    assert_eq!(source(&run, "note")["unverified"], 0);
    assert_eq!(source(&run, "note")["unchanged"], 2);
    assert_eq!(source(&status_json(&home), "note")["state"], "ready");
}

#[test]
fn test_unlistable_directory_keeps_notes_under_it() {
    let home = TempDir::new().unwrap();
    write_note(&home, "Locked/Inner.md", "# Inner\n\ncormorant inner\n");
    let outside = write_note(&home, "Outside.md", "# Outside\n\ncormorant outside\n");
    index_json(&home, &[]);

    let locked = notes_dir(&home).join("Locked");
    if !make_unreadable(&locked) {
        return;
    }
    fs::remove_file(&outside).unwrap();
    let run = index_json(&home, &[]);
    set_mode(&locked, 0o755);
    let notes = source(&run, "note");
    assert_eq!(notes["traversal_complete"], false);
    assert_eq!(notes["unverified"], 1);
    // A deletion outside the unlisted directory is still confirmed.
    assert_eq!(notes["deleted"], 1);
    let hits = hit_paths(&search_json(&home, "cormorant"));
    assert_eq!(hits.len(), 1);
    assert!(hits[0].ends_with("Notes/Locked/Inner.md"));
}

#[test]
fn test_rebuild_keeps_unreadable_note_and_rewrites_search_rows() {
    let home = TempDir::new().unwrap();
    let alpha = write_note(&home, "Alpha.md", "# Alpha\n\npetrel rebuild text\n");
    write_note(&home, "Beta.md", "# Beta\n\npetrel readable text\n");
    index_json(&home, &[]);

    if !make_unreadable(&alpha) {
        return;
    }
    let run = index_json(&home, &["--rebuild"]);
    set_mode(&alpha, 0o644);
    let notes = source(&run, "note");
    assert_eq!(notes["preserved"], 1);
    assert_eq!(notes["updated"], 1);
    assert_eq!(notes["deleted"], 0);
    assert_eq!(hit_paths(&search_json(&home, "petrel")).len(), 2);
}

#[test]
fn test_dry_run_reports_coverage_without_creating_the_index() {
    let home = TempDir::new().unwrap();
    write_note(&home, "Alpha.md", "# Alpha\n\ndry run note\n");
    let run = index_json(&home, &["--dry-run"]);
    assert_eq!(source(&run, "note")["added"], 1);
    assert!(!home.path().join("cache").join("memory.sqlite").exists());
}

#[test]
fn test_retired_calendar_folder_and_config_value_are_ignored() {
    let home = TempDir::new().unwrap();
    write_note(&home, "Alpha.md", "# Alpha\n\nbittern note\n");
    let calendar = home.path().join("memory").join("Calendar");
    fs::create_dir_all(&calendar).unwrap();
    fs::write(
        calendar.join("20260801.md"),
        "# 20260801\n\nbittern daily log\n",
    )
    .unwrap();
    fs::write(
        home.path().join("config.toml"),
        r#"[memory.embeddings]
provider = "openai"
model = "test-embed"
sources = ["thread", "note", "calendar"]
usd_per_million_tokens = 0.02
max_run_tokens = 1000000
"#,
    )
    .unwrap();

    let run = index_json(&home, &[]);
    let names: Vec<&str> = run["sources"]
        .as_array()
        .unwrap()
        .iter()
        .map(|source| source["source"].as_str().unwrap())
        .collect();
    assert_eq!(names, ["thread", "note"]);
    assert!(
        run["warnings"]
            .as_array()
            .unwrap()
            .iter()
            .any(|w| w.as_str().unwrap().contains("retired sources (calendar)"))
    );
    let hits = hit_paths(&search_json(&home, "bittern"));
    assert_eq!(hits.len(), 1);
    assert!(hits[0].ends_with("Notes/Alpha.md"));

    let status = status_json(&home);
    assert_ne!(status["embeddings"]["state"], "error");
    assert!(
        status["embeddings"]["detail"]
            .as_str()
            .unwrap()
            .contains("retired sources (calendar)")
    );

    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", home.path())
        .args(["memory", "search", "bittern", "--source", "calendar"])
        .assert()
        .failure();
}

/// Mock embeddings: one axis vector per input. Counts calls.
async fn mount_embeddings(server: &MockServer) -> Arc<AtomicUsize> {
    let calls = Arc::new(AtomicUsize::new(0));
    let counter = Arc::clone(&calls);
    Mock::given(method("POST"))
        .and(path("/embeddings"))
        .respond_with(move |request: &Request| {
            counter.fetch_add(1, Ordering::SeqCst);
            let body: serde_json::Value = serde_json::from_slice(&request.body).unwrap();
            let data: Vec<serde_json::Value> = body["input"]
                .as_array()
                .unwrap()
                .iter()
                .enumerate()
                .map(|(index, _)| serde_json::json!({ "index": index, "embedding": [1.0, 0.0] }))
                .collect();
            ResponseTemplate::new(200).set_body_json(serde_json::json!({
                "data": data,
                "usage": { "prompt_tokens": 10 }
            }))
        })
        .mount(server)
        .await;
    calls
}

fn write_embeddings_config(home: &TempDir, base_url: &str) {
    fs::write(
        home.path().join("config.toml"),
        format!(
            r#"[memory.embeddings]
provider = "openai"
model = "test-embed"
base_url = "{base_url}"
sources = ["note"]
usd_per_million_tokens = 0.02
max_run_tokens = 1000000
"#
        ),
    )
    .unwrap();
}

fn embed_index(home: &TempDir) -> serde_json::Value {
    let output = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", home.path())
        .env("OPENAI_API_KEY", "test-key")
        .args(["memory", "index", "--embed", "--json"])
        .assert()
        .success();
    serde_json::from_slice(&output.get_output().stdout).unwrap()
}

#[tokio::test]
async fn test_lexical_change_clears_complete_coverage_and_rename_reuses_vectors() {
    let home = TempDir::new().unwrap();
    let server = MockServer::start().await;
    let calls = mount_embeddings(&server).await;
    write_embeddings_config(&home, &server.uri());
    let alpha = write_note(&home, "Alpha.md", "# Alpha\n\ngannet alpha\n");
    assert_eq!(embed_index(&home)["embeddings"]["state"], "ready");
    let after_first = calls.load(Ordering::SeqCst);

    // A renamed note keeps its content: its vector is reused, no provider call.
    fs::rename(&alpha, notes_dir(&home).join("Renamed.md")).unwrap();
    let renamed = embed_index(&home);
    assert_eq!(source(&renamed, "note")["deleted"], 1);
    assert_eq!(source(&renamed, "note")["added"], 1);
    assert_eq!(renamed["embeddings"]["pending_inputs"], 0);
    assert_eq!(calls.load(Ordering::SeqCst), after_first);

    // A lexical-only run that adds a note leaves vectors incomplete.
    write_note(&home, "New.md", "# New\n\nnew note without a vector\n");
    index_json(&home, &[]);
    let status = status_json(&home);
    assert_eq!(status["embeddings"]["state"], "partial");
    assert!(
        status["embeddings"]["detail"]
            .as_str()
            .unwrap()
            .contains("note 1/2 chunks")
    );
    assert_eq!(source(&status, "note")["embedded_chunks"], 1);
    crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", home.path())
        .env("OPENAI_API_KEY", "test-key")
        .args(["memory", "search", "gannet", "--strategy", "vector"])
        .assert()
        .failure()
        .stderr(predicate::str::contains("complete embedding coverage"));
}

#[tokio::test]
async fn test_exhausted_quota_fails_once_and_still_prints_the_lexical_summary() {
    let home = TempDir::new().unwrap();
    let server = MockServer::start().await;
    let calls = Arc::new(AtomicUsize::new(0));
    let counter = Arc::clone(&calls);
    Mock::given(method("POST"))
        .and(path("/embeddings"))
        .respond_with(move |_: &Request| {
            counter.fetch_add(1, Ordering::SeqCst);
            ResponseTemplate::new(429).set_body_json(serde_json::json!({
                "error": {
                    "message": "You have no credits remaining.",
                    "type": "insufficient_quota",
                    "code": "credit_balance_exhausted"
                }
            }))
        })
        .mount(&server)
        .await;
    write_embeddings_config(&home, &server.uri());
    write_note(&home, "Alpha.md", "# Alpha\n\nskua quota note\n");

    let output = crate::fixtures::zdx_cmd()
        .env("ZDX_HOME", home.path())
        .env("OPENAI_API_KEY", "test-key")
        .args(["memory", "index", "--embed", "--json"])
        .assert()
        .failure()
        .stderr(predicate::str::contains("insufficient_quota"));
    let summary: serde_json::Value = serde_json::from_slice(&output.get_output().stdout).unwrap();
    assert_eq!(calls.load(Ordering::SeqCst), 1);
    assert_eq!(summary["documents_indexed"], 1);
    assert_eq!(source(&summary, "note")["added"], 1);
    assert_eq!(summary["embeddings"]["state"], "error");
    // The lexical pass was committed before the embed step failed.
    assert!(hit_paths(&search_json(&home, "skua"))[0].ends_with("Notes/Alpha.md"));
}

fn note_names(home: &TempDir, count: usize, folder: &str) -> Vec<PathBuf> {
    (0..count)
        .map(|index| {
            write_note(
                home,
                &format!("{folder}/Note {index}.md"),
                &format!("# Note {index}\n\nshearwater record {index}\n"),
            )
        })
        .collect()
}

#[test]
fn test_emptied_notes_root_is_held_until_files_return() {
    let home = TempDir::new().unwrap();
    let files = note_names(&home, 3, "Inbox");
    index_json(&home, &[]);

    // The root exists but is empty, as after an iCloud sign-out.
    let backup = home.path().join("notes-backup");
    fs::rename(notes_dir(&home), &backup).unwrap();
    fs::create_dir_all(notes_dir(&home)).unwrap();

    let run = index_json(&home, &[]);
    let notes = source(&run, "note");
    assert_eq!(notes["root_present"], true);
    assert_eq!(notes["traversal_complete"], true);
    assert_eq!(notes["files_seen"], 0);
    assert_eq!(notes["held"], 3);
    assert_eq!(notes["deleted"], 0);
    assert!(
        notes["held_reason"]
            .as_str()
            .unwrap()
            .contains("3 of 3 indexed note documents")
    );
    assert!(
        run["warnings"]
            .as_array()
            .unwrap()
            .iter()
            .any(|w| { w.as_str().unwrap().contains("--confirm-deletions note") })
    );
    assert_eq!(hit_paths(&search_json(&home, "shearwater")).len(), 3);

    // Repeated scans keep holding; --force and --rebuild never bypass it.
    for extra in [&[][..], &["--force"][..], &["--rebuild"][..]] {
        let again = index_json(&home, extra);
        assert_eq!(source(&again, "note")["held"], 3, "{extra:?}");
        assert_eq!(source(&again, "note")["deleted"], 0, "{extra:?}");
        assert_eq!(hit_paths(&search_json(&home, "shearwater")).len(), 3);
    }
    let status = status_json(&home);
    assert_eq!(status["readiness"], "partial");
    assert_eq!(source(&status, "note")["held"], 3);
    assert_eq!(source(&status, "note")["state"], "partial");
    assert!(
        status["warnings"]
            .as_array()
            .unwrap()
            .iter()
            .any(|w| w.as_str().unwrap().contains("mass-deletion guard kept 3"))
    );

    // The files come back: nothing to re-read, the hold clears.
    fs::remove_dir(notes_dir(&home)).unwrap();
    fs::rename(&backup, notes_dir(&home)).unwrap();
    let restored = index_json(&home, &[]);
    let notes = source(&restored, "note");
    assert_eq!(notes["held"], 0);
    assert_eq!(notes["unchanged"], 3);
    assert!(restored["warnings"].as_array().unwrap().is_empty());
    assert_eq!(source(&status_json(&home), "note")["state"], "ready");
    assert!(files.iter().all(|file| file.exists()));
}

#[test]
fn test_intentional_bulk_removal_needs_confirmation() {
    let home = TempDir::new().unwrap();
    let files = note_names(&home, 6, "Old");
    index_json(&home, &[]);
    for file in &files[..5] {
        fs::remove_file(file).unwrap();
    }

    // Dry run reports the hold and writes nothing.
    let dry = index_json(&home, &["--dry-run"]);
    assert_eq!(source(&dry, "note")["held"], 5);

    let held = index_json(&home, &[]);
    assert_eq!(source(&held, "note")["held"], 5);
    assert_eq!(hit_paths(&search_json(&home, "shearwater")).len(), 6);

    // Confirming the wrong source changes nothing.
    let other = index_json(&home, &["--confirm-deletions", "thread"]);
    assert_eq!(source(&other, "note")["held"], 5);

    let confirmed = index_json(&home, &["--confirm-deletions", "note"]);
    let notes = source(&confirmed, "note");
    assert_eq!(notes["held"], 0);
    assert_eq!(notes["deleted"], 5);
    assert_eq!(confirmed["documents_removed"], 5);
    assert_eq!(hit_paths(&search_json(&home, "shearwater")).len(), 1);

    let next = index_json(&home, &[]);
    assert_eq!(source(&next, "note")["held"], 0);
    assert!(next["warnings"].as_array().unwrap().is_empty());
    assert_eq!(source(&status_json(&home), "note")["state"], "ready");
}

#[test]
fn test_ordinary_deletions_and_folder_moves_are_not_held() {
    let home = TempDir::new().unwrap();
    let files = note_names(&home, 6, "Old");
    index_json(&home, &[]);

    // Four of six: below the five-document floor and not every document.
    for file in &files[..4] {
        fs::remove_file(file).unwrap();
    }
    let run = index_json(&home, &[]);
    assert_eq!(source(&run, "note")["deleted"], 4);
    assert_eq!(source(&run, "note")["held"], 0);

    // Moving a whole folder re-adds the same content: never held.
    note_names(&home, 10, "Batch");
    index_json(&home, &[]);
    fs::rename(
        notes_dir(&home).join("Batch"),
        notes_dir(&home).join("Moved"),
    )
    .unwrap();
    let moved = index_json(&home, &[]);
    let notes = source(&moved, "note");
    assert_eq!(notes["added"], 10);
    assert_eq!(notes["deleted"], 10);
    assert_eq!(notes["held"], 0);
    let hits = hit_paths(&search_json(&home, "shearwater"));
    assert!(hits.iter().all(|hit| !hit.contains("/Batch/")));
}
