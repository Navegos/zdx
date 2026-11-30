//! How full one thread's context window was at its last recorded request:
//! the same estimate the orchestrator's worker status and `[worker update]`
//! prompts carry ([`crate::tools::orchestrator::thread_context_json`]). It
//! reads at most the thread file's last 256 KiB, so a surface can ask for it
//! per selected thread without scanning transcripts.

use std::path::Path;

use serde::Serialize;
use serde_json::Value;

use super::{
    EngineViews, internal, invalid, resolve_alias_id, resolve_thread_param, valid_thread_id,
};
use crate::config::{Config, paths};
use crate::core::thread_persistence::{self, LatestContextUsage};
use crate::orchestration::bounded;
use crate::orchestration::views::ViewError;
use crate::tools::orchestrator::latest_context_json;

/// The `thread_context` view body.
#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct ThreadContextResponse {
    /// The thread the reading comes from: `active` resolved, then one
    /// `alias_to` hop, as `thread_view` reads it.
    pub source_id: String,
    /// `{input_tokens, model, provider, context_limit, percent_used,
    /// recorded_at, basis}` of the last request that recorded input tokens;
    /// `model`, `provider`, `context_limit`, and `percent_used` are null when
    /// unknown. Null when the file's last 256 KiB record no such request (or
    /// the thread has no file).
    pub context: Value,
    /// Why the limit of a model the built-in registry does not know is
    /// unknown: the views root's config, which defines custom providers, did
    /// not load in time.
    pub config_error: Option<String>,
}

/// Builds context readings with [`latest_context_json`] and loads the views
/// root's config (custom providers) only when a reading's model has no
/// built-in limit, at most once.
pub(super) struct ContextLimits<'a> {
    root: &'a Path,
    config: Option<Result<Config, String>>,
}

impl<'a> ContextLimits<'a> {
    pub(super) fn new(root: &'a Path) -> Self {
        Self { root, config: None }
    }

    pub(super) fn context(&mut self, usage: &LatestContextUsage) -> Value {
        let context = latest_context_json(usage, None);
        if !context["context_limit"].is_null()
            || context["model"].is_null()
            || context["provider"].is_null()
        {
            return context;
        }
        let root = self.root;
        let config = self.config.get_or_insert_with(|| {
            let layers = paths::config_layer_paths_for(root);
            bounded::start("thread context config", root, move || {
                Config::load_layered(&layers)
            })
            .wait()
        });
        match config {
            Ok(config) => latest_context_json(usage, Some(config)),
            Err(_) => context,
        }
    }

    /// Why a custom provider's limit is unknown: the config did not load.
    pub(super) fn config_error(&self) -> Option<String> {
        self.config.as_ref().and_then(|c| c.as_ref().err().cloned())
    }
}

impl EngineViews {
    /// The context estimate of `thread_id`.
    ///
    /// # Errors
    /// `Invalid` for a bad id, `Internal` when the thread file cannot be read.
    pub async fn thread_context(
        &self,
        thread_id: String,
    ) -> Result<ThreadContextResponse, ViewError> {
        let root = self.root.clone();
        tokio::task::spawn_blocking(move || {
            let target = resolve_thread_param(thread_id);
            if !valid_thread_id(&target) {
                return Err(invalid("Invalid thread ID"));
            }
            let source_id = resolve_alias_id(&target);
            let usage = thread_persistence::read_latest_context_usage(&source_id).map_err(|error| {
                tracing::warn!(thread = %source_id, error = %format!("{error:#}"), "Thread context read failed");
                internal("Thread context unavailable")
            })?;
            let Some(usage) = usage else {
                return Ok(ThreadContextResponse {
                    source_id,
                    context: Value::Null,
                    config_error: None,
                });
            };
            let mut limits = ContextLimits::new(&root);
            let context = limits.context(&usage);
            let config_error = limits.config_error();
            Ok(ThreadContextResponse {
                source_id,
                context,
                config_error,
            })
        })
        .await
        .map_err(|error| {
            tracing::warn!(%error, "Thread context task failed");
            internal("Thread context unavailable")
        })?
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::core::thread_persistence::{Thread, ThreadEvent, Usage};

    fn usage(input: u64, model: Option<&str>, provider: Option<&str>) -> ThreadEvent {
        ThreadEvent::usage(
            Usage::new(input, 10, 0, 0),
            model.map(str::to_string),
            provider.map(str::to_string),
            None,
            None,
        )
    }

    #[tokio::test]
    async fn reports_the_last_reading_and_keeps_unknowns() {
        let home = crate::test_support::temp_zdx_home_in_env();
        let views = EngineViews::local(home.path().to_path_buf());

        let known = format!("ctx-known-{}", uuid::Uuid::new_v4());
        let model = crate::models::available_models()
            .iter()
            .find(|m| m.context_limit > 0)
            .expect("a built-in model with a limit");
        let mut thread = Thread::with_id(known.clone()).expect("thread");
        thread
            .append(&usage(1_000, Some(model.id), Some(model.provider)))
            .expect("append");
        let body = views.thread_context(known.clone()).await.expect("known");
        assert_eq!(body.source_id, known);
        assert_eq!(body.context["input_tokens"], 1_000);
        assert_eq!(body.context["context_limit"], model.context_limit);
        assert_eq!(body.context["basis"], "last_recorded_request_input");
        assert!(body.context["percent_used"].is_f64());
        assert_eq!(body.config_error, None);

        let unknown_model = format!("ctx-unknown-{}", uuid::Uuid::new_v4());
        let mut thread = Thread::with_id(unknown_model.clone()).expect("thread");
        thread.append(&usage(500, None, None)).expect("append");
        let body = views
            .thread_context(unknown_model)
            .await
            .expect("unknown model");
        assert_eq!(body.context["input_tokens"], 500);
        assert!(body.context["context_limit"].is_null());
        assert!(body.context["percent_used"].is_null());

        let empty = format!("ctx-empty-{}", uuid::Uuid::new_v4());
        Thread::with_id(empty.clone())
            .expect("thread")
            .append(&ThreadEvent::user_message("hi"))
            .expect("append");
        assert!(
            views
                .thread_context(empty)
                .await
                .expect("empty")
                .context
                .is_null()
        );

        let missing = format!("ctx-missing-{}", uuid::Uuid::new_v4());
        assert!(
            views
                .thread_context(missing)
                .await
                .expect("missing")
                .context
                .is_null()
        );

        let err = views.thread_context("../x".to_string()).await.unwrap_err();
        assert_eq!(err.code, crate::orchestration::protocol::ErrorCode::Invalid);
    }
}
