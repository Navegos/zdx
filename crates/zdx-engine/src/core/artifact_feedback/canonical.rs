//! The canonical copy of an image artifact: one small, upright JPEG or PNG
//! made from the original file, used for the Mini App preview, as the frame
//! annotation coordinates refer to, and as the picture the agent gets. The
//! original file is never changed.
//!
//! Browsers disagree on EXIF orientation (Chromium ignores it in WebP, for
//! one), and a phone does not need a full-size original to place a pin.
//! So the engine makes the copy once, the app shows it as is (it has no EXIF
//! to reinterpret), and marks are fractions of exactly these pixels.
//!
//! Identity: `source_sha256` is the SHA-256 of the original bytes (the
//! artifact version), always computed here from the bytes decoded. `sha256`
//! is the SHA-256 of the copy's bytes. Copies are cached under
//! `$ZDX_HOME/cache/artifact-images/` by source hash and [`CANONICAL_VERSION`],
//! so the copy of an earlier version stays available to draw marks on after
//! the file changes. The cache is content-addressed; a caller must resolve the
//! artifact for the thread before asking for a copy.
//!
//! Large originals (camera photos included) are shrunk automatically; the
//! limits on originals, [`MAX_SOURCE_BYTES`] and [`MAX_SOURCE_PIXELS`], only
//! bound what is read and decoded. They are checked before reading and
//! before decoding, and again for cached copies.
//!
//! Pixel work: the Go media helper (`zdx_tools::media::canonical`, the
//! `media.Canonical` port of this module's former Rust code) decodes,
//! shrinks, orients, and encodes; this module owns identity, the cache, the
//! limits on originals, and the slot gate. Making a copy runs one helper
//! process that holds the original's bytes (at most 25 MiB), its decoded
//! pixels (at most [`MAX_DECODED_BYTES`]), and a converted 8-bit copy of
//! them; the box filter writes the small output directly. At most
//! [`MAX_NORMALIZATIONS`] copies are made at once in this process, for
//! every caller (preview and feedback alike), and a slot is held until the
//! helper finishes, whoever was waiting for the result.

use std::fs;
use std::path::PathBuf;
use std::sync::{Condvar, Mutex};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

use super::{CurrentVersion, FeedbackError, hex, read_version};
use crate::config::paths;
use crate::core::artifacts::{self, ArtifactKind};

/// Bumped whenever the copy's pixels would change for the same original:
/// a new version makes new copies, and drafts made on an older copy are
/// refused instead of being drawn on a different frame.
/// 2: box-filter shrink (`thumbnail`) instead of a triangle filter. The Go
/// helper keeps that rule (same sizes, format, and orientation) with
/// another encoder, so a copy made now has other bytes than one the Rust
/// code made. Copies already cached stay valid and keep serving, so drafts
/// on them keep their frame; only an original never copied (or whose copy
/// was lost) gets the helper's bytes.
pub const CANONICAL_VERSION: u32 = 2;
/// Copies made at once in the process (decode and shrink), for every caller.
pub const MAX_NORMALIZATIONS: usize = 2;
/// How long a caller waits for a free slot before [`FeedbackError::Busy`].
const SLOT_WAIT: Duration = Duration::from_mins(1);
/// Largest original that can be annotated, in bytes (25 MiB). Larger
/// originals are not a problem for the copy (it is always small); this
/// bounds what is read, hashed, and decoded. Image-annotation only: attached
/// note images and other surfaces keep their own limits.
pub const MAX_SOURCE_BYTES: u64 = 25 * 1024 * 1024;
/// Largest original that can be annotated, in pixels (40 megapixels, a large
/// camera photo), checked from the header before anything is decoded
/// (orientation does not change it).
pub const MAX_SOURCE_PIXELS: u64 = 40_000_000;
/// Largest decoded output: [`MAX_SOURCE_PIXELS`] of 8-bit RGBA (160 MB). A
/// 16-bit or wider image near the pixel limit is refused instead. This
/// bounds the output buffer only, not peak memory: decoder working buffers
/// come on top (see the module docs).
pub const MAX_DECODED_BYTES: u64 = MAX_SOURCE_PIXELS * 4;

/// What the canonical copy is and where it came from (also its cache record).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct CanonicalMeta {
    pub version: u32,
    /// SHA-256 of the original file bytes.
    pub source_sha256: String,
    /// SHA-256 of the copy's bytes.
    pub sha256: String,
    /// `image/jpeg`, or `image/png` when the image uses transparency.
    pub mime: String,
    /// The copy's size: upright, at most 1568 px on its long edge.
    pub width: u32,
    pub height: u32,
    /// `PNG`, `JPEG`, or `WebP`.
    pub source_format: String,
    /// The original's length in bytes. Required: cache records without it
    /// predate the source limits and are not used.
    pub source_bytes: u64,
    /// The original's size as stored, before EXIF orientation.
    pub source_width: u32,
    pub source_height: u32,
    /// The original's EXIF orientation tag (1 means none), applied to the copy.
    pub source_orientation: u8,
}

impl CanonicalMeta {
    /// The original's upright size (EXIF orientation applied).
    #[must_use]
    pub fn source_upright(&self) -> (u32, u32) {
        if self.source_orientation >= 5 {
            (self.source_height, self.source_width)
        } else {
            (self.source_width, self.source_height)
        }
    }

    /// File extension of the copy.
    #[must_use]
    pub fn ext(&self) -> &'static str {
        if self.mime == "image/png" {
            "png"
        } else {
            "jpg"
        }
    }
}

#[derive(Debug, Clone)]
pub struct CanonicalImage {
    pub meta: CanonicalMeta,
    pub bytes: Vec<u8>,
}

/// The canonical copy of an image artifact of `thread_id`, made on first use.
///
/// # Errors
/// [`FeedbackError::ArtifactNotFound`] when the path is not an artifact of
/// the thread; [`FeedbackError::UnsupportedArtifact`] for formats other than
/// PNG, JPEG, and WebP; [`FeedbackError::Invalid`] when the original is over
/// a limit or cannot be read.
pub fn canonical_for_artifact(
    thread_id: &str,
    artifact_path: &str,
) -> Result<CanonicalImage, FeedbackError> {
    let (path, _mime) = artifacts::resolve_artifact_for_download(thread_id, artifact_path)
        .map_err(|_resolve| FeedbackError::ArtifactNotFound)?;
    if artifacts::kind_for_path(&path) != ArtifactKind::Image {
        return Err(FeedbackError::UnsupportedArtifact("this kind of"));
    }
    check_source_size(&path)?;
    let current = read_version(&path).map_err(|_read| FeedbackError::ArtifactNotFound)?;
    canonical_for_version(&current)
}

/// Refuses an original over [`MAX_SOURCE_BYTES`] from its length, before it
/// is read or hashed. A file that grows after this check is caught by
/// [`canonical_for_version`], which checks the bytes it got.
///
/// # Errors
/// [`FeedbackError::Invalid`] when the file is too large;
/// [`FeedbackError::ArtifactNotFound`] when it cannot be read.
pub(super) fn check_source_size(path: &std::path::Path) -> Result<(), FeedbackError> {
    let length = fs::metadata(path)
        .map_err(|_err| FeedbackError::ArtifactNotFound)?
        .len();
    if length > MAX_SOURCE_BYTES {
        return Err(too_large());
    }
    Ok(())
}

/// The copy for a version [`read_version`] read: its hash was computed from
/// exactly these bytes.
pub(super) fn canonical_for_version(
    current: &CurrentVersion,
) -> Result<CanonicalImage, FeedbackError> {
    let bytes = current
        .bytes
        .as_deref()
        .filter(|bytes| bytes.len() as u64 <= MAX_SOURCE_BYTES)
        .ok_or_else(too_large)?;
    canonical_for_hashed(&current.sha, bytes)
}

fn too_large() -> FeedbackError {
    FeedbackError::Invalid(
        "This image is larger than 25 MiB, too large to annotate. Images up to 25 MiB and 40 megapixels are annotated on an optimized copy."
            .to_string(),
    )
}

fn too_many_pixels(width: u32, height: u32) -> FeedbackError {
    FeedbackError::Invalid(format!(
        "This image is {width}×{height} px, more than 40 megapixels, too many to annotate. Images up to 25 MiB and 40 megapixels are annotated on an optimized copy."
    ))
}

/// Whether an original this size may be annotated. Applied to new copies
/// (from the file length and the header) and to cached ones, so a copy made
/// under an earlier, looser policy is never served or drawn on.
fn within_source_limits(bytes: u64, width: u32, height: u32) -> bool {
    bytes <= MAX_SOURCE_BYTES && u64::from(width) * u64::from(height) <= MAX_SOURCE_PIXELS
}

/// The copy for these original bytes, from the cache or made now and cached.
/// The source hash is computed here, so the cache entry always names the
/// bytes it was made from.
///
/// # Errors
/// As [`canonical_for_artifact`]; [`FeedbackError::Busy`] when no slot frees
/// up in time. A cache that cannot be written is not an error (the copy is
/// returned anyway).
pub fn canonical_from_bytes(bytes: &[u8]) -> Result<CanonicalImage, FeedbackError> {
    if bytes.len() as u64 > MAX_SOURCE_BYTES {
        return Err(too_large());
    }
    canonical_for_hashed(&hex(&Sha256::digest(bytes)), bytes)
}

/// `source_sha256` must be the SHA-256 of `bytes`: callers in this module
/// hash the bytes themselves or pass the hash [`read_version`] computed from
/// the same read.
fn canonical_for_hashed(
    source_sha256: &str,
    bytes: &[u8],
) -> Result<CanonicalImage, FeedbackError> {
    if let Some(cached) = cached(source_sha256) {
        return Ok(cached);
    }
    let _slot = NORMALIZATIONS.acquire(SLOT_WAIT)?;
    // Another caller may have made it while this one waited.
    if let Some(cached) = cached(source_sha256) {
        return Ok(cached);
    }
    #[cfg(any(test, feature = "testing"))]
    test_hooks::wait_while_paused(source_sha256);
    let made = normalize(source_sha256, bytes)?;
    if let Err(err) = store(&made) {
        tracing::warn!(error = %format!("{err:#}"), "Failed to cache canonical image copy");
    }
    Ok(made)
}

/// A counting gate: at most `max` holders at once, others wait up to a
/// deadline. One process-wide instance ([`NORMALIZATIONS`]) bounds image
/// normalization for every caller.
struct Gate {
    max: usize,
    running: Mutex<usize>,
    freed: Condvar,
}

/// Every normalization in the process, preview and feedback alike.
static NORMALIZATIONS: Gate = Gate::new(MAX_NORMALIZATIONS);

/// A held place in a [`Gate`], released on drop. Taken on the blocking thread
/// that does the work, so it lives exactly as long as the decode and shrink,
/// even when the request that asked for them is gone.
struct Slot<'a>(&'a Gate);

impl Gate {
    const fn new(max: usize) -> Self {
        Self {
            max,
            running: Mutex::new(0),
            freed: Condvar::new(),
        }
    }

    fn acquire(&self, wait: Duration) -> Result<Slot<'_>, FeedbackError> {
        let deadline = Instant::now() + wait;
        let mut running = self
            .running
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        while *running >= self.max {
            let left = deadline.saturating_duration_since(Instant::now());
            if left.is_zero() {
                return Err(FeedbackError::Busy);
            }
            running = self
                .freed
                .wait_timeout(running, left)
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .0;
        }
        *running += 1;
        Ok(Slot(self))
    }

    #[cfg(any(test, feature = "testing"))]
    fn running(&self) -> usize {
        *self
            .running
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
    }
}

impl Drop for Slot<'_> {
    fn drop(&mut self) {
        let mut running = self
            .0
            .running
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        *running = running.saturating_sub(1);
        self.0.freed.notify_one();
    }
}

/// Copies being made right now, across the process.
#[cfg(any(test, feature = "testing"))]
#[must_use]
pub fn normalizations_running() -> usize {
    NORMALIZATIONS.running()
}

/// Test-only pause: a normalization of a paused source holds its slot and
/// waits, so tests can observe the slot limit and disconnects.
#[cfg(any(test, feature = "testing"))]
pub mod test_hooks {
    use std::collections::HashSet;
    use std::sync::{Condvar, Mutex};

    static PAUSED: Mutex<Option<HashSet<String>>> = Mutex::new(None);
    static RESUMED: Condvar = Condvar::new();

    /// Normalizations of `source_sha256` wait, holding their slot, until the
    /// guard drops.
    ///
    /// # Panics
    /// When a test holding the pause lock panicked.
    #[must_use]
    pub fn pause(source_sha256: &str) -> PauseGuard {
        let key = source_sha256.to_ascii_lowercase();
        PAUSED
            .lock()
            .unwrap()
            .get_or_insert_with(HashSet::new)
            .insert(key.clone());
        PauseGuard(key)
    }

    pub struct PauseGuard(String);

    impl Drop for PauseGuard {
        fn drop(&mut self) {
            if let Some(set) = PAUSED.lock().unwrap().as_mut() {
                set.remove(&self.0);
            }
            RESUMED.notify_all();
        }
    }

    pub(super) fn wait_while_paused(source_sha256: &str) {
        let key = source_sha256.to_ascii_lowercase();
        let mut paused = PAUSED.lock().unwrap();
        while paused.as_ref().is_some_and(|set| set.contains(&key)) {
            paused = RESUMED.wait(paused).unwrap();
        }
    }
}

/// The cached copy of the original with this hash, if one was made (for
/// example by the preview) and is intact.
#[must_use]
pub fn cached(source_sha256: &str) -> Option<CanonicalImage> {
    let (meta_path, bytes_path) = cache_paths(source_sha256)?;
    let meta: CanonicalMeta = serde_json::from_slice(&fs::read(meta_path).ok()?).ok()?;
    let bytes = fs::read(bytes_path).ok()?;
    let intact = meta.version == CANONICAL_VERSION
        && meta.source_sha256.eq_ignore_ascii_case(source_sha256)
        && within_source_limits(meta.source_bytes, meta.source_width, meta.source_height)
        && hex(&Sha256::digest(&bytes)) == meta.sha256;
    intact.then_some(CanonicalImage { meta, bytes })
}

fn cache_paths(source_sha256: &str) -> Option<(PathBuf, PathBuf)> {
    if source_sha256.len() != 64 || !source_sha256.bytes().all(|b| b.is_ascii_hexdigit()) {
        return None;
    }
    let dir = paths::zdx_home().join("cache").join("artifact-images");
    let stem = format!(
        "{}-v{CANONICAL_VERSION}",
        source_sha256.to_ascii_lowercase()
    );
    Some((
        dir.join(format!("{stem}.json")),
        dir.join(format!("{stem}.img")),
    ))
}

/// Writes bytes then meta, each through a temporary file and a rename, so a
/// reader never sees a half-written copy (and the hash check catches the rest).
fn store(image: &CanonicalImage) -> anyhow::Result<()> {
    use anyhow::Context as _;
    let (meta_path, bytes_path) =
        cache_paths(&image.meta.source_sha256).context("invalid source hash")?;
    let dir = meta_path.parent().context("cache dir")?;
    fs::create_dir_all(dir).context("create image cache dir")?;
    let write = |path: &PathBuf, bytes: &[u8]| -> anyhow::Result<()> {
        let tmp = dir.join(format!(".tmp-{}", uuid::Uuid::new_v4()));
        fs::write(&tmp, bytes).context("write cache file")?;
        fs::rename(&tmp, path).inspect_err(|_err| {
            let _ = fs::remove_file(&tmp);
        })?;
        Ok(())
    };
    write(&bytes_path, &image.bytes)?;
    write(&meta_path, &serde_json::to_vec_pretty(&image.meta)?)?;
    Ok(())
}

/// Has the helper make the copy within the limits on originals.
fn normalize(source_sha256: &str, bytes: &[u8]) -> Result<CanonicalImage, FeedbackError> {
    use zdx_tools::media::MediaError;
    let copy = zdx_tools::media::canonical(bytes, MAX_SOURCE_PIXELS, MAX_DECODED_BYTES).map_err(
        |err| match err {
            MediaError::Failed(refusal) => match refusal.code.as_str() {
                "unsupported" => FeedbackError::UnsupportedArtifact(match refusal.what.as_str() {
                    "GIF" => "GIF",
                    "SVG" => "SVG",
                    _ => "this kind of",
                }),
                "too_many_pixels" => too_many_pixels(refusal.width, refusal.height),
                "too_much_memory" => FeedbackError::Invalid(format!(
                    "This image needs more than {} MB of memory to decode (16-bit colour?). Convert it to an 8-bit PNG or JPEG.",
                    MAX_DECODED_BYTES / 1_000_000
                )),
                "exif_unreadable" => FeedbackError::Invalid(
                    "The image's EXIF data could not be read, so it cannot be shown upright reliably."
                        .to_string(),
                ),
                "unreadable" => {
                    FeedbackError::Invalid("The image file could not be read.".to_string())
                }
                _ => FeedbackError::Storage(
                    anyhow::anyhow!(refusal.message).context("encode canonical image"),
                ),
            },
            MediaError::Unavailable(message) => FeedbackError::Storage(
                anyhow::anyhow!(message).context("make the canonical image copy"),
            ),
        },
    )?;
    Ok(CanonicalImage {
        meta: CanonicalMeta {
            version: CANONICAL_VERSION,
            source_sha256: source_sha256.to_ascii_lowercase(),
            sha256: hex(&Sha256::digest(&copy.bytes)),
            mime: copy.mime,
            width: copy.width,
            height: copy.height,
            source_format: copy.source_format,
            source_bytes: bytes.len() as u64,
            source_width: copy.source_width,
            source_height: copy.source_height,
            source_orientation: copy.source_orientation,
        },
        bytes: copy.bytes,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_gate_admits_its_limit_and_times_out_the_rest() {
        let gate = Gate::new(2);
        let first = gate.acquire(Duration::from_millis(10)).unwrap();
        let _second = gate.acquire(Duration::from_millis(10)).unwrap();
        assert_eq!(gate.running(), 2);
        assert!(matches!(
            gate.acquire(Duration::from_millis(50)),
            Err(FeedbackError::Busy)
        ));
        // A waiter gets the place as soon as a holder leaves.
        std::thread::scope(|scope| {
            let waiter = scope.spawn(|| gate.acquire(Duration::from_secs(10)).map(|_slot| ()));
            std::thread::sleep(Duration::from_millis(100));
            assert!(!waiter.is_finished(), "waits while the gate is full");
            drop(first);
            assert!(waiter.join().unwrap().is_ok());
        });
        assert_eq!(gate.running(), 1);
    }
}
