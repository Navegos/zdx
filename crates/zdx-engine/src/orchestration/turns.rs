//! One turn of an ordinary or persistent-profile thread, in whichever
//! process runs it: the engine service ([`super::runtime`]) or
//! `zdx engine chat-turn` for a Go coordinator ([`super::child_turn`]). Also
//! what both open a thread with, and a persistent-profile turn's thread
//! controls ([`ThreadControlScope`]).

use std::path::{Path, PathBuf};
use std::sync::Arc;

use anyhow::{Context, Result, bail};
use tokio_util::sync::CancellationToken;

use super::prompt::{OrdinaryLayer, prepare_turn, turn_config};
use super::protocol::{ErrorCode, Route, Submit};
use super::thread_ops::{coded, validate_thread_id};
use super::updates::{InputImage, record_user_input};
use crate::config::{Config, TextVerbosity, paths};
use crate::core::agent::{
    self, AgentEventRx, AgentEventTx, AgentOptions, ToolConfig, ToolSelection, create_event_channel,
};
use crate::core::events::{AgentEvent, ErrorKind, ToolOutput, TurnStatus};
use crate::core::steer::SteerSource;
use crate::core::thread_lease::ThreadRunLease;
use crate::core::thread_persistence::{self, Thread};
use crate::core::workers::WorkerSnapshot;
use crate::subagents::{self, ORCHESTRATOR_SUBAGENT_NAME};
use crate::tools::ToolRegistry;

/// `activity_kind` of turns run here. The agent loop refuses turns on a
/// persistent-profile thread from any other run, so this service is the one
/// writer of those threads.
pub const ACTIVITY_KIND: &str = "orchestrator";
/// Surface and activity kind of an interactive terminal chat's turns
/// ([`Submit::chat`]).
pub const CHAT_ACTIVITY_KIND: &str = "chat";
/// Surface and activity kind of an editor agent panel's turns
/// ([`Submit::acp`]).
pub const ACP_ACTIVITY_KIND: &str = "acp";

/// The client an unrouted ordinary turn is for, from its submit
/// ([`Submit::chat`], [`Submit::acp`]); it picks the instruction layer and
/// the surface. A routed turn is the bot's whatever this says.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum OrdinaryClient {
    /// No interactive client: the non-interactive layer.
    #[default]
    Service,
    /// The terminal chat.
    Chat,
    /// An editor's agent panel.
    Acp,
}

impl OrdinaryClient {
    pub(super) fn of(submit: &Submit) -> Self {
        if submit.acp {
            Self::Acp
        } else if submit.chat {
            Self::Chat
        } else {
            Self::Service
        }
    }
}

/// Opens (or creates) an ordinary agent thread and returns its id. A new
/// thread is written with its root (and `model`), so it groups by project and
/// no submit of another kind can claim the id.
/// Opens an ordinary thread for a submit, creating it (with `model`) when
/// it does not exist.
///
/// # Errors
/// `conflict` for a persistent-profile thread or a lease another run
/// holds while it is created; `invalid` for a model on an existing thread
/// or an undefined mode.
pub fn open_ordinary_thread(
    thread_id: Option<&str>,
    root: &Path,
    model: Option<&str>,
) -> Result<String> {
    if let Some(id) = thread_id {
        validate_thread_id(id)?;
        if thread_persistence::thread_exists(id) {
            if let Some(profile) = thread_persistence::read_persistent_profile(id)? {
                return Err(coded(
                    ErrorCode::Conflict,
                    format!(
                        "thread '{id}' runs the '{profile}' persistent profile; submit it without `ordinary`"
                    ),
                ));
            }
            if model.is_some() {
                return Err(coded(
                    ErrorCode::Invalid,
                    format!("--model applies only when a thread is created; thread '{id}' exists"),
                ));
            }
            return Ok(id.to_string());
        }
    }
    if let Some(model) = model
        && crate::config::mode_ref_name(model).is_some()
    {
        let mut config = load_config(root)?;
        config.apply_model_selection(model)?;
    }
    let _lease = thread_id.map(lease_for_create).transpose()?;
    let mut thread = match thread_id {
        Some(id) => Thread::with_id(id.to_string())?,
        None => Thread::new_with_root(root)?,
    };
    thread.set_root_path(root)?;
    if let Some(model) = model {
        thread.set_model_override(Some(model.to_string()))?;
    }
    Ok(thread.id.clone())
}

/// Opens (or creates) a persistent-profile thread and returns its id.
/// Opens (or creates) a persistent-profile thread and returns its id: an
/// existing one must run `profile` (when given) and takes no `model`; a new
/// one is written with its root, its profile (default `orchestrator`), and
/// `model`. A Go coordinator opens its profile threads with this
/// (`zdx engine thread-op`).
///
/// # Errors
/// When the id is invalid, the thread is of another kind, or the profile
/// cannot run.
pub fn open_profile_thread(
    thread_id: Option<&str>,
    root: &Path,
    profile: Option<&str>,
    model: Option<&str>,
) -> Result<String> {
    if let Some(id) = thread_id {
        validate_thread_id(id)?;
        if thread_persistence::thread_exists(id) {
            let existing = thread_persistence::read_persistent_profile(id)?.ok_or_else(|| {
                coded(
                    ErrorCode::Conflict,
                    format!("thread '{id}' is not a persistent-profile (orchestrator) thread"),
                )
            })?;
            if let Some(requested) = profile
                && requested != existing
            {
                bail!("thread '{id}' runs profile '{existing}', not '{requested}'");
            }
            if model.is_some() {
                bail!("--model applies only when a thread is created; thread '{id}' exists");
            }
            return Ok(id.to_string());
        }
    }

    let profile = profile.unwrap_or(ORCHESTRATOR_SUBAGENT_NAME);
    // Fail before anything is written when the profile cannot run.
    subagents::load_persistent_profile(root, profile)?;
    if let Some(model) = model
        && crate::config::mode_ref_name(model).is_some()
    {
        // Refuse a mode the thread's root does not define before anything is
        // written, instead of failing every later turn.
        let mut config = load_config(root)?;
        config.apply_model_selection(model)?;
    }
    let _lease = thread_id.map(lease_for_create).transpose()?;
    let mut thread = match thread_id {
        Some(id) => Thread::with_id(id.to_string())?,
        None => Thread::new_with_root(root)?,
    };
    thread.set_persistent_profile(profile)?;
    thread.set_root_path(root)?;
    if let Some(model) = model {
        thread.set_model_override(Some(model.to_string()))?;
    }
    Ok(thread.id.clone())
}

/// The run lease while a new thread with a chosen id is created, so its
/// first write cannot interleave with another run creating it. `conflict`
/// when another holder has it.
pub(super) fn lease_for_create(thread_id: &str) -> Result<Option<ThreadRunLease>> {
    if ThreadRunLease::held_here(thread_id) {
        return Ok(None);
    }
    ThreadRunLease::try_acquire(thread_id)
        .map(Some)
        .map_err(|err| {
            if crate::core::thread_lease::is_busy(&err) {
                coded(ErrorCode::Conflict, err.to_string())
            } else {
                err
            }
        })
}

pub(super) fn load_config(root: &Path) -> Result<Config> {
    Config::load_layered(&paths::config_layer_paths_for(root)).context("load config")
}

pub(super) fn failed(message: String) -> AgentEvent {
    AgentEvent::TurnFinished {
        status: TurnStatus::Failed {
            kind: ErrorKind::Internal,
            message,
            details: None,
        },
        final_text: String::new(),
        messages: Vec::new(),
        prior_message_count: 0,
    }
}

/// One persistent-profile turn, in whichever process runs it: the engine
/// service itself, or `zdx engine chat-turn` for a Go coordinator
/// ([`super::child_turn`]), whose `registry` passes thread-control calls to
/// the coordinator.
pub struct ProfileTurn {
    pub thread_id: String,
    pub config_root: PathBuf,
    pub route: Option<Route>,
    pub text: String,
    pub images: Vec<InputImage>,
    pub events: AgentEventTx,
    pub cancel: CancellationToken,
    /// Builtins with the thread-control tools of the process that runs it.
    pub registry: ToolRegistry,
    /// The thread's workers as the service held them when the turn started.
    pub workers: Vec<WorkerSnapshot>,
    /// The thread controls the model is offered, when not every one of the
    /// profile's (a Go coordinator's).
    pub thread_controls: Option<Vec<String>>,
    pub steer: SteerSource,
    pub run_lease: Option<Arc<ThreadRunLease>>,
}

/// Prepares, runs, and persists one persistent-profile turn; resolves once
/// it is on disk.
pub async fn run_profile(turn: ProfileTurn) {
    let ProfileTurn {
        thread_id,
        config_root,
        route,
        text,
        images,
        events,
        cancel,
        registry,
        workers,
        thread_controls,
        steer,
        run_lease,
    } = turn;
    let prepared = match prepare_profile_turn(
        &thread_id,
        &config_root,
        route,
        text,
        &images,
        &workers,
        run_lease,
    ) {
        Ok(prepared) => prepared,
        Err(err) => {
            tracing::error!(thread = %thread_id, err = %format!("{err:#}"), "Failed to prepare orchestrator turn");
            let _ = events.send(Arc::new(failed(format!("{err:#}"))));
            return;
        }
    };
    let ReadyTurn {
        run_lease,
        config,
        run_root,
        system_prompt,
        mut tools,
        allowed_subagents,
        skill_scope,
        thread,
        messages,
    } = prepared;
    if let Some(served) = &thread_controls {
        // A thread control the coordinator does not serve is not offered.
        tools.retain(|tool| {
            !crate::tools::orchestrator::is_thread_control(tool)
                || served.iter().any(|name| name.eq_ignore_ascii_case(tool))
        });
    }

    let options = AgentOptions {
        conversation_id: None,
        root: run_root,
        tool_config: ToolConfig {
            registry,
            selection: ToolSelection::Explicit(tools),
            allowed_subagents,
            background_commands: true,
            skill_scope,
        },
        surface: Some(
            if route.is_some() {
                "telegram"
            } else {
                "orchestrator"
            }
            .to_string(),
        ),
        text_verbosity: route.map(|_| TextVerbosity::Low),
        service_tier: None,
        activity_kind: Some(ACTIVITY_KIND.to_string()),
        activity_parent_thread_id: None,
        activity_subagent_name: None,
        tool_timeout: None,
        steer: Some(steer),
        run_lease: Some(run_lease),
    };
    run_and_persist(
        &thread_id,
        thread,
        messages,
        &config,
        &options,
        Some(&system_prompt),
        events,
        cancel,
    )
    .await;
}

/// Runs the agent and resolves once every event of the turn is persisted.
#[allow(clippy::too_many_arguments)]
pub(super) async fn run_and_persist(
    thread_id: &str,
    thread: Thread,
    messages: Vec<crate::providers::ChatMessage>,
    config: &Config,
    options: &AgentOptions,
    system_prompt: Option<&str>,
    events: AgentEventTx,
    cancel: CancellationToken,
) {
    let (agent_tx, agent_rx) = create_event_channel();
    let (persist_tx, persist_rx): (AgentEventTx, AgentEventRx) = create_event_channel();
    let broadcaster = agent::spawn_broadcaster(agent_rx, vec![events, persist_tx]);
    let persist = thread_persistence::spawn_thread_persist_task(thread, persist_rx);
    let _ = agent::run_turn_with_cancel(
        messages,
        config,
        options,
        system_prompt,
        Some(thread_id),
        agent_tx,
        Some(cancel),
    )
    .await;
    let _ = broadcaster.await;
    if let Err(err) = persist.await {
        tracing::warn!(thread = %thread_id, %err, "Thread persistence task failed");
    }
}

/// One ordinary turn, in whichever process runs it: the engine service
/// itself, or `zdx engine chat-turn` for a Go coordinator
/// ([`super::child_turn`]).
pub struct OrdinaryTurn {
    pub thread_id: String,
    pub client: OrdinaryClient,
    pub rerun: bool,
    pub config_root: PathBuf,
    pub route: Option<Route>,
    pub text: String,
    pub images: Vec<InputImage>,
    /// Agent events of the turn, the last one `TurnFinished`; the turn is
    /// on disk once this returns.
    pub events: AgentEventTx,
    pub cancel: CancellationToken,
    pub steer: SteerSource,
    pub run_lease: Option<Arc<ThreadRunLease>>,
}

/// Prepares, runs, and persists one ordinary turn; resolves once it is on
/// disk.
pub async fn run_ordinary(turn: OrdinaryTurn) {
    let OrdinaryTurn {
        thread_id,
        client,
        rerun,
        config_root,
        route,
        text,
        images,
        events,
        cancel,
        steer,
        run_lease,
    } = turn;
    let input = (!rerun).then_some((text, images.as_slice()));
    let layer = ordinary_layer(route.is_some(), client);
    let prepared = match prepare_ordinary_turn(&thread_id, &config_root, layer, input, run_lease) {
        Ok(prepared) => prepared,
        Err(err) => {
            tracing::error!(thread = %thread_id, err = %format!("{err:#}"), "Failed to prepare ordinary turn");
            let _ = events.send(Arc::new(failed(format!("{err:#}"))));
            return;
        }
    };
    // Routed turns are the bot's topics and keep its surface and activity
    // kind, chat and editor turns their client's; others run as this
    // service's.
    let surface = match layer {
        OrdinaryLayer::Telegram => "telegram",
        OrdinaryLayer::Chat => CHAT_ACTIVITY_KIND,
        OrdinaryLayer::Acp => ACP_ACTIVITY_KIND,
        OrdinaryLayer::Exec => ACTIVITY_KIND,
    };
    let options = AgentOptions {
        conversation_id: None,
        root: prepared.run_root,
        tool_config: ToolConfig::new(ToolRegistry::builtins(), ToolSelection::default()),
        surface: Some(surface.to_string()),
        text_verbosity: route.map(|_| TextVerbosity::Low),
        service_tier: None,
        activity_kind: Some(surface.to_string()),
        activity_parent_thread_id: None,
        activity_subagent_name: None,
        tool_timeout: None,
        steer: Some(steer),
        run_lease: Some(prepared.run_lease),
    };
    run_and_persist(
        &thread_id,
        prepared.thread,
        prepared.messages,
        &prepared.config,
        &options,
        prepared.system_prompt.as_deref(),
        events,
        cancel,
    )
    .await;
}

pub(super) fn ordinary_layer(routed: bool, client: OrdinaryClient) -> OrdinaryLayer {
    match (routed, client) {
        (true, _) => OrdinaryLayer::Telegram,
        (false, OrdinaryClient::Chat) => OrdinaryLayer::Chat,
        (false, OrdinaryClient::Acp) => OrdinaryLayer::Acp,
        (false, OrdinaryClient::Service) => OrdinaryLayer::Exec,
    }
}

pub(super) struct ReadyOrdinaryTurn {
    run_lease: Arc<ThreadRunLease>,
    config: Config,
    run_root: PathBuf,
    system_prompt: Option<String>,
    thread: Thread,
    messages: Vec<crate::providers::ChatMessage>,
}

/// `input` is the user message to record; `None` reruns the persisted
/// history (the last message stays the one answered).
pub(super) fn prepare_ordinary_turn(
    thread_id: &str,
    config_root: &Path,
    layer: OrdinaryLayer,
    input: Option<(String, &[InputImage])>,
    run_lease: Option<Arc<ThreadRunLease>>,
) -> Result<ReadyOrdinaryTurn> {
    let run_lease = lease_for_turn(thread_id, run_lease)?;
    let replay = thread_persistence::load_thread_replay(thread_id).context("load thread")?;
    let mut thread = Thread::with_id(thread_id.to_string()).context("open thread")?;
    let mut messages = replay.messages;
    let stored_root = thread_persistence::read_thread_root_path(thread_id)?.map(PathBuf::from);
    let run_root = stored_root
        .clone()
        .unwrap_or_else(|| config_root.to_path_buf());

    let prepared = (|| {
        if let Some(profile) = thread_persistence::read_persistent_profile(thread_id)? {
            bail!(
                "thread '{thread_id}' runs the '{profile}' persistent profile, not as an ordinary thread"
            );
        }
        let mut config = load_config(config_root)?;
        // A thread stored in another project than the submitting root keeps
        // the modes of the root it runs in.
        if stored_root.is_some() {
            config.use_modes_of(config_root, &run_root)?;
        }
        config
            .apply_thread_model_override(
                thread_persistence::read_thread_model_override(thread_id)?.as_deref(),
                thread_persistence::read_thread_thinking_override(thread_id)?,
            )
            .context("This topic's model selection cannot run; pick another with /model")?;
        // Tools get the run's ZDX_* values from their context; never the
        // process environment, which concurrent turns share.
        let _ = crate::skills::ensure_bundled_skills_materialized();
        let prompt = super::prompt::prepare_ordinary_turn(&config, &run_root, layer)?;
        Ok((config, prompt))
    })();
    if stored_root.is_none() {
        thread.set_root_path(&run_root)?;
    }
    // Recorded even when preparation failed, next to the error.
    if let Some((text, images)) = input {
        record_user_input(
            &mut thread,
            &mut messages,
            text,
            images,
            prepared
                .as_ref()
                .ok()
                .and_then(|(_, prompt)| prompt.runtime_context.as_ref()),
            replay.trailing_note.as_deref(),
            None,
        )?;
    }
    if let Err(err) = &prepared {
        record_failure(&mut thread, err);
    }
    let (config, prompt) = prepared?;
    Ok(ReadyOrdinaryTurn {
        run_lease,
        config,
        run_root,
        system_prompt: prompt.system_prompt,
        thread,
        messages,
    })
}

/// Saves why a turn that could not start failed, as the agent's own
/// failures are saved (a `turn_failed` notice).
pub(super) fn record_failure(thread: &mut Thread, err: &anyhow::Error) {
    let notice = thread_persistence::ThreadEvent::turn_failed(&format!("{err:#}"));
    if let Err(write_err) = thread.append(&notice) {
        tracing::warn!(thread = %thread.id, err = %format!("{write_err:#}"), "Failed to save the turn failure");
    }
}

/// The drain's lease for this thread, else a lease of the turn's own: this
/// service's turn is the thread's only writer from before the user message
/// is recorded until the turn is persisted.
pub(super) fn lease_for_turn(
    thread_id: &str,
    held: Option<Arc<ThreadRunLease>>,
) -> Result<Arc<ThreadRunLease>> {
    match held.filter(|lease| lease.thread_id() == thread_id) {
        Some(lease) => Ok(lease),
        None => Ok(Arc::new(ThreadRunLease::try_acquire(thread_id)?)),
    }
}

pub(super) struct ReadyTurn {
    run_lease: Arc<ThreadRunLease>,
    config: Config,
    run_root: PathBuf,
    system_prompt: String,
    tools: Vec<String>,
    allowed_subagents: Option<Vec<String>>,
    skill_scope: crate::skills::SkillScope,
    thread: Thread,
    pub(super) messages: Vec<crate::providers::ChatMessage>,
}

/// A persistent-profile turn's config and profile, as the turn loads them.
pub(super) fn profile_turn_config(
    thread_id: &str,
    config_root: &Path,
    run_root: &Path,
) -> Result<(Config, subagents::SubagentDefinition)> {
    let profile = thread_persistence::read_persistent_profile(thread_id)?
        .context("thread has no persistent profile")?;
    let definition = subagents::load_persistent_profile(run_root, &profile)?;
    // Modes mean what the thread's own run root defines, whichever root
    // submitted this turn.
    let mut config = load_config(config_root)?;
    config.use_modes_of(config_root, run_root)?;
    let config = turn_config(
        config,
        &definition,
        thread_persistence::read_thread_model_override(thread_id)?.as_deref(),
        thread_persistence::read_thread_thinking_override(thread_id)?,
    )?;
    Ok((config, definition))
}

/// What a persistent-profile turn the service runs in a child may do with
/// the service's workers: the thread-control tools of its profile, as its
/// thread, with the turn's config. Everything comes from the service's own
/// view of the thread, never from the child.
pub struct ThreadControlScope {
    pub thread_id: String,
    pub allowed: Vec<String>,
    pub ctx: crate::tools::ToolContext,
}

impl ThreadControlScope {
    /// The scope of `thread_id`'s persistent-profile turn.
    ///
    /// # Errors
    /// When the thread's profile or config cannot be loaded.
    pub fn load(thread_id: &str, config_root: &Path) -> Result<Self> {
        let run_root = thread_persistence::read_thread_root_path(thread_id)?
            .map_or_else(|| config_root.to_path_buf(), PathBuf::from);
        let (config, definition) = profile_turn_config(thread_id, config_root, &run_root)?;
        let ctx = crate::tools::ToolContext::new(run_root.canonicalize().unwrap_or(run_root), None)
            .with_current_thread_id(Some(thread_id))
            .with_config(&config);
        Ok(Self {
            thread_id: thread_id.to_string(),
            allowed: definition.tools.unwrap_or_default(),
            ctx,
        })
    }

    /// Whether the thread's profile has `tool`.
    #[must_use]
    pub fn allows(&self, tool: &str) -> bool {
        self.allowed
            .iter()
            .any(|name| name.eq_ignore_ascii_case(tool))
    }

    /// Runs `tool` for this scope's thread with a coordinator's `control`
    /// (only the tools it serves), or refuses it when it is not a
    /// thread-control tool of the profile.
    pub async fn call_control(
        &self,
        control: Arc<dyn crate::tools::orchestrator::WorkerControl>,
        tool: &str,
        input: &serde_json::Value,
    ) -> ToolOutput {
        if !self.allows(tool) || !crate::tools::orchestrator::is_thread_control(tool) {
            return ToolOutput::failure(
                "tool_not_allowed",
                format!(
                    "`{tool}` is not a thread-control tool of thread '{}'",
                    self.thread_id
                ),
                None,
            );
        }
        crate::tools::orchestrator::run_with_control(control, tool, input, &self.ctx).await
    }
}

pub(super) fn prepare_profile_turn(
    thread_id: &str,
    config_root: &Path,
    route: Option<Route>,
    text: String,
    images: &[InputImage],
    workers: &[WorkerSnapshot],
    run_lease: Option<Arc<ThreadRunLease>>,
) -> Result<ReadyTurn> {
    let run_lease = lease_for_turn(thread_id, run_lease)?;
    let replay = thread_persistence::load_thread_replay(thread_id).context("load thread")?;
    let mut thread = Thread::with_id(thread_id.to_string()).context("open thread")?;
    let mut messages = replay.messages;
    let stored_root = thread_persistence::read_thread_root_path(thread_id)?.map(PathBuf::from);
    let run_root = stored_root
        .clone()
        .unwrap_or_else(|| config_root.to_path_buf());

    let prepared = (|| {
        let (config, definition) = profile_turn_config(thread_id, config_root, &run_root)?;
        // Tools get the run's ZDX_* values from their context; never the
        // process environment, which concurrent turns share.
        let _ = crate::skills::ensure_bundled_skills_materialized();
        prepare_turn(&config, &run_root, &definition, route)
    })();
    if stored_root.is_none() {
        thread.set_root_path(&run_root)?;
    }
    // A turn that can start workers sees their live status with its input,
    // so it never answers from an older tool result. The note is saved with
    // the message: later turns send the same bytes, so the provider's prompt
    // cache still matches this turn's prefix.
    let live_workers = prepared
        .as_ref()
        .ok()
        .filter(|prepared| {
            prepared
                .tools
                .iter()
                .any(|tool| tool.eq_ignore_ascii_case("create_thread"))
        })
        .map(|_| {
            super::prompt::live_workers_note(
                workers,
                |id| thread_persistence::read_thread_title(id).ok().flatten(),
                &chrono::Utc::now().format("%Y-%m-%dT%H:%M:%SZ").to_string(),
            )
        });
    // The input is recorded even when preparation failed, so the message is
    // in the transcript next to the error.
    record_user_input(
        &mut thread,
        &mut messages,
        text,
        images,
        prepared
            .as_ref()
            .ok()
            .and_then(|prepared| prepared.runtime_context.as_ref()),
        replay.trailing_note.as_deref(),
        live_workers.as_deref(),
    )?;
    if let Err(err) = &prepared {
        record_failure(&mut thread, err);
    }
    let prepared = prepared?;
    Ok(ReadyTurn {
        run_lease,
        config: prepared.config,
        run_root,
        system_prompt: prepared.system_prompt,
        tools: prepared.tools,
        allowed_subagents: prepared.allowed_subagents,
        skill_scope: prepared.skill_scope,
        thread,
        messages,
    })
}
