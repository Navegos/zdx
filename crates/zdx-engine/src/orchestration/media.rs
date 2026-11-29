//! The media operations of the engine socket (`prepare_image`,
//! `prepare_photo`, `transcribe_audio`), answered the same way by the engine
//! service, `zdx engine thread-op` for a Go coordinator, and `zdx telegram`.

use std::path::{Path, PathBuf};

use anyhow::{Context, Result};

use super::protocol::Reply;
use super::thread_ops;

/// The reply to `prepare_image`: how a saved incoming image reaches the
/// model (an inline copy, or saved only with the reason). Also answered by
/// `zdx engine thread-op` for a Go coordinator.
pub async fn prepare_image_reply(path: PathBuf) -> Reply {
    if let Err(err) = check_input_size(&path) {
        return error_reply(&err);
    }
    match tokio::task::spawn_blocking(move || {
        std::fs::read(&path)
            .map(|bytes| crate::core::chat_turn::prepare_inline_image(&path, &bytes))
    })
    .await
    {
        Ok(Ok(prepared)) => Reply::PreparedImage(prepared),
        Ok(Err(err)) => Reply::Error {
            message: format!("read image: {err}"),
            code: Some(super::protocol::ErrorCode::NotFound),
        },
        Err(err) => error_reply(&anyhow::anyhow!("prepare image: {err}")),
    }
}

/// The reply to `prepare_photo` (see [`prepare_photo`]). Also answered by
/// `zdx engine thread-op` for a Go coordinator.
pub async fn prepare_photo_reply(path: PathBuf) -> Reply {
    if !path.is_file() {
        return Reply::Error {
            message: format!("photo not found: {}", path.display()),
            code: Some(super::protocol::ErrorCode::NotFound),
        };
    }
    match tokio::task::spawn_blocking(move || prepare_photo(&path)).await {
        Ok(Ok(reply)) => reply,
        Ok(Err(err)) => error_reply(&err),
        Err(err) => error_reply(&anyhow::anyhow!("prepare photo: {err}")),
    }
}

/// The reply to `transcribe_audio` (see [`transcribe_audio`]). Also
/// answered by `zdx engine thread-op` for a Go coordinator.
pub async fn transcribe_audio_reply(
    path: &Path,
    file_name: &str,
    mime_type: Option<&str>,
    root: &Path,
) -> Reply {
    match transcribe_audio(path, file_name, mime_type, root).await {
        Ok(transcript) => Reply::Transcript { transcript },
        Err(err) => error_reply(&err),
    }
}

/// `prepare_photo`: the file made ready for `sendPhoto`, inline only when it
/// changed. Blocking.
///
/// # Errors
/// Returns an error when the file cannot be read or prepared.
pub fn prepare_photo(path: &Path) -> Result<Reply> {
    use base64::Engine as _;
    let photo = crate::telegram::photo::prepare_photo_file(path)?;
    Ok(Reply::PreparedPhoto {
        changed: photo.changed,
        data: photo
            .changed
            .then(|| base64::engine::general_purpose::STANDARD.encode(&photo.bytes)),
        file_name: photo.file_name,
        mime_type: photo.mime_type,
    })
}

/// Largest incoming media file `prepare_image` and `transcribe_audio` read:
/// above every input surfaces save (Telegram downloads stop at 20 MiB, voice
/// notes at 25 MiB).
pub const MAX_INPUT_FILE_BYTES: u64 = 50 * 1024 * 1024;

/// `not_found` for a missing file, `invalid` for one over
/// [`MAX_INPUT_FILE_BYTES`]; checked before anything is read.
pub(super) fn check_input_size(path: &Path) -> Result<()> {
    let len = std::fs::metadata(path)
        .map_err(|err| {
            thread_ops::coded(
                super::protocol::ErrorCode::NotFound,
                format!("read {}: {err}", path.display()),
            )
        })?
        .len();
    if len > MAX_INPUT_FILE_BYTES {
        return Err(thread_ops::coded(
            super::protocol::ErrorCode::Invalid,
            format!(
                "{} is {len} bytes, over the {MAX_INPUT_FILE_BYTES}-byte input limit",
                path.display()
            ),
        ));
    }
    Ok(())
}

/// Transcribes an incoming audio file with the transcription config of
/// `root`, as the bot does for a voice note.
///
/// # Errors
/// `not_found` when the file cannot be read; otherwise the provider error.
pub async fn transcribe_audio(
    path: &Path,
    file_name: &str,
    mime_type: Option<&str>,
    root: &Path,
) -> Result<Option<String>> {
    check_input_size(path)?;
    let bytes = tokio::fs::read(path).await.map_err(|err| {
        thread_ops::coded(
            super::protocol::ErrorCode::NotFound,
            format!("read {}: {err}", path.display()),
        )
    })?;
    let config =
        crate::config::Config::load_layered(&crate::config::paths::config_layer_paths_for(root))
            .context("load config")?;
    crate::audio::transcribe::transcribe_audio_if_configured(
        &config,
        &config.transcription,
        bytes,
        file_name,
        mime_type,
        None,
    )
    .await
}

/// The error reply for `err`, with its code when it has one.
pub(super) fn error_reply(err: &anyhow::Error) -> Reply {
    Reply::Error {
        message: format!("{err:#}"),
        code: thread_ops::error_code(err),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn input_files_over_the_limit_are_refused_before_reading() {
        let dir = tempfile::tempdir().unwrap();
        let big = dir.path().join("big.ogg");
        std::fs::File::create(&big)
            .unwrap()
            .set_len(MAX_INPUT_FILE_BYTES + 1)
            .unwrap();
        let code = |path: &Path| thread_ops::error_code(&check_input_size(path).unwrap_err());
        assert_eq!(code(&big), Some(super::super::protocol::ErrorCode::Invalid));
        assert_eq!(
            code(&dir.path().join("missing")),
            Some(super::super::protocol::ErrorCode::NotFound)
        );
    }
}
