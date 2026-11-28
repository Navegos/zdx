//! The operations a Go coordinator (`zdx-go coordinator serve`) asks the
//! Rust runner for, through `zdx engine thread-op`, for persistent-profile
//! (orchestrator) threads: open one, run one of its thread controls against
//! the coordinator's workers, and write a worker's `[worker update]` text.
//! The coordinator owns the workers (their queue and processes); Rust keeps
//! every thread write and the tools' own rules (SPEC §18 Go coordinator).

use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};

use anyhow::{Context, Result, ensure};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

use super::protocol::ErrorCode;
use super::thread_ops::coded;
use crate::config::ThinkingLevel;
use crate::core::workers::{CompletionEvent, QueuedPrompt, WorkerSnapshot, WorkerStatus};
use crate::tools::orchestrator::WorkerControl;

/// A request line only a coordinator sends.
#[derive(Debug, Deserialize)]
#[serde(tag = "op")]
enum CoordinatorOp {
    /// Opens (or creates) a persistent-profile thread.
    #[serde(rename = "coordinator_open_profile_thread")]
    OpenProfileThread {
        thread_id: String,
        root: PathBuf,
        #[serde(default)]
        profile: Option<String>,
    },
    /// Runs one thread control of `owner_thread_id`'s profile turn, with the
    /// coordinator's workers of that thread as they are now. A worker it
    /// creates is written (its thread), and returned for the coordinator to
    /// run as `created`.
    #[serde(rename = "coordinator_thread_control")]
    ThreadControl {
        owner_thread_id: String,
        config_root: PathBuf,
        tool: String,
        input: Value,
        #[serde(default)]
        workers: Vec<WorkerSnapshot>,
        /// The id the coordinator gives a created worker's first prompt.
        next_prompt_id: u64,
    },
    /// The `[worker update]` text of a finished worker prompt.
    #[serde(rename = "coordinator_worker_update")]
    WorkerUpdate {
        event: CompletionEvent,
        config_root: PathBuf,
    },
}

/// A worker a thread control created, for the coordinator to run: its
/// first prompt (as the worker gets it) and the `-m` it runs with.
#[derive(Debug, Clone, Serialize)]
struct CreatedWorker {
    thread_id: String,
    owner_thread_id: String,
    root: PathBuf,
    prompt: String,
    prompt_id: u64,
    exec_model: Option<String>,
}

/// The answer to a coordinator's request line, or `None` when the line is
/// not one (the caller then reads it as an engine-service request).
pub async fn answer(line: &str) -> Option<Value> {
    let op = serde_json::from_str::<CoordinatorOp>(line).ok()?;
    Some(match run(op).await {
        Ok(reply) => reply,
        Err(err) => json!({
            "reply": "error",
            "message": format!("{err:#}"),
            "code": super::thread_ops::error_code(&err),
        }),
    })
}

async fn run(op: CoordinatorOp) -> Result<Value> {
    match op {
        CoordinatorOp::OpenProfileThread {
            thread_id,
            root,
            profile,
        } => {
            let root = root
                .canonicalize()
                .with_context(|| format!("project root does not exist: {}", root.display()))?;
            let id = tokio::task::spawn_blocking(move || {
                super::runtime::open_profile_thread(
                    Some(&thread_id),
                    &root,
                    profile.as_deref(),
                    None,
                )
            })
            .await
            .context("open the thread")??;
            Ok(json!({"reply": "thread_opened", "thread_id": id}))
        }
        CoordinatorOp::ThreadControl {
            owner_thread_id,
            config_root,
            tool,
            input,
            workers,
            next_prompt_id,
        } => {
            let scope = super::runtime::ThreadControlScope::load(&owner_thread_id, &config_root)?;
            let planned = Arc::new(PlannedWorkers {
                workers: workers
                    .into_iter()
                    .filter(|worker| worker.owner_thread_id == owner_thread_id)
                    .collect(),
                next_prompt_id,
                created: Mutex::new(None),
            });
            let control: Arc<dyn WorkerControl> = Arc::<PlannedWorkers>::clone(&planned);
            let output = scope.call_control(control, &tool, &input).await;
            let created = planned.created();
            Ok(json!({"reply": "thread_control", "output": output, "created": created}))
        }
        CoordinatorOp::WorkerUpdate { event, config_root } => {
            let config = crate::config::Config::load_layered(
                &crate::config::paths::config_layer_paths_for(&config_root),
            )
            .ok();
            let context = crate::tools::orchestrator::thread_context_json(
                &event.worker_thread_id,
                config.as_ref(),
            );
            Ok(
                json!({"reply": "text", "text": super::updates::worker_update_prompt(&event, &context)}),
            )
        }
    }
}

/// A coordinator's workers of one orchestrator thread, as it described
/// them, for one thread-control call.
struct PlannedWorkers {
    workers: Vec<WorkerSnapshot>,
    next_prompt_id: u64,
    created: Mutex<Option<CreatedWorker>>,
}

impl PlannedWorkers {
    fn created(&self) -> Option<CreatedWorker> {
        self.created
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .clone()
    }

    /// A created worker as the coordinator will hold it: queued, its first
    /// prompt waiting.
    fn queued(created: &CreatedWorker) -> WorkerSnapshot {
        WorkerSnapshot {
            thread_id: created.thread_id.clone(),
            owner_thread_id: created.owner_thread_id.clone(),
            root: created.root.clone(),
            status: WorkerStatus::Queued,
            queue_depth: 1,
            queue: vec![QueuedPrompt {
                id: created.prompt_id,
                text: created.prompt.clone(),
                requester_thread_id: created.owner_thread_id.clone(),
                steer_id: None,
            }],
            latest_final_text: None,
            last_error: None,
            mirror_url: None,
            mirror: None,
            current_tool: None,
            current_tool_input: None,
            seconds_since_last_activity: None,
            turn_elapsed_seconds: None,
            steers: Vec::new(),
        }
    }
}

impl WorkerControl for PlannedWorkers {
    fn create_worker(
        &self,
        owner_thread_id: &str,
        root: &Path,
        prompt: &str,
        title: Option<&str>,
        model: Option<String>,
        thinking_level: Option<ThinkingLevel>,
    ) -> Result<String> {
        ensure!(!prompt.trim().is_empty(), "Worker prompt cannot be empty");
        let mut created = self
            .created
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if created.is_some() {
            return Err(coded(
                ErrorCode::Invalid,
                "one thread control creates one worker",
            ));
        }
        // A coordinator runs local workers: the root is a directory here.
        let root = root
            .canonicalize()
            .with_context(|| format!("Project root does not exist: {}", root.display()))?;
        ensure!(
            root.is_dir(),
            "Project root is not a directory: {}",
            root.display()
        );
        let thread_id = crate::core::workers::write_worker_thread(
            owner_thread_id,
            &root,
            title,
            model.as_deref(),
            thinking_level,
        )?;
        let exec_model = model.map(|model| {
            thinking_level.map_or_else(
                || model.clone(),
                |level| crate::models::format_model_thinking(&model, level),
            )
        });
        *created = Some(CreatedWorker {
            thread_id: thread_id.clone(),
            owner_thread_id: owner_thread_id.to_string(),
            root,
            prompt: prompt.to_string(),
            prompt_id: self.next_prompt_id,
            exec_model,
        });
        Ok(thread_id)
    }

    fn snapshot(&self, worker_thread_id: &str) -> Option<WorkerSnapshot> {
        if let Some(created) = self.created().filter(|c| c.thread_id == worker_thread_id) {
            return Some(Self::queued(&created));
        }
        self.workers
            .iter()
            .find(|worker| worker.thread_id == worker_thread_id)
            .cloned()
    }

    fn list_for_owner(&self, owner_thread_id: &str) -> Vec<WorkerSnapshot> {
        let mut out: Vec<WorkerSnapshot> = self
            .workers
            .iter()
            .filter(|worker| worker.owner_thread_id == owner_thread_id)
            .cloned()
            .collect();
        out.extend(self.created().as_ref().map(Self::queued));
        out
    }
}
