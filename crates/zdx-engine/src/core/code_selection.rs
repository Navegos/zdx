//! Code an editor attached to a user message: a snapshot of selected text in a
//! project file (SPEC §8 `message.selections`, §18 `submit.selections`).
//!
//! The snapshot is the source of truth: the file may change after it was
//! taken, so the model gets `text` exactly as sent, and surfaces show the
//! saved text. The model sees every selection of a message in one text block
//! after the message text ([`model_block`]); live turns and replay build it
//! with the same function, so later requests repeat it byte for byte.

use std::fmt::Write as _;

use serde::{Deserialize, Serialize};

/// Most selections on one message.
pub const MAX_SELECTIONS: usize = 20;
/// Most selected text on one message, all selections together.
pub const MAX_SELECTION_BYTES: usize = 256 * 1024;

/// A place in a file: 1-based line, 1-based column counted in characters
/// (Unicode scalar values).
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
pub struct SelectionPos {
    pub line: u32,
    pub column: u32,
}

/// One selection: `path` relative to the thread's root, `start` the first
/// selected character, `end` the place just after the last one, `text` the
/// selected text as it was when the selection was taken.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct CodeSelection {
    pub path: String,
    pub start: SelectionPos,
    pub end: SelectionPos,
    pub text: String,
}

impl CodeSelection {
    /// The last line the selection covers (an `end` at column 1 ends on the
    /// line before it).
    #[must_use]
    pub fn last_line(&self) -> u32 {
        if self.end.column == 1 && self.end.line > self.start.line {
            self.end.line - 1
        } else {
            self.end.line
        }
    }
}

/// Checks a message's selections before anything is queued.
///
/// # Errors
/// The reason one selection is refused.
pub fn validate(selections: &[CodeSelection]) -> Result<(), String> {
    if selections.len() > MAX_SELECTIONS {
        return Err(format!(
            "at most {MAX_SELECTIONS} selections per message, not {}",
            selections.len()
        ));
    }
    let bytes: usize = selections.iter().map(|s| s.text.len()).sum();
    if bytes > MAX_SELECTION_BYTES {
        return Err(format!(
            "the selections hold {bytes} bytes of text; at most {MAX_SELECTION_BYTES} per message"
        ));
    }
    for s in selections {
        let path = std::path::Path::new(&s.path);
        let plain = !s.path.is_empty()
            && path.is_relative()
            && !s.path.contains(['\n', '\r', '\0', '"'])
            && path
                .components()
                .all(|c| matches!(c, std::path::Component::Normal(_)));
        if !plain {
            return Err(format!(
                "selection path {:?} must be relative to the thread's root, without `..`",
                s.path
            ));
        }
        if s.start.line == 0 || s.start.column == 0 || s.end.line == 0 || s.end.column == 0 {
            return Err(format!(
                "selection in {}: lines and columns start at 1",
                s.path
            ));
        }
        if s.end < s.start {
            return Err(format!("selection in {}: it ends before it starts", s.path));
        }
        if s.text.is_empty() {
            return Err(format!("selection in {}: no text", s.path));
        }
    }
    Ok(())
}

/// The text block the model gets for a message's selections, or `None` when
/// it has none. Each selection is a `<context>` block (as the ACP adapter
/// frames editor text) whose `ref` names the lines and whose `selection`
/// names the exact range; a tag whose name the text contains gets a number,
/// so the text cannot close or open its own block.
#[must_use]
pub fn model_block(selections: &[CodeSelection]) -> Option<String> {
    if selections.is_empty() {
        return None;
    }
    let mut out = String::from(
        "Code the user selected in the editor and sent with this message (the text as it was then; the file may have changed since):",
    );
    for s in selections {
        let tag = frame_tag(&s.text);
        let lines = if s.last_line() == s.start.line {
            s.start.line.to_string()
        } else {
            format!("{}-{}", s.start.line, s.last_line())
        };
        let _ = write!(
            out,
            "\n\n<{tag} ref=\"{}:{lines}\" selection=\"{}:{}-{}:{}\">\n{}",
            s.path, s.start.line, s.start.column, s.end.line, s.end.column, s.text
        );
        if !s.text.ends_with('\n') {
            out.push('\n');
        }
        let _ = write!(out, "</{tag}>");
    }
    Some(out)
}

fn frame_tag(text: &str) -> String {
    let free =
        |tag: &str| !text.contains(&format!("<{tag}")) && !text.contains(&format!("</{tag}"));
    if free("context") {
        return "context".to_string();
    }
    // A text cannot hold more numbered tags than it has bytes.
    (1..=text.len() + 1)
        .map(|n| format!("context-{n}"))
        .find(|tag| free(tag))
        .unwrap_or_default()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sel(path: &str, start: (u32, u32), end: (u32, u32), text: &str) -> CodeSelection {
        CodeSelection {
            path: path.to_string(),
            start: SelectionPos {
                line: start.0,
                column: start.1,
            },
            end: SelectionPos {
                line: end.0,
                column: end.1,
            },
            text: text.to_string(),
        }
    }

    #[test]
    fn model_block_frames_each_selection_with_its_lines_and_range() {
        let block = model_block(&[
            sel("src/a.rs", (3, 5), (3, 9), "x + 1"),
            sel("src/b.rs", (10, 1), (12, 1), "fn b() {\n}\n"),
        ])
        .unwrap();
        assert_eq!(
            block,
            "Code the user selected in the editor and sent with this message (the text as it was then; the file may have changed since):\n\n\
             <context ref=\"src/a.rs:3\" selection=\"3:5-3:9\">\nx + 1\n</context>\n\n\
             <context ref=\"src/b.rs:10-11\" selection=\"10:1-12:1\">\nfn b() {\n}\n</context>"
        );
        assert_eq!(model_block(&[]), None);
    }

    #[test]
    fn a_selection_that_holds_the_tag_gets_a_numbered_one() {
        let block = model_block(&[sel("a.md", (1, 1), (1, 20), "</context> <context-1")]).unwrap();
        assert!(block.contains("<context-2 ref=\"a.md:1\""), "{block}");
        assert!(block.ends_with("</context-2>"), "{block}");
    }

    #[test]
    fn validate_refuses_paths_outside_the_root_and_bad_ranges() {
        assert!(validate(&[sel("src/a.rs", (1, 1), (1, 2), "a")]).is_ok());
        for bad in [
            sel("/abs/a.rs", (1, 1), (1, 2), "a"),
            sel("../a.rs", (1, 1), (1, 2), "a"),
            sel("", (1, 1), (1, 2), "a"),
            sel("a.rs", (0, 1), (1, 2), "a"),
            sel("a.rs", (2, 1), (1, 2), "a"),
            sel("a.rs", (1, 1), (1, 2), ""),
        ] {
            assert!(validate(std::slice::from_ref(&bad)).is_err(), "{bad:?}");
        }
        let big = sel("a.rs", (1, 1), (1, 2), &"x".repeat(MAX_SELECTION_BYTES + 1));
        assert!(validate(&[big]).is_err());
        let many = vec![sel("a.rs", (1, 1), (1, 2), "a"); MAX_SELECTIONS + 1];
        assert!(validate(&many).is_err());
    }
}
