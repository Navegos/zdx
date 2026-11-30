//! Prompt helpers over the registered assets (`crate::assets`).

use crate::assets::bundled;

/// Returns the canonical identity prompt without leading/trailing whitespace.
#[must_use]
pub fn identity_prompt() -> &'static str {
    bundled().identity_prompt_template.trim()
}

/// Returns the built-in default system prompt template body.
#[must_use]
pub fn default_system_prompt_template() -> &'static str {
    bundled().system_prompt_template.trim()
}
