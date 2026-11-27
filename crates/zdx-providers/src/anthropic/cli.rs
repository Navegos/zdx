//! Claude CLI (Anthropic OAuth) provider.

use anyhow::{Context, Result};
use zdx_types::ToolDefinition;

use super::shared::{
    build_api_messages_with_cache_control, build_beta_header, build_system_blocks,
    build_thinking_and_output_config, build_tool_defs, send_streaming_request,
    should_enable_interleaved_thinking_beta,
};
use super::types::{EffortLevel, StreamingMessagesRequest};
use crate::cache::PromptCacheTtl;
use crate::oauth::claude_cli as oauth_claude_cli;
use crate::shared::{ChatMessage, ProviderStream};

const API_VERSION: &str = "2023-06-01";
const BETA_HEADER: &str = "claude-code-20250219,oauth-2025-04-20";
const CLAUDE_CODE_SYSTEM_PROMPT: &str = "You are Claude Code, Anthropic's official CLI for Claude.";

/// Runtime config for Claude CLI requests.
#[derive(Debug, Clone)]
pub struct ClaudeCliConfig {
    pub model: String,
    pub max_tokens: u32,
    pub base_url: String,
    /// Whether extended thinking is enabled
    pub thinking_enabled: bool,
    /// Token budget for thinking (only used when `thinking_enabled` = true)
    pub thinking_budget_tokens: u32,
    /// Optional effort level for supported models
    pub thinking_effort: Option<EffortLevel>,
    /// Named OAuth account (`None` = default account).
    pub account: Option<String>,
    /// Explicit TTL for every cache breakpoint (`None`: the 5-minute
    /// default), from `cache::requested_cache_ttl`.
    pub cache_ttl: Option<PromptCacheTtl>,
}

impl ClaudeCliConfig {
    pub fn new(
        model: String,
        max_tokens: u32,
        base_url: Option<&str>,
        thinking_enabled: bool,
        thinking_budget_tokens: u32,
        thinking_effort: Option<EffortLevel>,
        account: Option<String>,
    ) -> Self {
        let base_url = base_url
            .unwrap_or(crate::ProviderKind::Anthropic.default_base_url())
            .to_string();
        Self {
            model,
            max_tokens,
            base_url,
            thinking_enabled,
            thinking_budget_tokens,
            thinking_effort,
            account,
            cache_ttl: None,
        }
    }

    #[must_use]
    pub fn with_cache_ttl(mut self, cache_ttl: Option<PromptCacheTtl>) -> Self {
        self.cache_ttl = cache_ttl;
        self
    }
}

/// Resolves OAuth credentials for an account, refreshing if expired.
///
/// # Errors
/// Returns an error if the operation fails.
pub async fn resolve_credentials(
    account: Option<&str>,
) -> Result<oauth_claude_cli::ClaudeCliCredentials> {
    let creds = oauth_claude_cli::load_credentials(account)?.ok_or_else(|| {
        let hint = account.map_or_else(
            || "zdx login --claude-cli".to_string(),
            |name| format!("zdx login --claude-cli --account {name}"),
        );
        anyhow::anyhow!("No Claude CLI OAuth credentials found. Run '{hint}' to authenticate.")
    })?;

    let creds = if creds.is_expired() {
        crate::oauth::refresh_locked(
            oauth_claude_cli::PROVIDER_KEY,
            account,
            |refresh| async move { oauth_claude_cli::refresh_token(&refresh).await },
        )
        .await
        .context("Failed to refresh Claude CLI OAuth token")?
    } else {
        creds
    };

    Ok(oauth_claude_cli::ClaudeCliCredentials {
        access: creds.access,
        refresh: creds.refresh,
        expires: creds.expires,
    })
}

/// Claude CLI API client.
pub struct ClaudeCliClient {
    config: ClaudeCliConfig,
    http: reqwest::Client,
}

impl ClaudeCliClient {
    /// Creates a new Claude CLI client with the given configuration.
    pub fn new(config: ClaudeCliConfig) -> Self {
        Self {
            config,
            http: crate::shared::streaming_http_client(),
        }
    }

    /// Sends a thread and returns an async stream of events.
    ///
    /// # Errors
    /// Returns an error if the operation fails.
    pub async fn send_messages_stream(
        &self,
        messages: &[ChatMessage],
        tools: &[ToolDefinition],
        system: Option<&str>,
    ) -> Result<ProviderStream> {
        let creds = resolve_credentials(self.config.account.as_deref()).await?;

        let request = self.build_streaming_request(messages, tools, system)?;
        let include_interleaved_beta = should_enable_interleaved_thinking_beta(
            &self.config.model,
            self.config.thinking_enabled,
        );
        let beta_header = build_beta_header(&[BETA_HEADER], include_interleaved_beta);

        let url = format!("{}/v1/messages?beta=true", self.config.base_url);

        send_streaming_request("claude-cli", &self.http, &url, &request, |builder| {
            builder
                .header("anthropic-version", API_VERSION)
                .header("Authorization", format!("Bearer {}", creds.access))
                .header("anthropic-beta", beta_header)
                .header("user-agent", "claude-cli/2.1.2 (external, cli)")
                .header("anthropic-dangerous-direct-browser-access", "true")
                .header("x-app", "cli")
        })
        .await
    }

    fn build_streaming_request<'a>(
        &'a self,
        messages: &[ChatMessage],
        tools: &'a [ToolDefinition],
        system: Option<&str>,
    ) -> Result<StreamingMessagesRequest<'a>> {
        // Convert messages to API format.
        // Only the last content block of the last user message gets cache_control.
        let api_messages = build_api_messages_with_cache_control(messages, self.config.cache_ttl);

        let tool_defs = build_tool_defs(tools);

        let system_blocks = build_system_blocks(
            system,
            Some(CLAUDE_CODE_SYSTEM_PROMPT),
            self.config.cache_ttl,
        );

        let (thinking, output_config) = build_thinking_and_output_config(
            &self.config.model,
            self.config.thinking_enabled,
            self.config.thinking_budget_tokens,
            self.config.thinking_effort,
        )?;

        let request = StreamingMessagesRequest {
            model: &self.config.model,
            max_tokens: self.config.max_tokens,
            messages: api_messages,
            tools: tool_defs,
            system: system_blocks,
            thinking,
            output_config,
            stream: true,
        };

        Ok(request)
    }
}

/// Constructs the Claude CLI client from the given context.
///
/// # Errors
/// Never returns an error; construction is infallible.
pub fn build(
    ctx: &crate::ProviderBuildContext<'_>,
) -> anyhow::Result<Box<dyn crate::StreamingProvider>> {
    let thinking_budget_tokens = ctx
        .thinking_level
        .compute_reasoning_budget(ctx.max_tokens)
        .unwrap_or(0);
    Ok(Box::new(ClaudeCliClient::new(
        ClaudeCliConfig::new(
            ctx.model.to_string(),
            ctx.max_tokens,
            ctx.base_url,
            ctx.thinking_level.is_enabled(),
            thinking_budget_tokens,
            EffortLevel::from_thinking_level(ctx.thinking_level, ctx.model),
            ctx.account.map(ToString::to_string),
        )
        .with_cache_ttl(ctx.cache_ttl),
    )))
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    fn cache_controls(cache_ttl: Option<PromptCacheTtl>) -> Vec<serde_json::Value> {
        let config = ClaudeCliConfig::new(
            "claude-opus-4-7".to_string(),
            4096,
            Some("http://mock-server"),
            false,
            0,
            None,
            None,
        )
        .with_cache_ttl(cache_ttl);
        let client = ClaudeCliClient::new(config);
        let messages = [
            ChatMessage::user("first"),
            ChatMessage::assistant_text("answer", None),
            ChatMessage::user("second"),
        ];
        let request = client
            .build_streaming_request(&messages, &[], Some("system prompt"))
            .unwrap();
        let payload = serde_json::to_value(&request).unwrap();
        let mut controls = Vec::new();
        let mut collect = |blocks: &serde_json::Value| {
            for block in blocks.as_array().into_iter().flatten() {
                if let Some(control) = block.get("cache_control") {
                    controls.push(control.clone());
                }
            }
        };
        collect(&payload["system"]);
        for message in payload["messages"].as_array().unwrap() {
            collect(&message["content"]);
        }
        controls
    }

    #[test]
    fn one_hour_ttl_marks_every_cache_breakpoint() {
        let controls = cache_controls(Some(PromptCacheTtl::OneHour));
        // Claude Code prelude, system prompt, previous turn's start, last user block.
        assert_eq!(controls.len(), 4);
        for control in controls {
            assert_eq!(control, json!({"type": "ephemeral", "ttl": "1h"}));
        }
    }

    #[test]
    fn default_ttl_sends_no_ttl_field() {
        let controls = cache_controls(None);
        assert_eq!(controls.len(), 4);
        for control in controls {
            assert_eq!(control, json!({"type": "ephemeral"}));
        }
    }

    #[test]
    fn build_request_for_opus_46_uses_adaptive_thinking() {
        let config = ClaudeCliConfig::new(
            "claude-opus-4-6".to_string(),
            4096,
            Some("http://mock-server"),
            true,
            2048,
            Some(EffortLevel::High),
            None,
        );
        let client = ClaudeCliClient::new(config);

        let request = client
            .build_streaming_request(&[ChatMessage::user("hi")], &[], None)
            .unwrap();

        let payload = serde_json::to_value(&request).unwrap();
        assert_eq!(
            payload["thinking"],
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(payload["output_config"], json!({"effort": "high"}));
    }

    #[test]
    fn build_request_for_legacy_model_keeps_budget_thinking() {
        let config = ClaudeCliConfig::new(
            "claude-opus-4-5".to_string(),
            4096,
            Some("http://mock-server"),
            true,
            1024,
            Some(EffortLevel::Low),
            None,
        );
        let client = ClaudeCliClient::new(config);

        let request = client
            .build_streaming_request(&[ChatMessage::user("hi")], &[], None)
            .unwrap();

        let payload = serde_json::to_value(&request).unwrap();
        assert_eq!(
            payload["thinking"],
            json!({"type": "enabled", "budget_tokens": 1024})
        );
        assert_eq!(payload["output_config"], json!({"effort": "low"}));
    }
}
