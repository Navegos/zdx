//! Memory search tool.
//!
//! Keyword search over the user's notes (default) or older thread content,
//! fully local; explicit vector search over notes only.

use serde::Deserialize;
use serde_json::{Value, json};

use super::{ToolContext, ToolDefinition};
use crate::core::events::ToolOutput;
use crate::core::native_memory::{
    self, MemorySearchStrategy, MemorySource, NativeMemorySearchOptions,
};

const DEFAULT_LIMIT: usize = 10;

/// Input fields that were removed. A call that still sends one fails with
/// this guidance instead of silently changing meaning.
const RETIRED_FIELDS: &[(&str, &str)] = &[
    (
        "intent",
        "`intent` was removed from Memory_Search; put the disambiguating words in `query`",
    ),
    (
        "candidate_limit",
        "`candidate_limit` was removed from Memory_Search together with hybrid search; use `limit`",
    ),
];

/// Returns the tool definition for the `memory_search` tool.
pub fn definition() -> ToolDefinition {
    ToolDefinition {
        name: "Memory_Search".to_string(),
        description: "Keyword search of the user's saved notes (Second Brain), fully local. Only `query` is required. Each hit returns the note's canonical `path`; `Read` the best 1-3 before rephrasing the query. Set `source: \"thread\"` to keyword-search older conversation transcripts; those hits carry a `thread_id` for `Read_Thread`. For recent conversations, date filters, or listing threads use Thread_Search, and when the thread_id is known call Read_Thread directly. `strategy: \"vector\"` is semantic search over notes only: it sends the query text to the configured embedding provider, needs every note embedded, and fails with guidance instead of falling back to keyword search."
            .to_string(),
        input_schema: json!({
            "type": "object",
            "properties": {
                "query": {
                    "type": "string",
                    "description": "Words to find: names, project terms, decisions, URLs, paths, commands, errors, or distinctive phrases"
                },
                "limit": {
                    "type": "integer",
                    "description": "Maximum number of results (default: 10). Prefer 5-10.",
                    "default": 10,
                    "minimum": 1
                },
                "source": {
                    "type": "string",
                    "description": "`note` (default): the user's notes. `thread`: keyword search of older conversation transcripts.",
                    "enum": ["note", "thread"],
                    "default": "note"
                },
                "strategy": {
                    "type": "string",
                    "description": "`keyword` (default): fully local. `vector`: semantic search over notes only; sends the query text to the configured embedding provider.",
                    "enum": ["keyword", "vector"],
                    "default": "keyword"
                }
            },
            "required": ["query"],
            "additionalProperties": false
        }),
    }
}

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct MemorySearchInput {
    query: String,
    #[serde(
        default,
        deserialize_with = "super::thread_search::deserialize_optional_usize"
    )]
    limit: Option<usize>,
    #[serde(default)]
    strategy: Option<MemorySearchStrategy>,
    #[serde(default)]
    source: Option<MemorySource>,
}

/// Rejects removed fields and values with a message that says what to use.
fn retired_input(input: &Value) -> Option<&'static str> {
    let object = input.as_object()?;
    if let Some((_, message)) = RETIRED_FIELDS
        .iter()
        .find(|(field, _)| object.contains_key(*field))
    {
        return Some(message);
    }
    (object.get("strategy").and_then(Value::as_str) == Some("hybrid")).then_some(
        "strategy `hybrid` was removed from Memory_Search; use the default keyword search, or `vector` for notes",
    )
}

/// Executes the memory search tool.
///
/// Keyword searches stay fully local. Vector searches load the layered config
/// for the embedding profile and embed only the query text: agent calls can
/// never trigger corpus embedding, and a failed vector search never falls
/// back to keyword.
pub async fn execute(input: &Value, ctx: &ToolContext) -> ToolOutput {
    if let Some(message) = retired_input(input) {
        return ToolOutput::failure("invalid_input", message, None);
    }
    let input: MemorySearchInput = match serde_json::from_value(input.clone()) {
        Ok(i) => i,
        Err(e) => {
            return ToolOutput::failure(
                "invalid_input",
                "Invalid input for memory_search tool",
                Some(format!("Parse error: {e}")),
            );
        }
    };

    let query = input.query.trim().to_string();
    if query.is_empty() {
        return ToolOutput::failure("invalid_input", "query cannot be empty", None);
    }

    let options = NativeMemorySearchOptions {
        query,
        limit: input.limit.unwrap_or(DEFAULT_LIMIT).max(1),
        strategy: input.strategy.unwrap_or_default(),
        source: input.source.unwrap_or(MemorySource::Note),
        exclude_thread_id: ctx.current_thread_id.clone(),
    };

    let result = match options.strategy {
        MemorySearchStrategy::Vector => {
            let memory_config = match crate::config::Config::load() {
                Ok(config) => config.memory,
                Err(err) => {
                    return ToolOutput::failure(
                        "search_failed",
                        "Failed to load config for vector memory search",
                        Some(err.to_string()),
                    );
                }
            };
            native_memory::search_memory_with_config(&memory_config, &options).await
        }
        MemorySearchStrategy::Keyword => native_memory::search_memory(&options),
    };

    match result {
        Ok(output) => ToolOutput::success(json!(output)),
        Err(err) => ToolOutput::failure(
            "search_failed",
            "Failed to search native memory",
            Some(format!("{err:#}")),
        ),
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn test_definition_schema() {
        let def = definition();
        assert_eq!(def.name, "Memory_Search");
        assert!(def.description.contains("`path`"));
        assert!(def.description.contains("Thread_Search"));
        assert!(def.description.contains("Read_Thread directly"));
        for retired in ["hybrid", "intent", "candidate_limit"] {
            assert!(!def.description.contains(retired), "{retired}");
            assert!(!def.input_schema.to_string().contains(retired), "{retired}");
        }
        let schema = &def.input_schema;
        assert_eq!(schema["required"], json!(["query"]));
        assert_eq!(
            schema["properties"]["source"]["enum"],
            json!(["note", "thread"])
        );
        assert_eq!(schema["properties"]["source"]["default"], "note");
        assert_eq!(
            schema["properties"]["strategy"]["enum"],
            json!(["keyword", "vector"])
        );
        assert_eq!(schema["additionalProperties"], false);
    }

    async fn error_of(input: Value) -> Value {
        let ctx = ToolContext::new(std::path::PathBuf::from("."), None);
        let output = execute(&input, &ctx).await;
        assert!(!output.is_ok(), "{input}");
        serde_json::to_value(output).unwrap()["error"].clone()
    }

    #[tokio::test]
    async fn test_rejects_empty_query() {
        let error = error_of(json!({ "query": "  " })).await;
        assert_eq!(error["code"], "invalid_input");
        assert_eq!(error["message"], "query cannot be empty");
    }

    #[tokio::test]
    async fn test_rejects_retired_fields_and_hybrid_before_searching() {
        let intent = error_of(json!({ "query": "solar", "intent": "" })).await;
        assert_eq!(intent["code"], "invalid_input");
        assert!(
            intent["message"]
                .as_str()
                .unwrap()
                .contains("`intent` was removed")
        );

        let candidates = error_of(json!({ "query": "solar", "candidate_limit": 5 })).await;
        assert!(
            candidates["message"]
                .as_str()
                .unwrap()
                .contains("`candidate_limit` was removed")
        );

        let hybrid = error_of(json!({ "query": "solar", "strategy": "hybrid" })).await;
        assert!(
            hybrid["message"]
                .as_str()
                .unwrap()
                .contains("`hybrid` was removed")
        );

        let unknown = error_of(json!({ "query": "solar", "folder": "Work" })).await;
        assert_eq!(unknown["code"], "invalid_input");
        assert!(unknown["details"].as_str().unwrap().contains("folder"));
    }

    #[tokio::test]
    async fn test_vector_thread_search_is_rejected_before_any_provider_call() {
        let _home = crate::test_support::temp_zdx_home();
        let error =
            error_of(json!({ "query": "solar", "source": "thread", "strategy": "vector" })).await;
        assert_eq!(error["code"], "search_failed");
        assert!(
            error["details"]
                .as_str()
                .unwrap()
                .contains("vector search covers notes only")
        );
    }
}
