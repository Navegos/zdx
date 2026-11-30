use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::{SystemTime, UNIX_EPOCH};

fn main() {
    println!("cargo:rerun-if-changed=build.rs");
    println!("cargo:rerun-if-changed=Cargo.toml");
    println!("cargo:rerun-if-changed=src");

    for path in git_head_watch_paths() {
        println!("cargo:rerun-if-changed={}", path.display());
    }

    let epoch_secs = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |duration| duration.as_secs());
    let git_hash = command_output("git", &["rev-parse", "--short=12", "HEAD"])
        .unwrap_or_else(|| "nogit".to_string());
    let dirty = command_status_success("git", &["diff", "--quiet"]).is_some_and(|clean| !clean);
    let dirty_suffix = if dirty { ".dirty" } else { "" };

    println!("cargo:rustc-env=ZDX_BUILD_ID=build.{epoch_secs}.g{git_hash}{dirty_suffix}");
}

/// Files whose change means HEAD moved. Cargo reruns the script on every build
/// when a watched path is missing, so only existing paths are returned. In a
/// linked worktree `.git` is a file: HEAD lives in the worktree's git dir and
/// branch refs in the common dir.
fn git_head_watch_paths() -> Vec<PathBuf> {
    let Some(git_dir) = command_output("git", &["rev-parse", "--absolute-git-dir"]) else {
        return Vec::new();
    };
    let git_dir = PathBuf::from(git_dir);
    let common_dir = command_output(
        "git",
        &["rev-parse", "--path-format=absolute", "--git-common-dir"],
    )
    .map_or_else(|| git_dir.clone(), PathBuf::from);

    let head = git_dir.join("HEAD");
    let mut paths = Vec::new();
    let Ok(head_contents) = std::fs::read_to_string(&head) else {
        return paths;
    };
    paths.push(head);

    if let Some(ref_name) = head_contents.trim().strip_prefix("ref: ") {
        let loose_ref = common_dir.join(ref_name);
        if loose_ref.is_file() {
            paths.push(loose_ref);
        } else {
            // Packed-only ref: a commit writes the loose ref, which changes
            // the mtime of its nearest existing parent directory.
            let packed_refs = common_dir.join("packed-refs");
            if packed_refs.is_file() {
                paths.push(packed_refs);
            }
            paths.extend(
                loose_ref
                    .ancestors()
                    .skip(1)
                    .find(|dir| dir.is_dir())
                    .map(Path::to_path_buf),
            );
        }
    }
    paths
}

fn command_output(command: &str, args: &[&str]) -> Option<String> {
    let output = Command::new(command).args(args).output().ok()?;
    if !output.status.success() {
        return None;
    }
    let value = String::from_utf8(output.stdout).ok()?;
    Some(value.trim().to_string()).filter(|value| !value.is_empty())
}

fn command_status_success(command: &str, args: &[&str]) -> Option<bool> {
    Command::new(command)
        .args(args)
        .status()
        .ok()
        .map(|status| status.success())
}
