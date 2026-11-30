//! Local image pixel work, done by the Go media helper (`zdx-go media`,
//! `apps/shared/media`). Rust moves image bytes, MIME types, and base64 to
//! and from providers; it never decodes, resizes, crops, orients, draws on,
//! or re-encodes pixels itself.
//!
//! Each call starts `zdx-go media`, writes one JSON request on its stdin,
//! and reads one JSON reply. The program is `$ZDX_GO` (an absolute path),
//! else the `zdx-go` next to this executable (the pair a deploy or an engine
//! generation installs together), else `~/.local/bin/zdx-go`; it needs no
//! network, root, or running service. Only image paths start it,
//! so text-only runs never need it. A missing or mismatched helper is a
//! clear [`MediaError::Unavailable`], never a silent pass-through.

use std::io::Write as _;
use std::path::PathBuf;
use std::process::{Command, Stdio};

use base64::Engine as _;
use base64::engine::general_purpose::STANDARD as BASE64;
use serde_json::{Value, json};

/// Maximum pixel length of either edge of an image sent to a provider.
///
/// Anthropic's hard cap is 8000px, but a stricter per-image cap applies to
/// every image in a request once it carries more than 20 image blocks, and
/// 2000px is the value documented as safe on all platforms. Staying there also
/// bounds visual-token cost, since both the standard (1568px long edge) and
/// high-resolution (2576px) tiers downscale anything larger anyway.
pub const MAX_PROVIDER_IMAGE_EDGE: u32 = 2000;

/// Maximum encoded byte size for an image sent to a provider.
///
/// Matches the cap `read.rs` applies to the original file, so re-encoding can
/// never smuggle a payload past a check the caller already made.
pub const MAX_PROVIDER_IMAGE_BYTES: usize = 3_932_160; // 3.75 MiB

/// The request and reply version of `zdx-go media` (its `cli.Protocol`).
const PROTOCOL: u64 = 1;

/// Environment variable naming the `zdx-go` binary (absolute path).
const PROGRAM_ENV: &str = "ZDX_GO";

/// Why the helper gave no result.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MediaError {
    /// The helper is missing, did not run, or answered in another protocol.
    Unavailable(String),
    /// The helper ran and refused the request.
    Failed(Refusal),
}

/// A refusal from the helper: its code and message, and the fields some
/// codes carry.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Refusal {
    pub code: String,
    pub message: String,
    pub what: String,
    pub width: u32,
    pub height: u32,
    pub note: usize,
}

impl std::fmt::Display for MediaError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Unavailable(message) => f.write_str(message),
            Self::Failed(refusal) => f.write_str(&refusal.message),
        }
    }
}

impl std::error::Error for MediaError {}

/// The helper program: `$ZDX_GO`, else the `zdx-go` next to this executable
/// (its pair: `~/.local/bin`, or an engine generation's directory), else
/// `~/.local/bin/zdx-go`.
fn program() -> Result<PathBuf, MediaError> {
    let sibling = || {
        std::env::current_exe()
            .ok()
            .and_then(|exe| Some(exe.parent()?.join("zdx-go")))
            .filter(|path| path.is_file())
    };
    let program = match std::env::var_os(PROGRAM_ENV) {
        Some(path) if !path.is_empty() => PathBuf::from(path),
        _ => sibling().unwrap_or_else(|| {
            std::env::var_os("HOME")
                .map_or_else(|| PathBuf::from("."), PathBuf::from)
                .join(".local/bin/zdx-go")
        }),
    };
    if !program.is_absolute() {
        return Err(MediaError::Unavailable(format!(
            "{PROGRAM_ENV} must be an absolute path to a zdx-go binary (got {})",
            program.display()
        )));
    }
    if !program.is_file() {
        return Err(MediaError::Unavailable(format!(
            "zdx-go not found at {}: local image processing needs it. Build and install it with `just go-install`, or set {PROGRAM_ENV} to a zdx-go binary",
            program.display()
        )));
    }
    Ok(program)
}

/// Runs one request and returns the reply object (without `error`).
fn call(request: Value) -> Result<Value, MediaError> {
    call_at(&program()?, request)
}

fn call_at(program: &std::path::Path, mut request: Value) -> Result<Value, MediaError> {
    request["protocol"] = json!(PROTOCOL);
    let line = serde_json::to_vec(&request)
        .map_err(|err| MediaError::Unavailable(format!("encode the media request: {err}")))?;
    let unavailable = |what: &str, err: &dyn std::fmt::Display| -> MediaError {
        MediaError::Unavailable(format!("{what} {} media: {err}", program.display()))
    };
    let mut child = Command::new(program)
        .arg("media")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|err| unavailable("start", &err))?;
    let stdin = child.stdin.take();
    // Written from a thread: the helper may answer (and fill stdout) before
    // it has read a large request to the end.
    let writer = std::thread::spawn(move || -> std::io::Result<()> {
        if let Some(mut stdin) = stdin {
            stdin.write_all(&line)?;
        }
        Ok(())
    });
    let output = child
        .wait_with_output()
        .map_err(|err| unavailable("run", &err))?;
    let written = writer.join();
    let reply: Option<Value> = serde_json::from_slice(&output.stdout).ok();
    let Some(reply) = reply.filter(|reply| reply["protocol"] == json!(PROTOCOL)) else {
        let stderr = String::from_utf8_lossy(&output.stderr);
        // The first line: an older zdx-go follows its error with its usage.
        let detail = stderr.trim().lines().next().unwrap_or_default();
        let detail = if detail.is_empty() {
            match written {
                Ok(Err(err)) => format!("writing the request failed: {err}"),
                _ => format!("{} without a protocol {PROTOCOL} reply", output.status),
            }
        } else {
            detail.to_string()
        };
        return Err(MediaError::Unavailable(format!(
            "{} media gave no usable answer (is it from another build?): {detail}",
            program.display()
        )));
    };
    if let Some(error) = reply.get("error") {
        let text = |key: &str| error[key].as_str().unwrap_or_default().to_string();
        let number = |key: &str| error[key].as_u64().unwrap_or_default();
        return Err(MediaError::Failed(Refusal {
            code: text("code"),
            message: text("message"),
            what: text("what"),
            width: u32::try_from(number("width")).unwrap_or(u32::MAX),
            height: u32::try_from(number("height")).unwrap_or(u32::MAX),
            note: usize::try_from(number("note")).unwrap_or(usize::MAX),
        }));
    }
    Ok(reply)
}

fn bytes_field(value: &Value, key: &str) -> Result<Vec<u8>, MediaError> {
    value[key]
        .as_str()
        .and_then(|data| BASE64.decode(data).ok())
        .ok_or_else(|| MediaError::Unavailable(format!("the media reply has no valid `{key}`")))
}

fn u32_field(value: &Value, key: &str) -> Result<u32, MediaError> {
    value[key]
        .as_u64()
        .and_then(|n| u32::try_from(n).ok())
        .ok_or_else(|| MediaError::Unavailable(format!("the media reply has no valid `{key}`")))
}

/// An image checked, and re-encoded when needed, to fit an edge and byte
/// limit.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Fitted {
    /// The re-encoded bytes and their MIME type, when the image was over a
    /// limit.
    pub resized: Option<(Vec<u8>, String)>,
    /// Whether the bytes to send (the resized ones, else the original)
    /// fully decode to pixels. Callers that put bytes into a provider
    /// request fail closed on `false`: a header that parses is not enough,
    /// and an undecodable image fails the whole turn.
    pub decodable: bool,
}

/// Re-encodes `data` when either edge exceeds `max_edge` or it is larger than
/// `max_bytes`, preserving aspect ratio, with EXIF orientation applied. Both
/// bounds are hard: JPEG quality drops (90, 75, 60), then the edge halves.
/// An alpha color type tries PNG first.
///
/// # Errors
/// [`MediaError`] when the helper is unavailable.
pub fn fit(data: &[u8], max_edge: u32, max_bytes: usize) -> Result<Fitted, MediaError> {
    let reply = call(json!({
        "op": "fit",
        "data": BASE64.encode(data),
        "max_edge": max_edge,
        "max_bytes": max_bytes,
    }))?;
    let resized = match reply.get("resized") {
        Some(Value::Object(_)) => {
            let resized = &reply["resized"];
            let mime = resized["mime"].as_str().unwrap_or_default().to_string();
            Some((bytes_field(resized, "data")?, mime))
        }
        _ => None,
    };
    Ok(Fitted {
        resized,
        decodable: reply["decodable"].as_bool().unwrap_or(false),
    })
}

/// [`fit`] within [`MAX_PROVIDER_IMAGE_EDGE`] and [`MAX_PROVIDER_IMAGE_BYTES`].
///
/// # Errors
/// [`MediaError`] when the helper is unavailable.
pub fn fit_for_provider(data: &[u8]) -> Result<Fitted, MediaError> {
    fit(data, MAX_PROVIDER_IMAGE_EDGE, MAX_PROVIDER_IMAGE_BYTES)
}

/// Whether `data` fully decodes to pixels.
///
/// # Errors
/// [`MediaError`] when the helper is unavailable.
pub fn decodable(data: &[u8]) -> Result<bool, MediaError> {
    let reply = call(json!({"op": "decodable", "data": BASE64.encode(data)}))?;
    Ok(reply["decodable"].as_bool().unwrap_or(false))
}

/// What an image's header says, read without decoding pixels.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Header {
    /// `png`, `jpeg`, `gif`, or `webp`.
    pub format: String,
    /// The size as stored, before EXIF orientation.
    pub width: u32,
    pub height: u32,
}

/// The header of `data`, `None` when it is not a readable PNG, JPEG, GIF, or
/// WebP.
///
/// # Errors
/// [`MediaError`] when the helper is unavailable.
pub fn probe(data: &[u8]) -> Result<Option<Header>, MediaError> {
    let reply = call(json!({"op": "probe", "data": BASE64.encode(data)}))?;
    let header = &reply["header"];
    if !header.is_object() {
        return Ok(None);
    }
    Ok(Some(Header {
        format: header["format"].as_str().unwrap_or_default().to_string(),
        width: u32_field(header, "width")?,
        height: u32_field(header, "height")?,
    }))
}

/// A photo made ready for a chat's photo upload.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Photo {
    /// The bytes to send: the file's own when nothing changed.
    pub bytes: Vec<u8>,
    pub file_name: String,
    pub mime_type: String,
    /// The bytes differ from the file (cropped, resized, or re-encoded).
    pub changed: bool,
}

/// Reads `path` and prepares it under the helper's named photo `policy`
/// (`telegram`: Telegram's `sendPhoto` limits), typed by its content.
///
/// # Errors
/// [`MediaError::Failed`] with the helper's message when the file cannot be
/// read, decoded where it must change, or brought within the policy's size;
/// [`MediaError::Unavailable`] when the helper is.
pub fn photo_file(path: &std::path::Path, policy: &str) -> Result<Photo, MediaError> {
    let reply = call(json!({"op": "photo", "path": path, "policy": policy}))?;
    let photo = &reply["photo"];
    let changed = photo["changed"].as_bool().unwrap_or(false);
    let bytes = if changed {
        bytes_field(photo, "data")?
    } else {
        std::fs::read(path).map_err(|err| {
            MediaError::Failed(Refusal {
                code: "failed".to_string(),
                message: format!("read photo file {}: {err}", path.display()),
                ..Refusal::default()
            })
        })?
    };
    Ok(Photo {
        bytes,
        file_name: photo["file_name"].as_str().unwrap_or_default().to_string(),
        mime_type: photo["mime_type"].as_str().unwrap_or_default().to_string(),
        changed,
    })
}

/// The canonical copy of an image artifact, as the helper made it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CanonicalCopy {
    pub bytes: Vec<u8>,
    /// `image/jpeg`, or `image/png` when the image uses transparency.
    pub mime: String,
    /// Upright, at most 1568 px on the long edge, within 768 KiB.
    pub width: u32,
    pub height: u32,
    /// `PNG`, `JPEG`, or `WebP`.
    pub source_format: String,
    /// The original's size as stored, before EXIF orientation.
    pub source_width: u32,
    pub source_height: u32,
    /// The EXIF orientation applied (1 means none).
    pub source_orientation: u8,
}

/// Makes the canonical copy of an original image artifact: decoded within
/// `max_pixels` (from the header, before decoding) and `max_decoded_bytes`,
/// shrunk with a box filter, turned upright, and encoded as PNG when some
/// pixel is not opaque and it fits, else JPEG (quality 90 to 70, then
/// halved until it fits).
///
/// # Errors
/// [`MediaError::Failed`] with code `unsupported` (`what`: `GIF`, `SVG`, or
/// `this kind of`), `unreadable`, `too_many_pixels` (`width`, `height`),
/// `too_much_memory`, `exif_unreadable`, or `encode`;
/// [`MediaError::Unavailable`] when the helper is.
pub fn canonical(
    data: &[u8],
    max_pixels: u64,
    max_decoded_bytes: u64,
) -> Result<CanonicalCopy, MediaError> {
    let reply = call(json!({
        "op": "canonical",
        "data": BASE64.encode(data),
        "max_pixels": max_pixels,
        "max_decoded_bytes": max_decoded_bytes,
    }))?;
    let copy = &reply["canonical"];
    Ok(CanonicalCopy {
        bytes: bytes_field(copy, "data")?,
        mime: copy["mime"].as_str().unwrap_or_default().to_string(),
        width: u32_field(copy, "width")?,
        height: u32_field(copy, "height")?,
        source_format: copy["source_format"]
            .as_str()
            .unwrap_or_default()
            .to_string(),
        source_width: u32_field(copy, "source_width")?,
        source_height: u32_field(copy, "source_height")?,
        source_orientation: u8::try_from(u32_field(copy, "source_orientation")?).unwrap_or(1),
    })
}

/// One note's mark, as fractions of the copy's width and height.
#[derive(Debug, Clone, PartialEq)]
pub enum MarkShape {
    Pin((f64, f64)),
    Area(Vec<Vec<(f64, f64)>>),
}

/// An image drawn for the agent: the marked copy (`note: None`) or a
/// note's close-up.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MarkedImage {
    pub note: Option<usize>,
    /// `png` or `jpg`.
    pub ext: String,
    pub bytes: Vec<u8>,
}

/// Draws numbered marks (`(note, shape)`) on a canonical copy (`data`,
/// `mime`, `width`×`height` as its meta says): the marked copy at the
/// copy's size and format within 1 MiB (always, even without marks), then a
/// close-up per mark that covers a small part of the image.
///
/// # Errors
/// [`MediaError::Failed`] with code `too_long` (`note`: the costliest
/// drawing) when the drawings take too long to draw, or `failed`;
/// [`MediaError::Unavailable`] when the helper is.
pub fn marks(
    data: &[u8],
    mime: &str,
    (width, height): (u32, u32),
    marks: &[(usize, MarkShape)],
) -> Result<Vec<MarkedImage>, MediaError> {
    let point = |(x, y): (f64, f64)| json!({"x": x, "y": y});
    let marks: Vec<Value> = marks
        .iter()
        .map(|(note, shape)| match shape {
            MarkShape::Pin(at) => json!({"note": note, "pin": point(*at)}),
            MarkShape::Area(strokes) => json!({
                "note": note,
                "strokes": strokes
                    .iter()
                    .map(|stroke| stroke.iter().copied().map(point).collect::<Vec<_>>())
                    .collect::<Vec<_>>(),
            }),
        })
        .collect();
    let reply = call(json!({
        "op": "marks",
        "data": BASE64.encode(data),
        "mime": mime,
        "width": width,
        "height": height,
        "marks": marks,
    }))?;
    let images = reply["images"]
        .as_array()
        .ok_or_else(|| MediaError::Unavailable("the media reply has no `images`".to_string()))?;
    images
        .iter()
        .map(|image| {
            let note = image["note"].as_u64().and_then(|n| usize::try_from(n).ok());
            Ok(MarkedImage {
                note: note.filter(|n| *n != 0),
                ext: image["ext"].as_str().unwrap_or("jpg").to_string(),
                bytes: bytes_field(image, "data")?,
            })
        })
        .collect()
}

/// Whether tests may run the real helper: `ZDX_GO` names a built `zdx-go`
/// (`just test-go` sets it). Tests that need pixels return early without it,
/// so the Rust build and `cargo test` need no Go, unless
/// `ZDX_GO_TEST_REQUIRED` is set (`just test-go`, `just ci`): then a missing
/// helper fails the test, so a gate never passes by skipping it.
///
/// # Panics
/// When the helper is missing and `ZDX_GO_TEST_REQUIRED` is set.
#[must_use]
pub fn helper_for_tests() -> bool {
    let available = std::env::var_os(PROGRAM_ENV).is_some() && program().is_ok();
    if !available {
        assert!(
            std::env::var_os("ZDX_GO_TEST_REQUIRED").is_none_or(|v| v.is_empty()),
            "{PROGRAM_ENV} does not name a built zdx-go (ZDX_GO_TEST_REQUIRED is set)"
        );
        eprintln!("skipped: set {PROGRAM_ENV} to a built zdx-go to run image tests");
    }
    available
}

#[cfg(all(test, unix))]
mod tests {
    use std::os::unix::fs::PermissionsExt as _;

    use super::*;

    fn script(dir: &std::path::Path, body: &str) -> PathBuf {
        let path = dir.join("fake-zdx-go");
        std::fs::write(&path, format!("#!/bin/sh\n{body}\n")).unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
        path
    }

    #[test]
    fn a_helper_without_a_protocol_reply_is_unavailable_and_says_why() {
        let dir = tempfile::tempdir().unwrap();
        let program = script(
            dir.path(),
            "cat >/dev/null; echo 'unknown command \"media\"' >&2; exit 2",
        );
        let Err(MediaError::Unavailable(message)) = call_at(&program, json!({"op": "fit"})) else {
            panic!("expected Unavailable");
        };
        assert!(message.contains("unknown command"), "{message}");

        let other = script(dir.path(), r#"cat >/dev/null; echo '{"protocol":2}'"#);
        assert!(matches!(
            call_at(&other, json!({"op": "fit"})),
            Err(MediaError::Unavailable(_))
        ));
    }

    #[test]
    fn a_refusal_carries_its_code_and_fields() {
        let dir = tempfile::tempdir().unwrap();
        let program = script(
            dir.path(),
            r#"cat >/dev/null; echo '{"protocol":1,"error":{"code":"too_many_pixels","message":"no","width":9,"height":7}}'"#,
        );
        let Err(MediaError::Failed(refusal)) = call_at(&program, json!({"op": "canonical"})) else {
            panic!("expected a refusal");
        };
        assert_eq!(
            (refusal.code.as_str(), refusal.width, refusal.height),
            ("too_many_pixels", 9, 7)
        );
    }

    #[test]
    fn fit_and_probe_through_the_real_helper() {
        if !helper_for_tests() {
            return;
        }
        let tall = crate::test_images::png_black(100, 3000);
        let fitted = fit_for_provider(&tall).unwrap();
        let (resized, mime) = fitted.resized.expect("over the edge");
        assert_eq!(mime, "image/jpeg");
        assert!(fitted.decodable);
        let header = probe(&resized).unwrap().unwrap();
        assert_eq!(
            (header.format.as_str(), header.width, header.height),
            ("jpeg", 67, 2000)
        );
        assert!(!decodable(b"not an image").unwrap());
        assert_eq!(probe(b"not an image").unwrap(), None);
    }
}
