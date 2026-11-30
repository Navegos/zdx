//! Shared helpers for Anthropic API providers.
//!
//! This module contains shared logic used by both `AnthropicClient` (API key)
//! and `ClaudeCliClient` (OAuth).

use anyhow::{Result, bail};
use zdx_types::ToolDefinition;

use super::sse::SseParser;
use super::types::{
    ApiContentBlock, ApiMessage, ApiMessageContent, ApiToolDef, CacheControl, EffortLevel,
    OutputConfig, StreamingMessagesRequest, SystemBlock, ThinkingConfig,
};
use crate::cache::PromptCacheTtl;
use crate::debug_metrics::maybe_wrap_with_metrics;
use crate::shared::{ChatMessage, ProviderStream, classify_reqwest_error};
use crate::{DebugTrace, wrap_stream};

pub(crate) const INTERLEAVED_THINKING_BETA_HEADER: &str = "interleaved-thinking-2025-05-14";

pub(crate) fn build_beta_header(base_headers: &[&str], include_interleaved: bool) -> String {
    let mut headers = Vec::with_capacity(base_headers.len() + 1);
    headers.extend(base_headers.iter().copied());
    if include_interleaved {
        headers.push(INTERLEAVED_THINKING_BETA_HEADER);
    }
    headers.join(",")
}

/// `cache_ttl`: explicit TTL for the breakpoint (`None`: the 5-minute default).
/// `thinking_origin`: this request's `super::thinking_origin`, on routes that
/// replay earlier turns' thinking (see [`replay_start`]); `None` replays the
/// in-flight turn's thinking only.
pub(crate) fn build_api_messages_with_cache_control(
    messages: &[ChatMessage],
    cache_ttl: Option<PromptCacheTtl>,
    thinking_origin: Option<&str>,
) -> Vec<ApiMessage> {
    // By default only the in-flight turn's reasoning is replayed. See
    // `ReasoningReplay` for why, and for the one exception (redacted thinking).
    let replay = zdx_types::ReasoningReplay::for_messages(messages);
    let replay_from = thinking_origin.and_then(|origin| replay_start(messages, origin));
    let anchor = turn_start_anchor(messages);
    let mut api_messages = Vec::with_capacity(messages.len());
    let mut anchor_index = None;
    for (index, message) in messages.iter().enumerate() {
        let replay_reasoning =
            replay.allows(index, message) || replay_from.is_some_and(|from| index >= from);
        let api = ApiMessage::from_chat_message(message, false, replay_reasoning);
        if api.has_empty_blocks() {
            continue;
        }
        if anchor == Some(index) {
            anchor_index = Some(api_messages.len());
        }
        api_messages.push(api);
    }

    sanitize_tool_use_ids(&mut api_messages);
    apply_cache_control_to_last_user_block(&mut api_messages, cache_ttl);
    if let Some(index) = anchor_index {
        mark_last_block(&mut api_messages[index], cache_ttl);
    }

    api_messages
}

pub(crate) fn build_tool_defs(tools: &[ToolDefinition]) -> Option<Vec<ApiToolDef<'_>>> {
    if tools.is_empty() {
        None
    } else {
        Some(
            tools
                .iter()
                .map(|def| ApiToolDef::declared(def, tools))
                .collect::<Vec<_>>(),
        )
    }
}

///
/// # Errors
/// Returns an error if the operation fails.
pub(crate) fn build_thinking_and_output_config(
    model: &str,
    thinking_enabled: bool,
    thinking_budget_tokens: u32,
    thinking_effort: Option<EffortLevel>,
) -> Result<(Option<ThinkingConfig>, Option<OutputConfig>)> {
    let normalized_model = &*normalize_model_id(model);

    let thinking = if thinking_enabled {
        if supports_adaptive_thinking(normalized_model) {
            Some(ThinkingConfig::adaptive())
        } else {
            Some(ThinkingConfig::enabled(thinking_budget_tokens))
        }
    } else {
        None
    };

    let output_config = if supports_effort_control(normalized_model) {
        thinking_effort
            .map(|effort| {
                let effort_supported = match effort {
                    EffortLevel::Low | EffortLevel::Medium | EffortLevel::High => true,
                    EffortLevel::XHigh => supports_xhigh_effort(normalized_model),
                    EffortLevel::Max => supports_max_effort(normalized_model),
                };
                if !effort_supported {
                    bail!(
                        "Anthropic model '{normalized_model}' does not support output_config.effort=\"{}\". \
                         Use a lower thinking level or switch to a model with full effort control.",
                        match effort {
                            EffortLevel::XHigh => "xhigh",
                            EffortLevel::Max => "max",
                            _ => unreachable!(),
                        }
                    );
                }
                Ok(OutputConfig::new(effort))
            })
            .transpose()?
    } else {
        None
    };

    Ok((thinking, output_config))
}

pub(crate) fn should_enable_interleaved_thinking_beta(model: &str, thinking_enabled: bool) -> bool {
    if !thinking_enabled {
        return false;
    }

    let model = &*normalize_model_id(model);
    if supports_adaptive_thinking(model) {
        return false;
    }

    model.starts_with("claude-opus-4")
        || model.starts_with("claude-sonnet-4")
        || model.starts_with("claude-haiku-4")
}

/// Bare Anthropic model id for capability checks: any `provider:` prefix is
/// stripped, and dotted versions (`claude-sonnet-4.6`, as GitHub Copilot
/// names them) are read as Anthropic's dashed form (`claude-sonnet-4-6`).
pub(crate) fn normalize_model_id(model: &str) -> std::borrow::Cow<'_, str> {
    let bare = model.rsplit(':').next().unwrap_or(model);
    if bare.contains('.') {
        std::borrow::Cow::Owned(bare.replace('.', "-"))
    } else {
        std::borrow::Cow::Borrowed(bare)
    }
}

/// Legacy Claude models that still use manual extended thinking
/// (`thinking: {type: "enabled", budget_tokens}`). Anything newer —
/// including future Anthropic models — defaults to adaptive thinking
/// with `output_config.effort`.
fn uses_legacy_budget_thinking(model: &str) -> bool {
    model.starts_with("claude-opus-4-5")
        || model.starts_with("claude-sonnet-4-5")
        || model.starts_with("claude-haiku-4-5")
        || model.starts_with("claude-3")
}

fn supports_max_effort(model: &str) -> bool {
    !uses_legacy_budget_thinking(model)
}

/// `xhigh` sits between `high` and `max`. Opus/Sonnet 4.6 expose only
/// 4 effort levels (low/medium/high/max); everything newer has all 5.
fn supports_xhigh_effort(model: &str) -> bool {
    !uses_legacy_budget_thinking(model)
        && !model.starts_with("claude-opus-4-6")
        && !model.starts_with("claude-sonnet-4-6")
}

fn supports_adaptive_thinking(model: &str) -> bool {
    !uses_legacy_budget_thinking(model)
}

fn supports_effort_control(model: &str) -> bool {
    // Opus 4.5 is the one legacy budget-thinking model that also accepts
    // `output_config.effort` (low/medium/high only).
    model.starts_with("claude-opus-4-5") || !uses_legacy_budget_thinking(model)
}

pub(crate) fn build_system_blocks(
    prompt: Option<&str>,
    prelude: Option<&'static str>,
    cache_ttl: Option<PromptCacheTtl>,
) -> Option<Vec<SystemBlock>> {
    let mut blocks = Vec::new();

    if let Some(prelude) = prelude {
        blocks.push(SystemBlock::with_cache_control(prelude, cache_ttl));
    }

    if let Some(prompt) = prompt {
        blocks.push(SystemBlock::with_cache_control(prompt, cache_ttl));
    }

    if blocks.is_empty() {
        None
    } else {
        Some(blocks)
    }
}

///
/// # Errors
/// Returns an error if the operation fails.
pub(crate) async fn send_streaming_request(
    provider: &str,
    client: &reqwest::Client,
    url: &str,
    request: &StreamingMessagesRequest<'_>,
    thinking_origin: Option<&str>,
    header_fn: impl FnOnce(reqwest::RequestBuilder) -> reqwest::RequestBuilder,
) -> Result<ProviderStream> {
    use crate::shared::USER_AGENT;

    let trace = DebugTrace::from_env(request.model, None);
    crate::shared::log_request(provider, url);
    let builder = client
        .post(url)
        .header("content-type", "application/json")
        .header("accept", "application/json")
        .header("user-agent", USER_AGENT);

    let response = if let Some(trace) = &trace {
        let body = serde_json::to_vec(request)?;
        trace.write_request(&body);
        header_fn(builder.body(body))
            .send()
            .await
            .map_err(|e| classify_reqwest_error(&e))?
    } else {
        header_fn(builder.json(request))
            .send()
            .await
            .map_err(|e| classify_reqwest_error(&e))?
    };

    let response = crate::shared::check_response_status(provider, response).await?;

    let byte_stream = wrap_stream(trace, response.bytes_stream());
    let event_stream = SseParser::new(byte_stream).with_thinking_origin(thinking_origin);
    Ok(maybe_wrap_with_metrics(event_stream))
}

/// First message from which earlier turns' thinking goes back on a request
/// with `origin`, or `None` when no earlier turn's thinking does.
///
/// Thinking is sent back in the newest unbroken run of blocks this origin
/// produced: Anthropic accepts leaving out the oldest blocks, never one in
/// between, and checks each block against the system prompt, tools, and
/// earlier messages it was produced after. The run starts after the last
/// earlier message holding thinking it must not send: another origin's, an
/// unstamped or unsigned block (other routes, replay off, older threads), a
/// redacted block (always sent, origin unknown), or another provider's.
///
/// After a rejected replay ([`is_thinking_rejection`]) the caller clears the
/// origin of the rejected blocks (`zdx_types::cut_earlier_thinking_replay`),
/// so they end the run and newer blocks stay eligible.
pub(crate) fn replay_start(messages: &[ChatMessage], origin: &str) -> Option<usize> {
    let turn_start = zdx_types::current_turn_start(messages);
    let from = messages
        .iter()
        .rposition(|message| holds_thinking(message, |token| !is_origin(token, origin)))
        .map_or(0, |index| index + 1);
    messages
        .get(from..turn_start)?
        .iter()
        .any(|message| holds_thinking(message, |token| is_origin(token, origin)))
        .then_some(from)
}

fn is_origin(token: Option<&zdx_types::ReplayToken>, origin: &str) -> bool {
    matches!(
        token,
        Some(zdx_types::ReplayToken::Anthropic { signature, origin: stamped })
            if !signature.is_empty() && stamped == origin
    )
}

fn holds_thinking(
    message: &ChatMessage,
    matches: impl Fn(Option<&zdx_types::ReplayToken>) -> bool,
) -> bool {
    let crate::shared::MessageContent::Blocks(blocks) = &message.content else {
        return false;
    };
    blocks.iter().any(|block| match block {
        crate::shared::ChatContentBlock::Reasoning(reasoning) => matches(reasoning.replay.as_ref()),
        _ => false,
    })
}

/// The stream of a request sent again without earlier turns' thinking after
/// [`is_thinking_rejection`], led by `StreamEvent::ThinkingReplayRejected`.
pub(crate) fn after_thinking_rejection(stream: ProviderStream) -> ProviderStream {
    use futures_util::StreamExt;
    futures_util::stream::once(async { Ok(crate::shared::StreamEvent::ThinkingReplayRejected) })
        .chain(stream)
        .boxed()
}

/// Whether `err` is the API rejecting thinking blocks sent back (HTTP 400
/// naming thinking, e.g. a block "bound to a different conversation"). The
/// request failed before any output, so it can be sent again without the
/// earlier turns' thinking.
pub(crate) fn is_thinking_rejection(err: &anyhow::Error) -> bool {
    err.downcast_ref::<crate::shared::ProviderError>()
        .is_some_and(|err| {
            err.status == Some(400)
                && [Some(err.message.as_str()), err.details.as_deref()]
                    .into_iter()
                    .flatten()
                    .any(|text| text.to_ascii_lowercase().contains("thinking"))
        })
}

/// The latest turn-start user message before the last user message: the
/// current turn's start on a mid-turn request, the previous turn's start on a
/// turn-start request. A breakpoint there reads the entry the turn's first
/// request wrote, which the 20-block lookback from the last breakpoint cannot
/// reach once earlier reasoning is dropped or the turn grows long, and every
/// read refreshes that entry's lifetime for the next turn.
///
/// Anthropic accepts at most 4 `cache_control` breakpoints per request, and a
/// `claude-cli` request now uses all of them (Claude Code prelude, system
/// prompt, this anchor, last user block). A new breakpoint needs one removed.
fn turn_start_anchor(messages: &[ChatMessage]) -> Option<usize> {
    let last_user = messages.iter().rposition(|m| m.role == "user")?;
    messages[..last_user]
        .iter()
        .rposition(ChatMessage::starts_turn)
}

fn apply_cache_control_to_last_user_block(
    api_messages: &mut [ApiMessage],
    cache_ttl: Option<PromptCacheTtl>,
) {
    if let Some(last_user_msg) = api_messages.iter_mut().rev().find(|m| m.role == "user") {
        mark_last_block(last_user_msg, cache_ttl);
    }
}

fn mark_last_block(message: &mut ApiMessage, cache_ttl: Option<PromptCacheTtl>) {
    match &mut message.content {
        ApiMessageContent::Text(text) => {
            message.content = ApiMessageContent::Blocks(vec![ApiContentBlock::Text {
                text: std::mem::take(text),
                cache_control: Some(CacheControl::ephemeral_with_ttl(cache_ttl)),
            }]);
        }
        ApiMessageContent::Blocks(blocks) => {
            if let Some(
                ApiContentBlock::Text { cache_control, .. }
                | ApiContentBlock::Image { cache_control, .. }
                | ApiContentBlock::ToolResult { cache_control, .. },
            ) = blocks.last_mut()
            {
                *cache_control = Some(CacheControl::ephemeral_with_ttl(cache_ttl));
            }
        }
    }
}

fn sanitize_tool_use_ids(api_messages: &mut [ApiMessage]) {
    fn sanitize(id: &str) -> String {
        id.chars()
            .map(|c| {
                if c.is_ascii_alphanumeric() || c == '_' || c == '-' {
                    c
                } else {
                    '_'
                }
            })
            .collect::<String>()
    }

    for message in api_messages.iter_mut() {
        let ApiMessageContent::Blocks(blocks) = &mut message.content else {
            continue;
        };

        for block in blocks.iter_mut() {
            match block {
                ApiContentBlock::ToolUse { id, .. } => {
                    let sanitized = sanitize(id);
                    if sanitized != *id {
                        *id = sanitized;
                    }
                }
                ApiContentBlock::ToolResult { tool_use_id, .. } => {
                    let sanitized = sanitize(tool_use_id);
                    if sanitized != *tool_use_id {
                        *tool_use_id = sanitized;
                    }
                }
                _ => {}
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;
    use crate::shared::{ChatContentBlock, MessageContent, ReasoningBlock, ReplayToken};

    /// Tool references render as the declared tool names, as written.
    #[test]
    fn tool_refs_render_as_declared_names() {
        let tools = crate::tool_names::ToolNames::tool_ref_fixture();
        let defs = serde_json::to_value(build_tool_defs(&tools)).unwrap();
        assert_eq!(defs[1]["name"], "Edit");
        assert_eq!(defs[2]["name"], "Apply_Patch");
        assert_eq!(defs[0]["description"], "Use Edit or Apply_Patch.");
        assert_eq!(defs[1]["description"], "Edit a file.");
        assert_eq!(defs[3]["description"], crate::tool_names::LITERAL_REF_TEXT);
    }

    /// GitHub Copilot names Claude models with dots (`claude-haiku-4.5`);
    /// capability checks must read them like Anthropic's dashed ids.
    #[test]
    fn dotted_model_ids_get_the_same_thinking_as_dashed_ids() {
        let (thinking, _) =
            build_thinking_and_output_config("claude-haiku-4.5", true, 2048, None).unwrap();
        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "enabled", "budget_tokens": 2048})
        );
        assert!(should_enable_interleaved_thinking_beta(
            "github-copilot:claude-haiku-4.5",
            true
        ));
        assert!(
            build_thinking_and_output_config(
                "claude-sonnet-4.6",
                true,
                0,
                Some(EffortLevel::XHigh)
            )
            .is_err()
        );
        assert_eq!(
            EffortLevel::from_thinking_level(zdx_types::ThinkingLevel::XHigh, "claude-sonnet-4.6"),
            Some(EffortLevel::Max)
        );
    }

    #[test]
    fn thinking_and_effort_opus_46_uses_adaptive_and_allows_max() {
        let (thinking, output_config) =
            build_thinking_and_output_config("claude-opus-4-6", true, 4096, Some(EffortLevel::Max))
                .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "max"})
        );
    }

    #[test]
    fn thinking_and_effort_opus_45_keeps_enabled_budget_and_high_effort() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-opus-4-5",
            true,
            2048,
            Some(EffortLevel::High),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "enabled", "budget_tokens": 2048})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "high"})
        );
    }

    #[test]
    fn effort_is_sent_when_thinking_is_disabled() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-opus-4-6",
            false,
            4096,
            Some(EffortLevel::High),
        )
        .unwrap();

        assert!(thinking.is_none());
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "high"})
        );
    }

    #[test]
    fn effort_is_not_sent_for_models_without_effort_support() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-sonnet-4-5",
            true,
            1024,
            Some(EffortLevel::Medium),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "enabled", "budget_tokens": 1024})
        );
        assert!(output_config.is_none());
    }

    #[test]
    fn max_effort_errors_on_non_opus_46() {
        let err =
            build_thinking_and_output_config("claude-opus-4-5", true, 1024, Some(EffortLevel::Max))
                .expect_err("max effort should fail on opus 4.5");

        assert!(
            err.to_string()
                .contains("does not support output_config.effort=\"max\""),
            "unexpected error: {err}"
        );
    }

    #[test]
    fn xhigh_effort_errors_on_opus_45() {
        let err = build_thinking_and_output_config(
            "claude-opus-4-5",
            true,
            1024,
            Some(EffortLevel::XHigh),
        )
        .expect_err("xhigh effort should fail on opus 4.5");

        assert!(
            err.to_string()
                .contains("does not support output_config.effort=\"xhigh\""),
            "unexpected error: {err}"
        );
    }

    #[test]
    fn xhigh_effort_errors_on_opus_46() {
        let err = build_thinking_and_output_config(
            "claude-opus-4-6",
            true,
            1024,
            Some(EffortLevel::XHigh),
        )
        .expect_err("xhigh effort should fail on opus 4.6");

        assert!(
            err.to_string()
                .contains("does not support output_config.effort=\"xhigh\""),
            "unexpected error: {err}"
        );
    }

    #[test]
    fn xhigh_effort_errors_on_sonnet_46() {
        let err = build_thinking_and_output_config(
            "claude-sonnet-4-6",
            true,
            1024,
            Some(EffortLevel::XHigh),
        )
        .expect_err("xhigh effort should fail on sonnet 4.6");

        assert!(
            err.to_string()
                .contains("does not support output_config.effort=\"xhigh\""),
            "unexpected error: {err}"
        );
    }

    #[test]
    fn thinking_and_effort_opus_47_uses_adaptive_and_xhigh_effort() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-opus-4-7",
            true,
            4096,
            Some(EffortLevel::XHigh),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "xhigh"})
        );
    }

    #[test]
    fn thinking_and_effort_opus_48_uses_adaptive_and_xhigh_effort() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-opus-4-8",
            true,
            4096,
            Some(EffortLevel::XHigh),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "xhigh"})
        );
    }

    #[test]
    fn thinking_and_effort_fable_5_uses_adaptive_and_full_effort() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-fable-5",
            true,
            4096,
            Some(EffortLevel::XHigh),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "xhigh"})
        );

        let (_, output_config) =
            build_thinking_and_output_config("claude-fable-5", true, 4096, Some(EffortLevel::Max))
                .unwrap();

        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "max"})
        );
    }

    #[test]
    fn unknown_future_model_defaults_to_adaptive_and_full_effort() {
        let (thinking, output_config) =
            build_thinking_and_output_config("claude-opus-5", true, 4096, Some(EffortLevel::XHigh))
                .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "xhigh"})
        );

        let (_, output_config) =
            build_thinking_and_output_config("claude-opus-5", true, 4096, Some(EffortLevel::Max))
                .unwrap();

        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "max"})
        );
    }

    #[test]
    fn max_effort_allowed_on_opus_47() {
        let (_, output_config) =
            build_thinking_and_output_config("claude-opus-4-7", true, 4096, Some(EffortLevel::Max))
                .unwrap();

        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "max"})
        );
    }

    #[test]
    fn interleaved_beta_disabled_for_opus_47() {
        assert!(!should_enable_interleaved_thinking_beta(
            "claude-opus-4-7",
            true
        ));
    }

    #[test]
    fn opus_47_adaptive_thinking_explicitly_requests_summarized_display() {
        // Anthropic Opus 4.7 silently changed the default `thinking.display`
        // from "summarized" to "omitted" — without this explicit opt-in,
        // the API would return thinking blocks with empty `thinking` text
        // and only a signature, leaving the UI blank.
        // See: docs/SPEC.md and Anthropic adaptive-thinking#summarized-thinking.
        let (thinking, _) = build_thinking_and_output_config(
            "claude-opus-4-7",
            true,
            4096,
            Some(EffortLevel::High),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
    }

    #[test]
    fn provider_prefixed_model_ids_are_normalized() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-cli:claude-opus-4-6",
            true,
            4096,
            Some(EffortLevel::High),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "high"})
        );
    }

    #[test]
    fn interleaved_beta_enabled_for_legacy_claude_4_with_thinking() {
        assert!(should_enable_interleaved_thinking_beta(
            "claude-opus-4-5",
            true
        ));
        assert!(should_enable_interleaved_thinking_beta(
            "claude-sonnet-4-5",
            true
        ));
    }

    #[test]
    fn interleaved_beta_disabled_for_opus_46_or_thinking_off() {
        assert!(!should_enable_interleaved_thinking_beta(
            "claude-opus-4-6",
            true
        ));
        assert!(!should_enable_interleaved_thinking_beta(
            "claude-opus-4-5",
            false
        ));
    }

    #[test]
    fn thinking_and_effort_sonnet_46_uses_adaptive_and_high_effort() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-sonnet-4-6",
            true,
            4096,
            Some(EffortLevel::High),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "high"})
        );
    }

    #[test]
    fn max_effort_allowed_on_sonnet_46() {
        let (thinking, output_config) = build_thinking_and_output_config(
            "claude-sonnet-4-6",
            true,
            4096,
            Some(EffortLevel::Max),
        )
        .unwrap();

        assert_eq!(
            serde_json::to_value(thinking.unwrap()).unwrap(),
            json!({"type": "adaptive", "display": "summarized"})
        );
        assert_eq!(
            serde_json::to_value(output_config.unwrap()).unwrap(),
            json!({"effort": "max"})
        );
    }

    #[test]
    fn interleaved_beta_disabled_for_sonnet_46() {
        assert!(!should_enable_interleaved_thinking_beta(
            "claude-sonnet-4-6",
            true
        ));
    }

    #[test]
    fn interleaved_beta_enabled_for_sonnet_45_with_thinking() {
        assert!(should_enable_interleaved_thinking_beta(
            "claude-sonnet-4-5",
            true
        ));
    }

    #[test]
    fn plain_text_last_user_message_gets_cache_control() {
        let api_messages =
            build_api_messages_with_cache_control(&[ChatMessage::user("hello")], None, None);

        assert_eq!(api_messages.len(), 1);
        match &api_messages[0].content {
            ApiMessageContent::Blocks(blocks) => match &blocks[0] {
                ApiContentBlock::Text {
                    text,
                    cache_control,
                } => {
                    assert_eq!(text, "hello");
                    assert!(cache_control.is_some());
                }
                other => panic!("expected text block, got {other:?}"),
            },
            other @ ApiMessageContent::Text(_) => panic!("expected blocks content, got {other:?}"),
        }
    }

    #[test]
    fn image_last_user_block_gets_cache_control() {
        let message = ChatMessage {
            role: "user".to_string(),
            phase: None,
            context: None,
            context_key: None,
            content: MessageContent::Blocks(vec![ChatContentBlock::Image {
                mime_type: "image/png".to_string(),
                data: "Zm9v".to_string(),
            }]),
        };

        let api_messages = build_api_messages_with_cache_control(&[message], None, None);

        match &api_messages[0].content {
            ApiMessageContent::Blocks(blocks) => match &blocks[0] {
                ApiContentBlock::Image { cache_control, .. } => {
                    assert!(cache_control.is_some());
                }
                other => panic!("expected image block, got {other:?}"),
            },
            other @ ApiMessageContent::Text(_) => panic!("expected blocks content, got {other:?}"),
        }
    }

    fn assistant_reasoning_message(text: &str, signature: &str) -> ChatMessage {
        ChatMessage::assistant_blocks(vec![ChatContentBlock::Reasoning(ReasoningBlock {
            text: Some(text.to_string()),
            replay: Some(ReplayToken::Anthropic {
                signature: signature.to_string(),
                origin: String::new(),
            }),
        })])
    }

    /// Reasoning from turns before the last user message is not replayed.
    /// On a proxy backend that does not filter prior-turn thinking
    /// server-side, replaying it grows the request without bound.
    #[test]
    fn prior_turn_reasoning_is_dropped_from_the_request() {
        let messages = vec![
            ChatMessage::user("first question"),
            assistant_reasoning_message("old thinking", "sig_old"),
            ChatMessage::user("second question"),
        ];

        let api_messages = build_api_messages_with_cache_control(&messages, None, None);

        assert_eq!(
            api_messages.len(),
            2,
            "reasoning-only prior turn is dropped"
        );
        assert!(
            !serde_json::to_string(&api_messages)
                .unwrap()
                .contains("old thinking"),
            "prior-turn reasoning must not reach the wire"
        );
    }

    /// The in-flight turn's reasoning is still replayed: the API requires the
    /// thinking block on the assistant turn being continued.
    #[test]
    fn current_turn_reasoning_is_replayed() {
        let messages = vec![
            ChatMessage::user("first question"),
            assistant_reasoning_message("old thinking", "sig_old"),
            ChatMessage::user("second question"),
            assistant_reasoning_message("current thinking", "sig_new"),
        ];

        let api_messages = build_api_messages_with_cache_control(&messages, None, None);

        assert!(
            serde_json::to_string(&api_messages)
                .unwrap()
                .contains("current thinking"),
            "current-turn reasoning must be replayed"
        );
    }

    /// A prior-turn `redacted_thinking` block is opaque server-side state and
    /// must be echoed back even though its turn's visible reasoning is dropped.
    #[test]
    fn prior_turn_redacted_thinking_is_still_replayed() {
        let redacted = ChatMessage::assistant_blocks(vec![
            ChatContentBlock::Reasoning(ReasoningBlock {
                text: None,
                replay: Some(ReplayToken::AnthropicRedacted {
                    data: "opaque_blob".to_string(),
                }),
            }),
            ChatContentBlock::text("done"),
        ]);
        let messages = vec![
            ChatMessage::user("first question"),
            redacted,
            ChatMessage::user("second question"),
        ];

        let api_messages = build_api_messages_with_cache_control(&messages, None, None);

        assert!(
            serde_json::to_string(&api_messages)
                .unwrap()
                .contains("opaque_blob"),
            "redacted thinking must round-trip on prior turns too"
        );
    }

    #[test]
    fn build_beta_header_only_includes_interleaved_when_requested() {
        assert_eq!(build_beta_header(&[], false), "");
        assert_eq!(
            build_beta_header(&[], true),
            INTERLEAVED_THINKING_BETA_HEADER
        );
        assert_eq!(
            build_beta_header(&["claude-code-20250219,oauth-2025-04-20"], true),
            "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14"
        );
        assert_eq!(
            build_beta_header(&["claude-code-20250219,oauth-2025-04-20"], false),
            "claude-code-20250219,oauth-2025-04-20"
        );
    }
}

#[cfg(test)]
mod turn_start_anchor_tests {
    use super::*;
    use crate::shared::{ChatContentBlock, ChatMessage, MessageContent};

    fn marked(messages: &[ChatMessage]) -> Vec<usize> {
        build_api_messages_with_cache_control(messages, None, None)
            .iter()
            .enumerate()
            .filter(|(_, m)| match &m.content {
                ApiMessageContent::Blocks(blocks) => blocks.iter().any(|b| match b {
                    ApiContentBlock::Text { cache_control, .. }
                    | ApiContentBlock::Image { cache_control, .. }
                    | ApiContentBlock::ToolResult { cache_control, .. } => cache_control.is_some(),
                    _ => false,
                }),
                ApiMessageContent::Text(_) => false,
            })
            .map(|(i, _)| i)
            .collect()
    }

    fn tool_round(id: &str) -> [ChatMessage; 2] {
        [
            ChatMessage::assistant_blocks(vec![ChatContentBlock::ToolUse {
                id: id.to_string(),
                name: "bash".to_string(),
                input: serde_json::json!({}),
                id_origin: zdx_types::IdOrigin::default(),
                replay: None,
            }]),
            ChatMessage {
                role: "user".to_string(),
                phase: None,
                context: None,
                context_key: None,
                content: MessageContent::Blocks(vec![ChatContentBlock::ToolResult(
                    zdx_types::ToolResult {
                        tool_use_id: id.to_string(),
                        content: zdx_types::ToolResultContent::Text("ok".to_string()),
                        is_error: false,
                    },
                )]),
            },
        ]
    }

    #[test]
    fn first_request_has_no_anchor() {
        assert_eq!(marked(&[ChatMessage::user("one")]), vec![0]);
    }

    #[test]
    fn mid_turn_marks_the_current_turn_start() {
        let [a, r] = tool_round("t1");
        assert_eq!(marked(&[ChatMessage::user("one"), a, r]), vec![0, 2]);
    }

    #[test]
    fn turn_start_marks_the_previous_turn_start() {
        let [a, r] = tool_round("t1");
        let messages = [
            ChatMessage::user("one"),
            a,
            r,
            ChatMessage::assistant_text("done", None),
            ChatMessage::user("two"),
        ];
        assert_eq!(marked(&messages), vec![0, 4]);
    }

    #[test]
    fn a_steer_keeps_the_current_turn_start_marked() {
        let [a, r] = tool_round("t1");
        let messages = [
            ChatMessage::user("one"),
            a,
            r,
            ChatMessage::steer("also this"),
        ];
        assert_eq!(marked(&messages), vec![0, 3]);
    }
}

#[cfg(test)]
mod thinking_replay_tests {
    use super::*;
    use crate::shared::{
        ChatContentBlock, ChatMessage, ProviderError, ReasoningBlock, ReplayToken,
    };

    const ORIGIN: &str = "0000000000000001";

    fn reasoning(replay: Option<ReplayToken>) -> ChatMessage {
        ChatMessage::assistant_blocks(vec![
            ChatContentBlock::Reasoning(ReasoningBlock {
                text: Some("t".to_string()),
                replay,
            }),
            ChatContentBlock::Text {
                text: "a".to_string(),
                replay: None,
            },
        ])
    }

    fn signed(sig: &str, origin: &str) -> ChatMessage {
        reasoning(Some(ReplayToken::Anthropic {
            signature: sig.to_string(),
            origin: origin.to_string(),
        }))
    }

    /// Signatures (or `redacted`) of the thinking blocks a request sends.
    fn sent(messages: &[ChatMessage], origin: Option<&str>) -> Vec<String> {
        build_api_messages_with_cache_control(messages, None, origin)
            .iter()
            .flat_map(|m| match &m.content {
                ApiMessageContent::Blocks(blocks) => blocks
                    .iter()
                    .filter_map(|b| match b {
                        ApiContentBlock::Thinking { signature, .. } => Some(signature.clone()),
                        ApiContentBlock::RedactedThinking { .. } => Some("redacted".to_string()),
                        _ => None,
                    })
                    .collect(),
                ApiMessageContent::Text(_) => Vec::new(),
            })
            .collect()
    }

    fn turns(first: ChatMessage, second: ChatMessage) -> Vec<ChatMessage> {
        vec![
            ChatMessage::user("one"),
            first,
            ChatMessage::user("two"),
            second,
            ChatMessage::user("three"),
        ]
    }

    #[test]
    fn matching_origin_replays_earlier_turns_in_order() {
        let m = turns(signed("s1", ORIGIN), signed("s2", ORIGIN));
        assert_eq!(sent(&m, Some(ORIGIN)), vec!["s1", "s2"]);
        assert_eq!(replay_start(&m, ORIGIN), Some(0));
    }

    #[test]
    fn replay_off_sends_the_current_turn_only() {
        let m = turns(signed("s1", ORIGIN), signed("s2", ORIGIN));
        assert!(sent(&m, None).is_empty());
    }

    #[test]
    fn another_origin_ends_the_run_without_a_gap() {
        let m = turns(signed("s1", "other"), signed("s2", ORIGIN));
        assert_eq!(sent(&m, Some(ORIGIN)), vec!["s2"]);
        let m = turns(signed("s1", ORIGIN), signed("s2", "other"));
        assert!(sent(&m, Some(ORIGIN)).is_empty());
        assert_eq!(replay_start(&m, ORIGIN), None);
    }

    #[test]
    fn unstamped_unsigned_and_foreign_blocks_are_never_sent_back() {
        for foreign in [
            signed("s1", ""),
            signed("", ORIGIN),
            reasoning(None),
            reasoning(Some(ReplayToken::Gemini {
                signature: "g".to_string(),
                model: "m".to_string(),
            })),
        ] {
            let m = turns(signed("s0", ORIGIN), foreign);
            assert!(sent(&m, Some(ORIGIN)).is_empty());
        }
    }

    #[test]
    fn a_redacted_block_is_sent_and_starts_a_new_run() {
        let redacted = reasoning(Some(ReplayToken::AnthropicRedacted {
            data: "blob".to_string(),
        }));
        let m = vec![
            ChatMessage::user("one"),
            signed("s1", ORIGIN),
            ChatMessage::user("two"),
            redacted,
            ChatMessage::user("three"),
            signed("s3", ORIGIN),
            ChatMessage::user("four"),
        ];
        assert_eq!(sent(&m, Some(ORIGIN)), vec!["redacted", "s3"]);
    }

    #[test]
    fn an_unstamped_block_in_the_current_turn_stops_earlier_replay() {
        // After a rejected replay the retried response carries no origin.
        let mut m = turns(signed("s1", ORIGIN), signed("s2", ORIGIN));
        m.push(signed("retried", ""));
        assert_eq!(replay_start(&m, ORIGIN), None);
        assert_eq!(sent(&m, Some(ORIGIN)), vec!["retried"]);
    }

    #[test]
    fn the_first_turn_has_nothing_to_replay() {
        let m = [ChatMessage::user("one"), signed("s1", ORIGIN)];
        assert_eq!(replay_start(&m, ORIGIN), None);
    }

    #[test]
    fn origin_follows_route_model_system_and_tools() {
        use super::super::thinking_origin as origin;
        let tool = ToolDefinition {
            name: "bash".to_string(),
            description: "d".to_string(),
            input_schema: serde_json::json!({"type": "object"}),
        };
        let base = origin("claude-cli\0", "claude-opus-5-5", Some("s"), &[]);
        assert_eq!(
            base,
            origin("claude-cli\0", "claude-cli:claude-opus-5-5", Some("s"), &[])
        );
        for other in [
            origin("claude-cli\0work", "claude-opus-5-5", Some("s"), &[]),
            origin("anthropic\0u\0k", "claude-opus-5-5", Some("s"), &[]),
            origin("claude-cli\0", "claude-sonnet-5-5", Some("s"), &[]),
            origin("claude-cli\0", "claude-opus-5-5", Some("s2"), &[]),
            origin("claude-cli\0", "claude-opus-5-5", Some("s"), &[tool]),
        ] {
            assert_ne!(base, other);
        }
    }

    #[test]
    fn only_a_400_about_thinking_is_a_thinking_rejection() {
        let error = |status, message: &str| -> anyhow::Error {
            ProviderError::http_status(
                status,
                &serde_json::json!({
                    "type": "error",
                    "error": {"type": "invalid_request_error", "message": message},
                })
                .to_string(),
            )
            .into()
        };
        assert!(is_thinking_rejection(&error(
            400,
            "messages.1.content.0: thinking block is bound to a different conversation"
        )));
        assert!(!is_thinking_rejection(&error(400, "max_tokens: too large")));
        assert!(!is_thinking_rejection(&error(500, "thinking failed")));
        assert!(!is_thinking_rejection(&anyhow::anyhow!("thinking")));
    }
}
