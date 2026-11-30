//! Steering: messages added to a running turn at a safe point.
//!
//! The agent loop takes pending steers only after a whole tool round and
//! before the next model request (SPEC §Steering). A steer never stops a
//! running tool and never changes a request already in flight.
//!
//! A run takes its steers from a [`SteerFile`]: an append-only file the run's
//! process reads. The Go coordinator is its only writer, for its chat turns
//! and its workers ([`append_steer_line`] is the same format).
//!
//! The engine closes the file before it reports the turn's end, so an owner
//! that reacts to `TurnFinished` already sees it closed. Lines written after
//! that are unread: the owner decides where they go (normal queue, given
//! back, or dropped).

use std::fs::OpenOptions;
use std::io::{Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};
use std::sync::{Mutex, PoisonError};

use serde::{Deserialize, Serialize};

/// A message the orchestrator sent to a running worker.
pub const SOURCE_ORCHESTRATOR: &str = "orchestrator";

/// One steer waiting for, or taken at, a safe point.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SteerItem {
    /// Id the owner accepted it under. Reported back in
    /// `AgentEvent::UserMessageInjected`.
    pub id: String,
    /// Who sent it (`SOURCE_*`).
    pub source: String,
    /// The text added to the turn.
    pub text: String,
}

/// One line of a steer file. A worker's steers carry `seq` and `text`; a
/// chat turn's also carry the `id` and `source` the coordinator accepted it
/// under, so the child reports a steer under them.
#[derive(Debug, Serialize, Deserialize)]
struct SteerLine {
    seq: u64,
    text: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    source: Option<String>,
}

#[derive(Debug, Default)]
struct FileState {
    offset: u64,
    closed: bool,
}

/// Steers a run reads from the file its owner appends to. Only complete
/// lines are read; the owner never writes after a failed append, so a
/// partial line is never followed by another one.
#[derive(Debug)]
pub struct SteerFile {
    path: PathBuf,
    state: Mutex<FileState>,
}

impl SteerFile {
    #[must_use]
    pub fn new(path: PathBuf) -> Self {
        Self {
            path,
            state: Mutex::new(FileState::default()),
        }
    }

    /// Pending steers, taken at a safe point.
    #[must_use]
    pub fn take(&self) -> Vec<SteerItem> {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        if state.closed {
            return Vec::new();
        }
        let (items, consumed) = match read_complete_lines(&self.path, state.offset) {
            Ok(read) => read,
            Err(err) => {
                tracing::warn!(
                    error = &err as &dyn std::error::Error,
                    "Failed to read steer file"
                );
                return Vec::new();
            }
        };
        state.offset += consumed;
        items
    }

    /// Stops the run from taking more steers. Idempotent.
    pub fn close(&self) {
        self.state
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .closed = true;
    }
}

/// Reads complete lines after `offset`, returning their items and how many
/// bytes they took. A missing file has nothing to read.
fn read_complete_lines(path: &Path, offset: u64) -> std::io::Result<(Vec<SteerItem>, u64)> {
    let mut file = match std::fs::File::open(path) {
        Ok(file) => file,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok((Vec::new(), 0)),
        Err(err) => return Err(err),
    };
    file.seek(SeekFrom::Start(offset))?;
    let mut buf = Vec::new();
    file.read_to_end(&mut buf)?;
    let Some(end) = buf.iter().rposition(|byte| *byte == b'\n') else {
        return Ok((Vec::new(), 0));
    };
    let items = buf[..end]
        .split(|byte| *byte == b'\n')
        .filter_map(|line| serde_json::from_slice::<SteerLine>(line).ok())
        .map(|line| SteerItem {
            id: line.id.unwrap_or_else(|| line.seq.to_string()),
            source: line
                .source
                .unwrap_or_else(|| SOURCE_ORCHESTRATOR.to_string()),
            text: line.text,
        })
        .collect();
    Ok((items, (end + 1) as u64))
}

/// Appends one steer line with a single write. On error the caller must stop
/// appending to this file: the write may have left a partial line.
///
/// # Errors
/// Returns an error when the file cannot be opened or written.
pub fn append_steer_line(path: &Path, seq: u64, text: &str) -> std::io::Result<()> {
    write_steer_line(
        path,
        &SteerLine {
            seq,
            text: text.to_string(),
            id: None,
            source: None,
        },
    )
}

fn write_steer_line(path: &Path, line: &SteerLine) -> std::io::Result<()> {
    let mut line = serde_json::to_vec(line).map_err(std::io::Error::other)?;
    line.push(b'\n');
    let mut file = OpenOptions::new().create(true).append(true).open(path)?;
    file.write_all(&line)?;
    file.flush()
}

/// Closes a run's steer file when dropped, so every exit of the agent loop
/// closes it.
pub(crate) struct CloseOnDrop<'a>(pub(crate) Option<&'a SteerFile>);

impl Drop for CloseOnDrop<'_> {
    fn drop(&mut self) {
        if let Some(source) = self.0 {
            source.close();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A chat turn's line keeps its id and source; a worker line without
    /// them reads as the orchestrator's, under its sequence number.
    #[test]
    fn steer_lines_keep_their_id_and_source() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("steer.jsonl");
        std::fs::write(
            &path,
            "{\"seq\":1,\"text\":\"text input-7\",\"id\":\"input-7\",\"source\":\"user\"}\n",
        )
        .unwrap();
        append_steer_line(&path, 2, "from the orchestrator").unwrap();
        let taken = SteerFile::new(path).take();
        assert_eq!(
            taken[0],
            SteerItem {
                id: "input-7".to_string(),
                source: "user".to_string(),
                text: "text input-7".to_string(),
            }
        );
        assert_eq!(taken[1].id, "2");
        assert_eq!(taken[1].source, SOURCE_ORCHESTRATOR);
    }

    #[test]
    fn the_steer_file_reads_only_complete_lines_once() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("steer.jsonl");
        let file = SteerFile::new(path.clone());
        assert!(file.take().is_empty(), "missing file");

        append_steer_line(&path, 1, "first").unwrap();
        let mut partial = OpenOptions::new().append(true).open(&path).unwrap();
        partial.write_all(br#"{"seq":2,"te"#).unwrap();
        let taken = file.take();
        assert_eq!(taken.len(), 1);
        assert_eq!(taken[0].id, "1");
        assert_eq!(taken[0].text, "first");
        assert_eq!(taken[0].source, SOURCE_ORCHESTRATOR);
        assert!(file.take().is_empty(), "the partial line is never read");

        partial.write_all(b"xt\":\"second\"}\n").unwrap();
        let taken = file.take();
        assert_eq!(
            taken.iter().map(|i| i.id.as_str()).collect::<Vec<_>>(),
            ["2"]
        );
        file.close();
        append_steer_line(&path, 3, "third").unwrap();
        assert!(file.take().is_empty(), "closed");
    }
}
