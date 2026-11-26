//! Prompt-cache reporting metadata per provider route.
//!
//! Usage events store cache counters as plain numbers, so a `0` can mean
//! "the cache missed" or "this route never reports cache usage". This module
//! is the one place that says which routes report what, and for how long a
//! cache entry is expected to live.

use serde::Serialize;

use crate::{ProviderKind, github_copilot};

/// Registry `api` value for Anthropic Messages.
pub const API_ANTHROPIC_MESSAGES: &str = "anthropic-messages";
/// Registry `api` value for `OpenAI` Responses.
pub const API_OPENAI_RESPONSES: &str = "openai-responses";
/// Registry `api` value for Gemini `generateContent`.
pub const API_GOOGLE_GENERATIVE_AI: &str = "google-generative-ai";
/// Registry `api` value for `OpenAI`-compatible Chat Completions.
pub const API_OPENAI_COMPLETIONS: &str = "openai-completions";

/// Anthropic's default lifetime for an `ephemeral` cache breakpoint, which
/// applies when `cache_control` has no `ttl`: every Anthropic Messages request
/// except those [`requested_cache_ttl`] extends.
pub const ANTHROPIC_EPHEMERAL_TTL_SECS: u64 = 300;

/// An explicit prompt-cache lifetime a request asks for instead of the
/// route's default.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PromptCacheTtl {
    /// Anthropic `cache_control.ttl = "1h"`.
    OneHour,
}

impl PromptCacheTtl {
    #[must_use]
    pub fn secs(self) -> u64 {
        match self {
            Self::OneHour => 3_600,
        }
    }
}

/// The explicit prompt-cache TTL a request on `kind` asks for, or `None` for
/// the route default.
///
/// Only the Claude subscription route (`claude-cli`) asks for one hour, and
/// only for runs whose role keeps a thread busy with long gaps between
/// requests (`long_lived_role`: orchestrator and worker threads, decided by
/// the engine). Anthropic bills a 1-hour cache write at 2x the input price
/// against 1.25x for 5 minutes, so API-key routes keep the default.
/// `long_lived_role` is only evaluated for that route.
#[must_use]
pub fn requested_cache_ttl(
    kind: ProviderKind,
    long_lived_role: impl FnOnce() -> bool,
) -> Option<PromptCacheTtl> {
    (kind == ProviderKind::ClaudeCli && long_lived_role()).then_some(PromptCacheTtl::OneHour)
}

/// What a route reports about prompt-cache usage.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CacheReporting {
    /// Cache reads and cache writes are reported on every request
    /// (Anthropic Messages). A zero is a real zero.
    ReadsAndWrites,
    /// Cache reads are reported on every request; writes happen implicitly
    /// and are not reported (`OpenAI` Responses, Gemini). A zero read is a
    /// real miss, unless the profile's `may_omit_read` says the response can
    /// leave the read out.
    Reads,
    /// The route may or may not send cache fields (Chat Completions and
    /// routes ZDX cannot classify). A zero is not evidence of a miss.
    Unreliable,
}

/// Cache behavior of one provider route.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CacheProfile {
    /// Registry `api` value of the route, when known.
    pub api: Option<&'static str>,
    pub reporting: CacheReporting,
    /// How long an unused cache entry is expected to live. `None` when the
    /// provider does not document a fixed lifetime.
    pub ttl_secs: Option<u64>,
    /// A response can leave out the cache-read count. Usage events of the
    /// route record whether each response reported it (`cache_read_reported`);
    /// a recorded 0 without that record, or with `false`, is unknown, not a
    /// miss.
    pub may_omit_read: bool,
}

impl CacheProfile {
    const UNKNOWN: Self = Self {
        api: None,
        reporting: CacheReporting::Unreliable,
        ttl_secs: None,
        may_omit_read: false,
    };
}

/// Cache profile of a registry `api` value.
#[must_use]
pub fn cache_profile_for_api(api: &str) -> CacheProfile {
    match api.trim() {
        API_ANTHROPIC_MESSAGES => CacheProfile {
            api: Some(API_ANTHROPIC_MESSAGES),
            reporting: CacheReporting::ReadsAndWrites,
            ttl_secs: Some(ANTHROPIC_EPHEMERAL_TTL_SECS),
            may_omit_read: false,
        },
        // OpenAI keeps cached prefixes for 5-10 minutes of inactivity, up to
        // an hour off-peak: no fixed TTL.
        API_OPENAI_RESPONSES => CacheProfile {
            api: Some(API_OPENAI_RESPONSES),
            reporting: CacheReporting::Reads,
            ttl_secs: None,
            may_omit_read: false,
        },
        // Implicit caching; Gemini documents no lifetime for it.
        // `cachedContentTokenCount` is optional in `usageMetadata`.
        API_GOOGLE_GENERATIVE_AI => CacheProfile {
            api: Some(API_GOOGLE_GENERATIVE_AI),
            reporting: CacheReporting::Reads,
            ttl_secs: None,
            may_omit_read: true,
        },
        API_OPENAI_COMPLETIONS => CacheProfile {
            api: Some(API_OPENAI_COMPLETIONS),
            ..CacheProfile::UNKNOWN
        },
        _ => CacheProfile::UNKNOWN,
    }
}

/// Cache profile of the route that serves `model` on `provider`.
///
/// `provider` is a usage-event provider id (a built-in id or a custom
/// provider name). `api_hint` is the registry or user-override `api` for the
/// model; it decides the route for providers that serve several wire APIs and
/// for custom providers. Unknown providers without a hint are `Unreliable`.
#[must_use]
pub fn cache_profile(provider: &str, model: &str, api_hint: Option<&str>) -> CacheProfile {
    let hinted = api_hint
        .map(str::trim)
        .filter(|api| !api.is_empty())
        .map(cache_profile_for_api);
    let Some(kind) = ProviderKind::from_id(provider) else {
        return hinted.unwrap_or(CacheProfile::UNKNOWN);
    };
    match kind.fixed_api() {
        Some(api) => cache_profile_for_api(api),
        None => match kind {
            ProviderKind::GithubCopilot => hinted
                .filter(|profile| profile.api.is_some())
                .unwrap_or_else(|| {
                    cache_profile_for_api(github_copilot::api_for_model(model).as_str())
                }),
            _ => hinted
                .filter(|profile| profile.api.is_some())
                .unwrap_or_else(|| cache_profile_for_api(API_OPENAI_COMPLETIONS)),
        },
    }
}

impl ProviderKind {
    /// The one wire API this provider always uses, or `None` when the route
    /// depends on the model (`GithubCopilot`, `OpencodeGo`).
    #[must_use]
    pub fn fixed_api(self) -> Option<&'static str> {
        match self {
            Self::Anthropic | Self::ClaudeCli => Some(API_ANTHROPIC_MESSAGES),
            Self::OpenAI
            | Self::OpenAICodex
            | Self::Xai
            | Self::GrokBuild
            | Self::Meta
            | Self::MuseCode => Some(API_OPENAI_RESPONSES),
            Self::Gemini | Self::GoogleAntigravity => Some(API_GOOGLE_GENERATIVE_AI),
            Self::GithubCopilot | Self::OpencodeGo => None,
            Self::OpenRouter
            | Self::DeepSeek
            | Self::Xiaomi
            | Self::XiaomiPlan
            | Self::Mistral
            | Self::Moonshot
            | Self::Stepfun
            | Self::LMStudio
            | Self::Minimax
            | Self::Zai
            | Self::ElevenLabs
            | Self::Alibaba
            | Self::QwenCode => Some(API_OPENAI_COMPLETIONS),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn anthropic_routes_report_reads_and_writes_with_default_ttl() {
        for provider in ["anthropic", "claude-cli"] {
            let profile = cache_profile(provider, "claude-x", None);
            assert_eq!(profile.reporting, CacheReporting::ReadsAndWrites);
            assert_eq!(profile.ttl_secs, Some(ANTHROPIC_EPHEMERAL_TTL_SECS));
        }
    }

    #[test]
    fn only_long_lived_claude_subscription_runs_request_one_hour() {
        assert_eq!(
            requested_cache_ttl(ProviderKind::ClaudeCli, || true),
            Some(PromptCacheTtl::OneHour)
        );
        assert_eq!(requested_cache_ttl(ProviderKind::ClaudeCli, || false), None);
        for kind in [
            ProviderKind::Anthropic,
            ProviderKind::GithubCopilot,
            ProviderKind::OpencodeGo,
            ProviderKind::OpenAI,
        ] {
            assert_eq!(
                requested_cache_ttl(kind, || panic!("role read for {kind:?}")),
                None
            );
        }
        assert_eq!(PromptCacheTtl::OneHour.secs(), 3_600);
    }

    #[test]
    fn responses_and_gemini_report_reads_without_fixed_ttl() {
        let responses = cache_profile("openai", "model-a", None);
        assert_eq!(responses.reporting, CacheReporting::Reads);
        assert_eq!(responses.ttl_secs, None);
        let gemini = cache_profile("gemini", "model-b", None);
        assert_eq!(gemini.reporting, CacheReporting::Reads);
        assert_eq!(gemini.api, Some(API_GOOGLE_GENERATIVE_AI));
        assert!(gemini.may_omit_read);
        assert!(cache_profile("google-antigravity", "model-b", None).may_omit_read);
        assert!(!responses.may_omit_read);
    }

    #[test]
    fn chat_completions_and_unknown_routes_are_unreliable() {
        let compat = cache_profile("openrouter", "model-a", None);
        assert_eq!(compat.reporting, CacheReporting::Unreliable);
        assert_eq!(compat.api, Some(API_OPENAI_COMPLETIONS));
        let custom = cache_profile("my-custom", "model-a", None);
        assert_eq!(custom, CacheProfile::UNKNOWN);
    }

    #[test]
    fn mixed_providers_follow_the_model_route() {
        let copilot_claude = cache_profile("github-copilot", "claude-x", None);
        assert_eq!(copilot_claude.reporting, CacheReporting::ReadsAndWrites);
        let go_hinted = cache_profile("opencode-go", "model-a", Some(API_ANTHROPIC_MESSAGES));
        assert_eq!(go_hinted.reporting, CacheReporting::ReadsAndWrites);
        let go_default = cache_profile("opencode-go", "model-a", None);
        assert_eq!(go_default.reporting, CacheReporting::Unreliable);
        let custom_hinted = cache_profile("my-custom", "model-a", Some(API_OPENAI_RESPONSES));
        assert_eq!(custom_hinted.reporting, CacheReporting::Reads);
    }

    #[test]
    fn fixed_api_ignores_a_conflicting_hint() {
        let profile = cache_profile("anthropic", "claude-x", Some(API_OPENAI_COMPLETIONS));
        assert_eq!(profile.reporting, CacheReporting::ReadsAndWrites);
    }
}
