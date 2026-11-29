//! Anthropic Claude API providers (API key + Claude CLI OAuth).
//!
//! # Prompt Caching Strategy
//!
//! Anthropic allows up to 4 cache breakpoints per request. Each breakpoint caches
//! everything from the START of the request up to that marker (prefix caching).
//! Minimum cache size is 1,024 tokens.
//!
//! We use 2 breakpoints:
//! - **BP1 (last system block)**: Caches system prompt + AGENTS.md context.
//!   Reused across threads with the same config.
//! - **BP2 (last user message)**: Caches thread history.
//!   Reused within the same thread for subsequent turns.
//!
//! This ensures the large system prompt is cached even for short conversations,
//! and provides cross-thread cache hits when starting new conversations.

pub mod api;
pub mod cli;
mod shared;
mod sse;
pub(crate) mod types;

pub use api::{AnthropicClient, AnthropicConfig};
pub use cli::{ClaudeCliClient, ClaudeCliConfig};
pub use types::EffortLevel;

/// Replay origin of a request on a route that sends earlier turns' thinking
/// back: a fingerprint of the route identity (route plus account or
/// credential, see the callers), the model, the system prompt, and the tool
/// definitions. A thinking block is readable only where it was produced and
/// is checked against what came before it, so a block goes back on a later
/// turn only when its stamped origin equals the request's
/// (`shared::replay_start`).
#[must_use]
pub(crate) fn thinking_origin(
    route_identity: &str,
    model: &str,
    system: Option<&str>,
    tools: &[zdx_types::ToolDefinition],
) -> String {
    use std::fmt::Write as _;

    use sha2::{Digest, Sha256};

    let mut hasher = Sha256::new();
    for part in [
        route_identity.as_bytes(),
        shared::normalize_model_id(model).as_bytes(),
        system.unwrap_or("").as_bytes(),
    ] {
        hasher.update(part);
        hasher.update(b"\0");
    }
    hasher.update(serde_json::to_vec(tools).unwrap_or_default());
    let mut origin = String::with_capacity(16);
    for byte in &hasher.finalize()[..8] {
        let _ = write!(origin, "{byte:02x}");
    }
    origin
}
