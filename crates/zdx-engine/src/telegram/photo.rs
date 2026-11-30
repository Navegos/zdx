//! Photos sent with `sendPhoto`, made to fit Telegram's limits: at most a
//! 20:1 aspect ratio (center crop), a 1920 px long edge, and 10 MiB, as JPEG
//! when anything had to change. Shared by every surface that sends photos.
//! The rule and the pixel work are the Go media package's (`TelegramPhoto`
//! in `apps/shared/media`); the Go gateway calls it directly.

use std::path::Path;

use anyhow::{Result, anyhow};

/// A photo ready for `sendPhoto`.
pub type PreparedPhoto = zdx_tools::media::Photo;

/// Reads `path` and prepares it as a photo, typed by its content.
///
/// # Errors
/// Returns an error when the file cannot be read or decoded where it must be
/// re-encoded, when the result is still over Telegram's photo limit, or when
/// the media helper is unavailable.
pub fn prepare_photo_file(path: &Path) -> Result<PreparedPhoto> {
    zdx_tools::media::photo_file(path, "telegram").map_err(|err| anyhow!(err))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn small_jpeg_is_unchanged_and_large_png_becomes_a_fitting_jpeg() {
        if !zdx_tools::media::helper_for_tests() {
            return;
        }
        let dir = tempfile::tempdir().unwrap();
        let small = dir.path().join("a.jpg");
        std::fs::write(&small, zdx_tools::test_images::JPEG_4X4).unwrap();
        let kept = prepare_photo_file(&small).unwrap();
        assert!(!kept.changed);
        assert_eq!(kept.bytes, zdx_tools::test_images::JPEG_4X4);
        assert_eq!(kept.mime_type, "image/jpeg");

        let large = dir.path().join("wide.png");
        std::fs::write(&large, zdx_tools::test_images::png_black(4000, 1000)).unwrap();
        let fitted = prepare_photo_file(&large).unwrap();
        assert!(fitted.changed);
        assert_eq!(fitted.mime_type, "image/jpeg");
        assert_eq!(fitted.file_name, "wide.jpg");
        let header = zdx_tools::media::probe(&fitted.bytes).unwrap().unwrap();
        assert_eq!((header.width, header.height), (1920, 480));

        let missing = prepare_photo_file(&dir.path().join("missing.png")).unwrap_err();
        assert!(
            format!("{missing:#}").contains("read photo file"),
            "{missing:#}"
        );
    }
}
