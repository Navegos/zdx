//! Native memory index over exported threads and Notes Markdown.
//!
//! Canonical sources stay on disk. This module owns only derived `SQLite` state
//! under `$ZDX_HOME/cache/memory.sqlite`.

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::fs;
use std::path::{Component, Path, PathBuf};
use std::time::{Duration, SystemTime};

use anyhow::{Context, Result, bail};
use chrono::{DateTime, SecondsFormat, Utc};
use ignore::WalkBuilder;
use rusqlite::{Connection, OptionalExtension, params};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

use crate::config::{self, MemoryConfig};
use crate::core::thread_export::{self, ThreadExportOptions};
use crate::core::{fts_query, recency, thread_index};

const SCHEMA_VERSION: &str = "2";
const DOCID_VERSION: &str = "v1";
const CHUNKER_VERSION: &str = "md-lines-v1";
const EXPORT_FORMAT_VERSION: &str = "thread-md-v1";
const MAX_CHUNK_BYTES: usize = 3_500;
const LOCK_STALE_AFTER: Duration = Duration::from_mins(30);
/// Sources the index no longer has. Their rows are removed on the next index
/// run, and configs that still list them keep working.
const RETIRED_SOURCES: &[&str] = &["calendar"];

const CREATE_META_SQL: &str = "\
CREATE TABLE IF NOT EXISTS cache_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS source_issue (
    source TEXT NOT NULL,
    relative_path TEXT NOT NULL,
    state TEXT NOT NULL,
    reason TEXT NOT NULL,
    first_seen_at TEXT NOT NULL,
    last_seen_at TEXT NOT NULL,
    PRIMARY KEY (source, relative_path)
);";

const CREATE_DATA_SQL: &str = "\
CREATE TABLE IF NOT EXISTS document (
    docid TEXT PRIMARY KEY,
    source TEXT NOT NULL,
    file TEXT NOT NULL,
    relative_path TEXT NOT NULL,
    title TEXT,
    content TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    source_mtime_ns INTEGER NOT NULL,
    source_size INTEGER NOT NULL,
    root_id TEXT NOT NULL,
    generation INTEGER NOT NULL,
    indexed_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_document_source ON document(source);
CREATE TABLE IF NOT EXISTS chunk (
    chunk_id TEXT PRIMARY KEY,
    docid TEXT NOT NULL,
    source TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    text TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    FOREIGN KEY(docid) REFERENCES document(docid) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_chunk_docid ON chunk(docid);
CREATE VIRTUAL TABLE IF NOT EXISTS chunk_fts USING fts5(
    chunk_id UNINDEXED,
    docid UNINDEXED,
    source UNINDEXED,
    title,
    path,
    text,
    tokenize = 'unicode61'
);
CREATE TABLE IF NOT EXISTS embedding_vector (
    input_hash TEXT NOT NULL,
    profile_fingerprint TEXT NOT NULL,
    dims INTEGER NOT NULL,
    vector BLOB NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (input_hash, profile_fingerprint)
);
CREATE TABLE IF NOT EXISTS chunk_vector (
    chunk_id TEXT PRIMARY KEY,
    input_hash TEXT NOT NULL,
    profile_fingerprint TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chunk_vector_hash ON chunk_vector(input_hash, profile_fingerprint);";

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MemorySource {
    Thread,
    Note,
}

impl MemorySource {
    pub const ALL: [Self; 2] = [Self::Thread, Self::Note];

    #[must_use]
    pub const fn label(self) -> &'static str {
        match self {
            Self::Thread => "thread",
            Self::Note => "note",
        }
    }

    const fn bit(self) -> u8 {
        match self {
            Self::Thread => 1,
            Self::Note => 2,
        }
    }

    #[must_use]
    pub fn from_label(value: &str) -> Option<Self> {
        match value {
            "thread" => Some(Self::Thread),
            "note" => Some(Self::Note),
            _ => None,
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MemorySearchStrategy {
    Keyword,
    Vector,
    Hybrid,
}

impl MemorySearchStrategy {
    #[must_use]
    pub const fn label(self) -> &'static str {
        match self {
            Self::Keyword => "keyword",
            Self::Vector => "vector",
            Self::Hybrid => "hybrid",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum MemoryState {
    NotConfigured,
    Unprobed,
    Missing,
    Building,
    Ready,
    Stale,
    Partial,
    Incompatible,
    Error,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct MemoryComponentStatus {
    pub state: MemoryState,
    pub path: String,
    pub detail: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct NativeMemoryStatus {
    pub backend: &'static str,
    pub readiness: MemoryState,
    pub thread_exports: ThreadExportsStatusJson,
    pub threads_sqlite: MemoryComponentStatus,
    pub memory_sqlite: MemorySqliteStatus,
    pub sources: Vec<SourceStatus>,
    pub embeddings: MemoryComponentStatus,
    pub warnings: Vec<String>,
}

/// Coverage of one memory source: what the index holds now, the files the
/// last index run could not read or verify, and that run's scan counts.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct SourceStatus {
    pub source: String,
    pub state: MemoryState,
    pub root: String,
    pub root_present: bool,
    pub documents: usize,
    pub chunks: usize,
    /// Chunks with a vector for the configured embedding profile; absent when
    /// no profile is configured or the stored vectors belong to another one.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub embedded_chunks: Option<usize>,
    pub stale: usize,
    pub preserved: usize,
    pub unverified: usize,
    pub pending: usize,
    pub held: usize,
    pub last_scan: Option<SourceCoverage>,
}

/// One source's outcome in an index run.
///
/// `stale`, `preserved`, and `unverified` documents keep their last indexed
/// content: the run could not read or see the file, so it did not treat it as
/// deleted. `pending` files were never indexed and could not be read.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SourceCoverage {
    pub source: String,
    pub root: String,
    pub root_present: bool,
    /// False when the root is missing or a directory could not be listed;
    /// documents that were not seen are then kept, never deleted.
    pub traversal_complete: bool,
    pub files_seen: usize,
    pub unchanged: usize,
    pub added: usize,
    pub updated: usize,
    /// Changed modification time or size but the same content.
    pub touched: usize,
    pub deleted: usize,
    /// The file changed but could not be read; the indexed copy may be old.
    pub stale: usize,
    /// The file could not be re-read on a forced read; its token is
    /// unchanged, so the indexed copy is current.
    pub preserved: usize,
    /// The file was not seen and its deletion could not be confirmed.
    pub unverified: usize,
    /// The file was never indexed and could not be read.
    pub pending: usize,
    /// Confirmed deletions the mass-deletion guard kept back; the documents
    /// stay searchable until the files return or the deletion is confirmed.
    pub held: usize,
    /// Why the guard held this run's deletions.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub held_reason: Option<String>,
    pub walk_errors: usize,
    /// Read failures by `std::io::ErrorKind`.
    pub read_errors: BTreeMap<String, usize>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scanned_at: Option<String>,
}

impl SourceCoverage {
    fn kept_without_read(&self) -> usize {
        self.stale + self.preserved + self.unverified + self.held
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct ThreadExportsStatusJson {
    pub state: MemoryState,
    pub path: String,
    pub source_threads: usize,
    pub exported_threads: usize,
    pub missing_exports: usize,
    pub stale_exports: usize,
    pub orphaned_exports: usize,
    pub latest_source_modified: Option<String>,
    pub latest_export_modified: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct MemorySqliteStatus {
    pub state: MemoryState,
    pub path: String,
    pub schema_version: Option<String>,
    pub generation: Option<i64>,
    pub documents: usize,
    pub chunks: usize,
    pub last_indexed_at: Option<String>,
    pub detail: Option<String>,
}

#[allow(clippy::struct_excessive_bools)]
#[derive(Debug, Clone, Copy, Default)]
pub struct NativeMemoryIndexOptions {
    pub force: bool,
    pub rebuild: bool,
    pub dry_run: bool,
    pub embed: bool,
    /// Sources whose held bulk deletion this run may apply. `force` and
    /// `rebuild` never imply it.
    pub confirm_deletions: SourceSet,
}

/// A set of memory sources (small and `Copy`, for run options).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct SourceSet(u8);

impl SourceSet {
    #[must_use]
    pub const fn contains(self, source: MemorySource) -> bool {
        self.0 & source.bit() != 0
    }

    pub fn insert(&mut self, source: MemorySource) {
        self.0 |= source.bit();
    }
}

/// The mass-deletion guard holds a source's deletions in one run when they
/// would remove every stored document of the source, or at least
/// `HOLD_MIN_VANISHED` documents that are also at least 1/`HOLD_SHARE_DIVISOR`
/// (20%) of it. Only files whose content did not reappear elsewhere in the
/// source count, so moving or renaming folders never trips it.
const HOLD_MIN_VANISHED: usize = 5;
const HOLD_SHARE_DIVISOR: usize = 5;

/// Whether `vanished` confirmed deletions out of `stored` documents look like
/// a lost or emptied source rather than ordinary cleanup.
const fn holds_deletions(vanished: usize, stored: usize) -> bool {
    vanished > 0
        && (vanished >= stored
            || (vanished >= HOLD_MIN_VANISHED && vanished * HOLD_SHARE_DIVISOR >= stored))
}

#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct NativeMemoryIndexSummary {
    pub dry_run: bool,
    pub thread_cache: thread_index::ThreadCacheSyncSummary,
    pub thread_exports: thread_export::ThreadExportSummary,
    pub documents_indexed: usize,
    pub documents_removed: usize,
    pub chunks_indexed: usize,
    pub generation: Option<i64>,
    pub sources: Vec<SourceCoverage>,
    pub embeddings: EmbeddingIndexSummary,
    pub warnings: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct EmbeddingIndexSummary {
    pub state: MemoryState,
    pub dry_run: bool,
    pub provider: Option<String>,
    pub endpoint_host: Option<String>,
    pub model: Option<String>,
    pub sources: Vec<String>,
    pub chunks: usize,
    /// Unique embedding inputs that still need a provider call.
    pub pending_inputs: usize,
    /// Unique embedding inputs already covered by stored vectors.
    pub cached_inputs: usize,
    pub estimated_tokens: u64,
    pub estimated_usd: Option<f64>,
    /// Provider-reported tokens actually spent by this run (0 when the
    /// provider reports no usage).
    pub actual_tokens: Option<u64>,
    pub actual_usd: Option<f64>,
    pub detail: Option<String>,
}

#[derive(Debug, Clone, PartialEq)]
pub struct NativeMemorySearchOptions {
    pub query: String,
    pub limit: usize,
    pub strategy: Option<MemorySearchStrategy>,
    pub source: Option<MemorySource>,
    pub intent: Option<String>,
    pub candidate_limit: Option<usize>,
    pub exclude_thread_id: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct NativeMemorySearchOutput {
    pub results: Vec<NativeMemorySearchResult>,
    pub warnings: Vec<String>,
}

/// A search hit, carrying identifiers the caller can act on directly.
///
/// `path` is the indexed source file. For notes that file is
/// canonical, so reading it gives current content. For threads it is the
/// Markdown export, which is only as fresh as the last index run — the
/// canonical read there is `Read_Thread` with the hit's `thread_id`.
#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct NativeMemorySearchResult {
    pub source: String,
    pub path: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub thread_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub title: Option<String>,
    pub snippet: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub score: Option<f64>,
}

#[derive(Debug, Clone)]
struct SourceDocument {
    source: MemorySource,
    file: String,
    relative_path: String,
    title: Option<String>,
    content: String,
    mtime_ns: i64,
    size: i64,
    root_id: String,
}

#[derive(Debug, Clone)]
struct ChunkHit {
    docid: String,
    source: String,
    file: String,
    title: Option<String>,
    text: String,
    score: f64,
    ordinal: i64,
    mtime_ns: i64,
}

/// Builds/refreshes the native memory index.
///
/// # Errors
/// Returns an error when canonical source discovery, export, or `SQLite` writes fail.
pub fn index_memory(
    memory_config: &MemoryConfig,
    options: NativeMemoryIndexOptions,
) -> Result<NativeMemoryIndexSummary> {
    let _lock = if options.dry_run {
        None
    } else {
        Some(IndexLock::acquire()?)
    };
    let (thread_cache, export_summary) = sync_thread_exports(options)?;

    let scans: Vec<SourceScan> = source_roots(memory_config)
        .into_iter()
        .map(|(source, root)| scan_source(&root, source))
        .collect();
    let embed_profile = memory_config
        .embeddings
        .as_ref()
        .and_then(|cfg| resolve_embedding_profile(cfg).ok());

    if options.dry_run {
        // Dry runs must not create the cache; an absent or incompatible one
        // means every file counts as new.
        let conn = open_existing_cache(&memory_db_path()).ok();
        let retired = match &conn {
            Some(conn) => retired_document_count(conn)?,
            None => 0,
        };
        let run = index_sources(conn.as_ref(), &scans, options, embed_profile.as_ref(), None)?;
        return Ok(NativeMemoryIndexSummary {
            dry_run: true,
            thread_cache,
            thread_exports: export_summary,
            documents_indexed: run.sources.iter().map(|s| s.added + s.updated).sum(),
            documents_removed: run.sources.iter().map(|s| s.deleted).sum::<usize>() + retired,
            chunks_indexed: run.chunks,
            generation: None,
            warnings: index_warnings(&run.sources, retired, embed_profile.as_ref()),
            embeddings: embedding_preflight(memory_config, &run.preflight, options.embed, true),
            sources: run.sources,
        });
    }

    let path = memory_db_path();
    let conn = open_cache(&path)?;
    ensure_schema(&conn)?;
    let generation = next_generation(&conn)?;
    let indexed_at = now_rfc3339();

    let tx = conn.unchecked_transaction()?;
    if options.rebuild {
        // Rebuild re-reads every file and rewrites every chunk, but keeps the
        // document rows: they hold the only readable copy of files that cannot
        // be read now (for example iCloud placeholders).
        tx.execute_batch("DELETE FROM chunk_fts; DELETE FROM chunk; DELETE FROM chunk_vector;")?;
    }
    let retired = purge_retired_sources(&tx)?;
    let run = index_sources(
        Some(&tx),
        &scans,
        options,
        embed_profile.as_ref(),
        Some((generation, indexed_at.as_str())),
    )?;
    let chunks_changed = options.rebuild
        || retired > 0
        || run
            .sources
            .iter()
            .any(|s| s.added + s.updated + s.deleted > 0);
    write_meta_tx(&tx, "schema_version", SCHEMA_VERSION)?;
    write_meta_tx(&tx, "chunker_version", CHUNKER_VERSION)?;
    write_meta_tx(&tx, "export_format_version", EXPORT_FORMAT_VERSION)?;
    write_meta_tx(&tx, "generation", &generation.to_string())?;
    write_meta_tx(&tx, "last_indexed_at", &indexed_at)?;
    refresh_embedding_complete(&tx, embed_profile.as_ref(), chunks_changed)?;
    tx.commit()?;

    Ok(NativeMemoryIndexSummary {
        dry_run: false,
        thread_cache,
        thread_exports: export_summary,
        documents_indexed: run.sources.iter().map(|s| s.added + s.updated).sum(),
        documents_removed: run.sources.iter().map(|s| s.deleted).sum::<usize>() + retired,
        chunks_indexed: run.chunks,
        generation: Some(generation),
        warnings: index_warnings(&run.sources, retired, embed_profile.as_ref()),
        embeddings: embedding_preflight(memory_config, &run.preflight, options.embed, false),
        sources: run.sources,
    })
}

struct SourcesRun {
    sources: Vec<SourceCoverage>,
    chunks: usize,
    preflight: PreflightTally,
}

/// Plans every scanned source against the stored documents in `conn`, and
/// writes the plans when `write` carries `(generation, indexed_at)`. Without
/// it (a dry run) nothing is written and `conn` may be absent.
fn index_sources(
    conn: Option<&Connection>,
    scans: &[SourceScan],
    options: NativeMemoryIndexOptions,
    profile: Option<&ResolvedEmbeddingProfile>,
    write: Option<(i64, &str)>,
) -> Result<SourcesRun> {
    let reread_all = options.force || options.rebuild;
    let mut run = SourcesRun {
        sources: Vec::new(),
        chunks: 0,
        preflight: PreflightTally::default(),
    };
    for scan in scans {
        let existing = match conn {
            Some(conn) => load_existing_documents(conn, scan.source)?,
            None => HashMap::new(),
        };
        let plan = plan_source(
            scan,
            &existing,
            reread_all,
            options.rebuild,
            options.confirm_deletions.contains(scan.source),
        );
        let mut planned_chunks = 0;
        for action in &plan.actions {
            if let Action::Upsert { doc, .. } = action {
                let chunks = chunk_markdown(&doc.content).len();
                planned_chunks += chunks;
                run.preflight.add(doc, chunks, profile);
            }
        }
        if let (Some(conn), Some((generation, indexed_at))) = (conn, write) {
            let (coverage, written) = apply_plan(
                conn,
                scan.source,
                plan,
                generation,
                indexed_at,
                options.rebuild,
            )?;
            run.chunks += written;
            run.sources.push(coverage);
        } else {
            run.chunks += planned_chunks;
            run.sources.push(plan.coverage);
        }
    }
    Ok(run)
}

fn sync_thread_exports(
    options: NativeMemoryIndexOptions,
) -> Result<(
    thread_index::ThreadCacheSyncSummary,
    thread_export::ThreadExportSummary,
)> {
    if options.dry_run {
        // Dry runs must not write caches, so export preflight uses the
        // full-reconcile path instead of the threads.sqlite dirty state.
        let export_summary = thread_export::export_threads_incremental(ThreadExportOptions {
            force: options.force || options.rebuild,
            dry_run: true,
        })
        .context("preflight thread transcript export")?;
        return Ok((
            thread_index::ThreadCacheSyncSummary::default(),
            export_summary,
        ));
    }
    let (thread_cache, export_summary) =
        thread_index::sync_and_export(options.force || options.rebuild)?;
    tracing::debug!(
        files_enumerated = thread_cache.files_enumerated,
        metas_read = thread_cache.metas_read,
        rows_upserted = thread_cache.rows_upserted,
        rows_removed = thread_cache.rows_removed,
        exported = export_summary.exported,
        skipped = export_summary.skipped,
        "native memory thread cache sync"
    );
    Ok((thread_cache, export_summary))
}

fn index_warnings(
    sources: &[SourceCoverage],
    retired_documents: usize,
    profile: Option<&ResolvedEmbeddingProfile>,
) -> Vec<String> {
    let mut warnings = coverage_warnings(sources);
    if retired_documents > 0 {
        warnings.push(format!(
            "removed {retired_documents} documents of retired memory sources ({})",
            RETIRED_SOURCES.join(", ")
        ));
    }
    if let Some(note) = profile.and_then(retired_sources_note) {
        warnings.push(note);
    }
    warnings
}

fn retired_sources_note(profile: &ResolvedEmbeddingProfile) -> Option<String> {
    (!profile.retired_sources.is_empty()).then(|| {
        format!(
            "[memory.embeddings] sources lists retired sources ({}); they are ignored",
            profile.retired_sources.join(", ")
        )
    })
}

fn current_sources_sql() -> String {
    MemorySource::ALL
        .iter()
        .map(|source| format!("'{}'", source.label()))
        .collect::<Vec<_>>()
        .join(", ")
}

/// Stored documents of sources the index no longer has.
fn retired_document_count(conn: &Connection) -> Result<usize> {
    let count: i64 = conn.query_row(
        &format!(
            "SELECT COUNT(*) FROM document WHERE source NOT IN ({})",
            current_sources_sql()
        ),
        [],
        |row| row.get(0),
    )?;
    Ok(usize::try_from(count).unwrap_or(0))
}

/// Removes every row of retired sources. Returns the documents removed.
fn purge_retired_sources(conn: &Connection) -> Result<usize> {
    let removed = retired_document_count(conn)?;
    let current = current_sources_sql();
    if removed > 0 {
        // Full scans of the search table: only when there is something to drop.
        conn.execute_batch(&format!(
            "DELETE FROM chunk_fts WHERE source NOT IN ({current});
             DELETE FROM chunk_vector WHERE chunk_id IN (SELECT chunk_id FROM chunk WHERE source NOT IN ({current}));
             DELETE FROM chunk WHERE source NOT IN ({current});
             DELETE FROM document WHERE source NOT IN ({current});"
        ))?;
    }
    conn.execute(
        &format!("DELETE FROM source_issue WHERE source NOT IN ({current})"),
        [],
    )?;
    for label in RETIRED_SOURCES {
        conn.execute(
            "DELETE FROM cache_meta WHERE key = ?1",
            [source_scan_key(label)],
        )?;
    }
    Ok(removed)
}

/// Files the index could not read or verify, by source, for search results.
fn unverified_source_files(conn: &Connection, source: Option<MemorySource>) -> Result<usize> {
    let count: i64 = conn.query_row(
        "SELECT COUNT(*) FROM source_issue
         WHERE state IN ('stale', 'unverified', 'pending', 'held') AND (?1 IS NULL OR source = ?1)",
        [source.map(MemorySource::label)],
        |row| row.get(0),
    )?;
    Ok(usize::try_from(count).unwrap_or(0))
}

fn coverage_search_warning(conn: &Connection, source: Option<MemorySource>) -> Option<String> {
    let count = unverified_source_files(conn, source).ok()?;
    (count > 0).then(|| {
        format!(
            "{count} memory source files could not be read or verified, or their deletion is held, at the last index run; results may miss them or show a copy whose file changed or is gone (see `zdx memory status`)"
        )
    })
}

/// Reports native memory readiness without invoking qmd or mutating caches.
///
/// # Errors
/// Returns an error when thread export status cannot be inspected.
pub fn memory_status(memory_config: &MemoryConfig) -> Result<NativeMemoryStatus> {
    let export_status = thread_export_status_via_cache().context("inspect thread exports")?;
    let thread_exports = thread_exports_status_json(export_status);
    let memory_sqlite = memory_sqlite_status();
    let threads_sqlite = threads_sqlite_status();
    let profile = memory_config
        .embeddings
        .as_ref()
        .and_then(|cfg| resolve_embedding_profile(cfg).ok());
    let conn = (memory_sqlite.state == MemoryState::Ready
        || memory_sqlite.state == MemoryState::Partial)
        .then(|| open_existing_cache(&memory_db_path()).ok())
        .flatten();
    let vector_fingerprint = match (&conn, &profile) {
        (Some(conn), Some(profile))
            if read_meta(conn, "embedding_fingerprint")?.as_deref()
                == Some(profile.fingerprint.as_str()) =>
        {
            Some(profile.fingerprint.clone())
        }
        _ => None,
    };
    let embedded = match (&conn, &vector_fingerprint) {
        (Some(conn), Some(fingerprint)) => Some(embedding_coverage(conn, fingerprint)?),
        _ => None,
    };
    let sources = source_statuses(memory_config, conn.as_ref(), embedded.as_ref())?;
    let embeddings = embeddings_status(memory_config, embedded.as_ref());

    let mut warnings = Vec::new();
    if !memory_config.effective_notes_path().exists() {
        warnings.push(format!(
            "notes directory does not exist: {}",
            memory_config.effective_notes_path().display()
        ));
    }
    warnings.extend(coverage_warnings(
        &sources
            .iter()
            .filter_map(|source| source.last_scan.clone())
            .collect::<Vec<_>>(),
    ));
    if let Some(conn) = &conn {
        let retired = retired_document_count(conn)?;
        if retired > 0 {
            warnings.push(format!(
                "{retired} documents of retired memory sources ({}) are excluded from search and are removed by the next `zdx memory index`",
                RETIRED_SOURCES.join(", ")
            ));
        }
    }

    let mut readiness = readiness(&thread_exports, &memory_sqlite);
    if matches!(readiness, MemoryState::Ready | MemoryState::Stale)
        && sources
            .iter()
            .any(|source| source.state == MemoryState::Partial)
    {
        readiness = MemoryState::Partial;
    }
    Ok(NativeMemoryStatus {
        backend: "native-sqlite",
        readiness,
        thread_exports,
        threads_sqlite,
        memory_sqlite,
        sources,
        embeddings,
        warnings,
    })
}

fn source_statuses(
    memory_config: &MemoryConfig,
    conn: Option<&Connection>,
    embedded: Option<&BTreeMap<String, (usize, usize)>>,
) -> Result<Vec<SourceStatus>> {
    let count_by = |sql: &str| -> Result<HashMap<String, usize>> {
        let Some(conn) = conn else {
            return Ok(HashMap::new());
        };
        let mut stmt = conn.prepare(sql)?;
        let rows = stmt.query_map([], |row| {
            Ok((
                row.get::<_, String>(0)?,
                usize::try_from(row.get::<_, i64>(1)?).unwrap_or(0),
            ))
        })?;
        rows.collect::<rusqlite::Result<_>>().map_err(Into::into)
    };
    let documents = count_by("SELECT source, COUNT(*) FROM document GROUP BY source")?;
    let chunks = count_by("SELECT source, COUNT(*) FROM chunk GROUP BY source")?;
    let issues = count_by(
        "SELECT source || ':' || state, COUNT(*) FROM source_issue GROUP BY source, state",
    )?;

    let mut statuses = Vec::new();
    for (source, root) in source_roots(memory_config) {
        let label = source.label();
        let issue = |state: IssueState| {
            issues
                .get(&format!("{label}:{}", state.label()))
                .copied()
                .unwrap_or(0)
        };
        let last_scan = match conn {
            Some(conn) => read_meta(conn, &source_scan_key(label))?
                .and_then(|json| serde_json::from_str::<SourceCoverage>(&json).ok()),
            None => None,
        };
        let root_present = fs::metadata(&root).is_ok_and(|metadata| metadata.is_dir());
        let document_count = documents.get(label).copied().unwrap_or(0);
        let stale = issue(IssueState::Stale);
        let unverified = issue(IssueState::Unverified);
        let pending = issue(IssueState::Pending);
        let held = issue(IssueState::Held);
        let incomplete = last_scan
            .as_ref()
            .is_some_and(|scan| !scan.traversal_complete && scan.root_present);
        let source_state = if stale + unverified + pending + held > 0
            || incomplete
            || (!root_present && document_count > 0)
        {
            MemoryState::Partial
        } else if document_count == 0 && (!root_present || last_scan.is_none()) {
            MemoryState::Missing
        } else {
            MemoryState::Ready
        };
        statuses.push(SourceStatus {
            source: label.to_string(),
            state: source_state,
            root: root.display().to_string(),
            root_present,
            documents: document_count,
            chunks: chunks.get(label).copied().unwrap_or(0),
            embedded_chunks: embedded
                .map(|coverage| coverage.get(label).map_or(0, |(_, covered)| *covered)),
            stale,
            preserved: issue(IssueState::Preserved),
            unverified,
            pending,
            held,
            last_scan,
        });
    }
    Ok(statuses)
}

/// Searches native memory with any strategy.
///
/// Omitted/`keyword` strategies stay fully local. `vector`/`hybrid` require a
/// complete configured embedding profile and send the query (plus optional
/// intent) text to the configured embedding provider — corpus embedding is
/// never triggered from this path.
///
/// # Errors
/// Returns an error for missing/incomplete embedding configuration, missing
/// index, or provider/`SQLite` failures.
pub async fn search_memory_with_config(
    memory_config: &MemoryConfig,
    options: &NativeMemorySearchOptions,
) -> Result<NativeMemorySearchOutput> {
    match options.strategy.unwrap_or(MemorySearchStrategy::Keyword) {
        MemorySearchStrategy::Keyword => search_memory(options),
        strategy => semantic_search(memory_config, options, strategy).await,
    }
}

/// Searches the native lexical memory index.
///
/// # Errors
/// Returns an error for unsupported strategies, missing index, or `SQLite` failures.
pub fn search_memory(options: &NativeMemorySearchOptions) -> Result<NativeMemorySearchOutput> {
    let query = options.query.trim();
    if query.is_empty() {
        bail!("memory search query cannot be empty");
    }
    let strategy = options.strategy.unwrap_or(MemorySearchStrategy::Keyword);
    match strategy {
        MemorySearchStrategy::Keyword => {}
        MemorySearchStrategy::Vector | MemorySearchStrategy::Hybrid => bail!(
            "native {strategy} memory search requires a complete configured embedding profile; run `zdx memory status` and `zdx memory index --embed --dry-run` first",
            strategy = strategy.label()
        ),
    }

    let mut warnings = Vec::new();
    if options
        .intent
        .as_ref()
        .is_some_and(|s| !s.trim().is_empty())
    {
        warnings.push("intent is ignored for native keyword memory search; it is only used by vector/hybrid retrieval".to_string());
    }
    if options.candidate_limit.is_some() {
        warnings.push("candidate_limit is ignored for native keyword memory search".to_string());
    }

    let conn = open_existing_cache(&memory_db_path())?;
    warnings.extend(coverage_search_warning(&conn, options.source));
    let hits = lexical_hits(&conn, query, options.source, options.limit.max(1) * 8)?;
    let mut best: BTreeMap<String, ChunkHit> = BTreeMap::new();
    for hit in hits {
        if options.exclude_thread_id.as_ref().is_some_and(|excluded| {
            hit.source == MemorySource::Thread.label()
                && thread_id_from_export_file(&hit.file).as_deref() == Some(excluded.as_str())
        }) {
            continue;
        }
        best.entry(hit.docid.clone())
            .and_modify(|old| {
                let ordering = hit.score.total_cmp(&old.score);
                if ordering.is_gt() || (ordering.is_eq() && hit.ordinal < old.ordinal) {
                    *old = hit.clone();
                }
            })
            .or_insert(hit);
    }

    let mut ranked: Vec<_> = best.into_values().collect();
    rank_by_decayed_score(&mut ranked);
    ranked.truncate(options.limit.max(1));

    let memory_config = config::Config::load()
        .context("loading config to resolve canonical memory paths")?
        .memory;
    Ok(NativeMemorySearchOutput {
        results: ranked
            .into_iter()
            .map(|hit| search_result(hit, query, &memory_config))
            .collect(),
        warnings,
    })
}

/// Vector/hybrid retrieval over the active complete embedding generation.
async fn semantic_search(
    memory_config: &MemoryConfig,
    options: &NativeMemorySearchOptions,
    strategy: MemorySearchStrategy,
) -> Result<NativeMemorySearchOutput> {
    let query = options.query.trim();
    if query.is_empty() {
        bail!("memory search query cannot be empty");
    }
    let Some(cfg) = memory_config.embeddings.as_ref() else {
        bail!(
            "native {} memory search requires [memory.embeddings] configuration; keyword search stays available",
            strategy.label()
        );
    };
    let profile = resolve_embedding_profile(cfg)?;
    let conn = open_existing_cache(&memory_db_path())?;
    let fingerprint_ok =
        read_meta(&conn, "embedding_fingerprint")?.as_deref() == Some(profile.fingerprint.as_str());
    let complete = read_meta(&conn, "embedding_complete")?.as_deref() == Some("1");
    if !fingerprint_ok || !complete {
        bail!(
            "native {} memory search requires complete embedding coverage for the current profile; run `zdx memory index --embed`",
            strategy.label()
        );
    }

    let mut warnings = vec![format!(
        "query text was sent to {} ({}) for embedding; vector/hybrid searches incur hosted cost",
        profile.provider_id, profile.model
    )];
    if let Some(source) = options.source
        && !profile.sources.contains(&source)
    {
        warnings.push(format!(
            "source '{}' is not in the [memory.embeddings] allowlist; vector results only cover embedded sources",
            source.label()
        ));
    }

    let api_key = profile.api_key()?;
    let mut query_input = query.to_string();
    if let Some(intent) = options
        .intent
        .as_deref()
        .map(str::trim)
        .filter(|intent| !intent.is_empty())
    {
        query_input.push_str("\n\ncontext: ");
        query_input.push_str(intent);
    }
    let response =
        crate::providers::embeddings::embed(&crate::providers::embeddings::EmbeddingsRequest {
            base_url: &profile.base_url,
            api_key: &api_key,
            model: &profile.model,
            dimensions: profile.dimensions,
            inputs: &[query_input],
        })
        .await
        .context("embed query text")?;
    let query_vector = normalize_vector(
        response
            .vectors
            .into_iter()
            .next()
            .context("embedding provider returned no query vector")?,
    );

    let limit = options.limit.max(1);
    let candidate_limit = options.candidate_limit.unwrap_or(50).max(limit);
    let vector_ranked = vector_doc_hits(
        &conn,
        &profile.fingerprint,
        &query_vector,
        options.source,
        options.exclude_thread_id.as_deref(),
        candidate_limit,
    )?;

    let ranked = match strategy {
        MemorySearchStrategy::Vector => vector_ranked,
        MemorySearchStrategy::Hybrid => {
            let lexical_ranked = keyword_doc_hits(
                &conn,
                query,
                options.source,
                options.exclude_thread_id.as_deref(),
                candidate_limit,
            )?;
            fuse_rrf(lexical_ranked, vector_ranked)
        }
        MemorySearchStrategy::Keyword => unreachable!("keyword handled by search_memory"),
    };

    let mut results: Vec<NativeMemorySearchResult> = ranked
        .into_iter()
        .map(|hit| search_result(hit, query, memory_config))
        .collect();
    results.truncate(limit);
    warnings.extend(coverage_search_warning(&conn, options.source));
    Ok(NativeMemorySearchOutput { results, warnings })
}

/// Best chunk per document by cosine similarity, ranked descending.
fn vector_doc_hits(
    conn: &Connection,
    fingerprint: &str,
    query_vector: &[f32],
    source: Option<MemorySource>,
    exclude_thread_id: Option<&str>,
    take: usize,
) -> Result<Vec<ChunkHit>> {
    let source_filter = source.map(MemorySource::label);
    let sql = if source_filter.is_some() {
        "SELECT c.docid, d.source, d.file, d.title, c.text, c.ordinal, v.vector, d.source_mtime_ns
         FROM chunk_vector cv
         JOIN embedding_vector v ON v.input_hash = cv.input_hash AND v.profile_fingerprint = ?1
         JOIN chunk c ON c.chunk_id = cv.chunk_id
         JOIN document d ON d.docid = c.docid
         WHERE cv.profile_fingerprint = ?1 AND d.source = ?2"
    } else {
        "SELECT c.docid, d.source, d.file, d.title, c.text, c.ordinal, v.vector, d.source_mtime_ns
         FROM chunk_vector cv
         JOIN embedding_vector v ON v.input_hash = cv.input_hash AND v.profile_fingerprint = ?1
         JOIN chunk c ON c.chunk_id = cv.chunk_id
         JOIN document d ON d.docid = c.docid
         WHERE cv.profile_fingerprint = ?1 AND ?2 IS NULL"
    };
    let mut stmt = conn.prepare(sql)?;
    let rows = stmt.query_map(params![fingerprint, source_filter], |row| {
        Ok((
            ChunkHit {
                docid: row.get(0)?,
                source: row.get(1)?,
                file: row.get(2)?,
                title: row.get(3)?,
                text: row.get(4)?,
                score: 0.0,
                ordinal: row.get(5)?,
                mtime_ns: row.get(7)?,
            },
            row.get::<_, Vec<u8>>(6)?,
        ))
    })?;

    let mut best: BTreeMap<String, ChunkHit> = BTreeMap::new();
    for row in rows {
        let (mut hit, blob) = row?;
        if excluded_thread_hit(&hit, exclude_thread_id)
            || MemorySource::from_label(&hit.source).is_none()
        {
            continue;
        }
        hit.score = f64::from(dot(query_vector, &decode_vector(&blob)));
        best.entry(hit.docid.clone())
            .and_modify(|old| {
                let ordering = hit.score.total_cmp(&old.score);
                if ordering.is_gt() || (ordering.is_eq() && hit.ordinal < old.ordinal) {
                    *old = hit.clone();
                }
            })
            .or_insert(hit);
    }

    let mut ranked: Vec<_> = best.into_values().collect();
    rank_by_decayed_score(&mut ranked);
    ranked.truncate(take);
    Ok(ranked)
}

/// Best chunk per document from lexical retrieval, ranked descending.
fn keyword_doc_hits(
    conn: &Connection,
    query: &str,
    source: Option<MemorySource>,
    exclude_thread_id: Option<&str>,
    take: usize,
) -> Result<Vec<ChunkHit>> {
    let hits = lexical_hits(conn, query, source, take * 8)?;
    let mut best: BTreeMap<String, ChunkHit> = BTreeMap::new();
    for hit in hits {
        if excluded_thread_hit(&hit, exclude_thread_id) {
            continue;
        }
        best.entry(hit.docid.clone())
            .and_modify(|old| {
                let ordering = hit.score.total_cmp(&old.score);
                if ordering.is_gt() || (ordering.is_eq() && hit.ordinal < old.ordinal) {
                    *old = hit.clone();
                }
            })
            .or_insert(hit);
    }
    let mut ranked: Vec<_> = best.into_values().collect();
    rank_by_decayed_score(&mut ranked);
    ranked.truncate(take);
    Ok(ranked)
}

fn excluded_thread_hit(hit: &ChunkHit, exclude_thread_id: Option<&str>) -> bool {
    exclude_thread_id.is_some_and(|excluded| {
        hit.source == MemorySource::Thread.label()
            && thread_id_from_export_file(&hit.file).as_deref() == Some(excluded)
    })
}

/// Scales each hit's relevance by document freshness, then orders descending.
///
/// Relevance alone lets a years-old note outrank the thread the user was just
/// working in; the decay floor keeps a decisively stronger old match ahead of
/// a weak recent one.
fn rank_by_decayed_score(hits: &mut Vec<ChunkHit>) {
    let now_ns = recency::now_unix_nanos();
    for hit in &mut *hits {
        hit.score *= recency::decay(hit.mtime_ns, now_ns);
    }
    hits.sort_by(|a, b| {
        b.score
            .total_cmp(&a.score)
            .then(a.source.cmp(&b.source))
            .then(a.file.cmp(&b.file))
    });
}

/// Deterministic reciprocal-rank fusion of two ranked document lists.
fn fuse_rrf(lexical: Vec<ChunkHit>, vector: Vec<ChunkHit>) -> Vec<ChunkHit> {
    const RRF_K: f64 = 60.0;
    let mut fused: BTreeMap<String, ChunkHit> = BTreeMap::new();
    for list in [lexical, vector] {
        for (rank, mut hit) in list.into_iter().enumerate() {
            #[allow(clippy::cast_precision_loss)]
            let contribution = 1.0 / (RRF_K + rank as f64 + 1.0);
            if let Some(existing) = fused.get_mut(&hit.docid) {
                existing.score += contribution;
            } else {
                hit.score = contribution;
                fused.insert(hit.docid.clone(), hit);
            }
        }
    }
    let mut ranked: Vec<_> = fused.into_values().collect();
    ranked.sort_by(|a, b| {
        b.score
            .total_cmp(&a.score)
            .then(a.source.cmp(&b.source))
            .then(a.file.cmp(&b.file))
    });
    ranked
}

fn readiness(
    thread_exports: &ThreadExportsStatusJson,
    memory_sqlite: &MemorySqliteStatus,
) -> MemoryState {
    if memory_sqlite.state == MemoryState::Incompatible || memory_sqlite.state == MemoryState::Error
    {
        return memory_sqlite.state.clone();
    }
    if memory_sqlite.state == MemoryState::Missing {
        return MemoryState::Missing;
    }
    if thread_exports.state == MemoryState::Stale {
        return MemoryState::Stale;
    }
    if memory_sqlite.documents == 0 {
        return MemoryState::Partial;
    }
    MemoryState::Ready
}

fn thread_exports_status_json(
    status: thread_export::ThreadExportStatus,
) -> ThreadExportsStatusJson {
    let state =
        if status.missing_exports > 0 || status.stale_exports > 0 || status.orphaned_exports > 0 {
            MemoryState::Stale
        } else if status.exported_threads == 0 {
            MemoryState::Missing
        } else {
            MemoryState::Ready
        };
    ThreadExportsStatusJson {
        state,
        path: config::paths::thread_exports_dir().display().to_string(),
        source_threads: status.source_threads,
        exported_threads: status.exported_threads,
        missing_exports: status.missing_exports,
        stale_exports: status.stale_exports,
        orphaned_exports: status.orphaned_exports,
        latest_source_modified: status.latest_source_modified.map(format_system_time),
        latest_export_modified: status.latest_export_modified.map(format_system_time),
    }
}

fn memory_sqlite_status() -> MemorySqliteStatus {
    let path = memory_db_path();
    if !path.exists() {
        return MemorySqliteStatus {
            state: MemoryState::Missing,
            path: path.display().to_string(),
            schema_version: None,
            generation: None,
            documents: 0,
            chunks: 0,
            last_indexed_at: None,
            detail: Some("run `zdx memory index`".to_string()),
        };
    }

    match open_existing_cache(&path).and_then(|conn| {
        let schema_version = read_meta(&conn, "schema_version")?;
        if schema_version.as_deref() != Some(SCHEMA_VERSION) {
            return Ok(MemorySqliteStatus {
                state: MemoryState::Incompatible,
                path: path.display().to_string(),
                schema_version,
                generation: None,
                documents: 0,
                chunks: 0,
                last_indexed_at: None,
                detail: Some("run `zdx memory index --rebuild`".to_string()),
            });
        }
        let documents = count_rows(&conn, "document")?;
        let chunks = count_rows(&conn, "chunk")?;
        let generation = read_meta(&conn, "generation")?.and_then(|v| v.parse::<i64>().ok());
        let last_indexed_at = read_meta(&conn, "last_indexed_at")?;
        Ok(MemorySqliteStatus {
            state: if documents == 0 {
                MemoryState::Partial
            } else {
                MemoryState::Ready
            },
            path: path.display().to_string(),
            schema_version: Some(SCHEMA_VERSION.to_string()),
            generation,
            documents,
            chunks,
            last_indexed_at,
            detail: None,
        })
    }) {
        Ok(status) => status,
        Err(err) => MemorySqliteStatus {
            state: MemoryState::Error,
            path: path.display().to_string(),
            schema_version: None,
            generation: None,
            documents: 0,
            chunks: 0,
            last_indexed_at: None,
            detail: Some(err.to_string()),
        },
    }
}

/// Embedding readiness from the vectors actually stored, not from a flag:
/// `embedded` is the per-source chunk coverage for the configured profile,
/// or `None` when no vectors match it.
fn embeddings_status(
    memory_config: &MemoryConfig,
    embedded: Option<&BTreeMap<String, (usize, usize)>>,
) -> MemoryComponentStatus {
    let path = memory_db_path();
    let Some(cfg) = memory_config.embeddings.as_ref() else {
        return MemoryComponentStatus {
            state: MemoryState::NotConfigured,
            path: path.display().to_string(),
            detail: Some(
                "hosted corpus embeddings require explicit [memory.embeddings] configuration and are never triggered by agent search"
                    .to_string(),
            ),
        };
    };
    let profile = match resolve_embedding_profile(cfg) {
        Ok(profile) => profile,
        Err(err) => {
            return MemoryComponentStatus {
                state: MemoryState::Error,
                path: path.display().to_string(),
                detail: Some(format!("invalid [memory.embeddings] config: {err}")),
            };
        }
    };
    if !path.exists() {
        return MemoryComponentStatus {
            state: MemoryState::Missing,
            path: path.display().to_string(),
            detail: Some("run `zdx memory index --embed`".to_string()),
        };
    }
    let Some(embedded) = embedded else {
        let mut detail =
            "no vectors for the configured profile; run `zdx memory index --embed`".to_string();
        if let Some(note) = retired_sources_note(&profile) {
            detail.push_str("; ");
            detail.push_str(&note);
        }
        return MemoryComponentStatus {
            state: MemoryState::Partial,
            path: path.display().to_string(),
            detail: Some(detail),
        };
    };
    let mut complete = true;
    let mut parts = Vec::new();
    for source in &profile.sources {
        let (total, covered) = embedded.get(source.label()).copied().unwrap_or((0, 0));
        complete &= covered >= total;
        parts.push(format!("{} {covered}/{total} chunks", source.label()));
    }
    let mut detail = format!(
        "{}:{} coverage: {}",
        profile.provider_id,
        profile.model,
        parts.join(", ")
    );
    if !complete {
        detail.push_str("; run `zdx memory index --embed`");
    }
    if let Some(note) = retired_sources_note(&profile) {
        detail.push_str("; ");
        detail.push_str(&note);
    }
    MemoryComponentStatus {
        state: if complete {
            MemoryState::Ready
        } else {
            MemoryState::Partial
        },
        path: path.display().to_string(),
        detail: Some(detail),
    }
}

fn threads_sqlite_status() -> MemoryComponentStatus {
    let path = thread_index::db_path();
    if !path.exists() {
        return MemoryComponentStatus {
            state: MemoryState::Missing,
            path: path.display().to_string(),
            detail: Some("run `zdx memory index`".to_string()),
        };
    }
    match thread_index::meta_row_count() {
        Ok(count) => MemoryComponentStatus {
            state: MemoryState::Ready,
            path: path.display().to_string(),
            detail: Some(format!("indexed thread metadata rows: {count}")),
        },
        Err(err) => MemoryComponentStatus {
            state: MemoryState::Error,
            path: path.display().to_string(),
            detail: Some(err.to_string()),
        },
    }
}

/// Reports export freshness via the thread index when possible (unchanged
/// threads answered without opening their JSONL files), falling back to the
/// full thread scan when the cache is missing or incompatible.
fn thread_export_status_via_cache() -> Result<thread_export::ThreadExportStatus> {
    match thread_index::export_status_sources() {
        Ok(Some(sources)) => thread_export::thread_export_status_for(&sources),
        Ok(None) | Err(_) => thread_export::thread_export_status(),
    }
}

/// Every indexed source with the root directory that holds its files.
fn source_roots(memory_config: &MemoryConfig) -> Vec<(MemorySource, PathBuf)> {
    MemorySource::ALL
        .iter()
        .map(|source| (*source, source_root(*source, memory_config)))
        .collect()
}

/// One eligible Markdown file found by a scan, with its change token
/// `(mtime_ns, size)` or the error `stat` returned.
struct ScannedFile {
    relative_path: String,
    path: PathBuf,
    token: std::io::Result<(i64, i64)>,
}

/// What a stat-only walk of one source root found. No file content is read.
struct SourceScan {
    source: MemorySource,
    root: PathBuf,
    root_id: String,
    root_present: bool,
    files: Vec<ScannedFile>,
    /// Relative directories the walk could not list (`""` is the whole
    /// source). Documents under them are never treated as deleted.
    blocked: Vec<String>,
    walk_errors: usize,
}

impl SourceScan {
    fn traversal_complete(&self) -> bool {
        self.root_present && self.blocked.is_empty()
    }

    fn is_blocked(&self, relative_path: &str) -> bool {
        !self.root_present
            || self.blocked.iter().any(|prefix| {
                prefix.is_empty()
                    || relative_path == prefix
                    || relative_path
                        .strip_prefix(prefix.as_str())
                        .is_some_and(|rest| rest.starts_with('/'))
            })
    }
}

fn scan_source(root: &Path, source: MemorySource) -> SourceScan {
    let root_present = fs::metadata(root).is_ok_and(|metadata| metadata.is_dir());
    let canonical_root = fs::canonicalize(root).unwrap_or_else(|_| root.to_path_buf());
    let mut scan = SourceScan {
        source,
        root: root.to_path_buf(),
        root_id: sha256_hex(canonical_root.to_string_lossy().as_bytes()),
        root_present,
        files: Vec::new(),
        blocked: Vec::new(),
        walk_errors: 0,
    };
    if !root_present {
        return scan;
    }

    let mut builder = WalkBuilder::new(root);
    builder.hidden(false).git_ignore(false).git_exclude(false);
    if source != MemorySource::Thread {
        builder.filter_entry(|entry| {
            entry
                .file_name()
                .to_str()
                .is_none_or(|name| name != "@Archive" && name != "@Trash")
        });
    }
    for entry in builder.build() {
        let entry = match entry {
            Ok(entry) => entry,
            Err(err) => {
                tracing::warn!(root = %root.display(), error = %err, "memory source directory could not be listed");
                scan.walk_errors += 1;
                let prefix = walk_error_path(&err)
                    .filter(|path| *path != root)
                    .and_then(|path| normalized_relative_path(root, path).ok())
                    .unwrap_or_default();
                scan.blocked.push(prefix);
                continue;
            }
        };
        let path = entry.path();
        if path == root || entry.file_type().is_some_and(|ft| ft.is_dir()) {
            continue;
        }
        if path.extension().is_none_or(|ext| ext != "md") {
            continue;
        }
        let Ok(relative_path) = normalized_relative_path(root, path) else {
            continue;
        };
        if source != MemorySource::Thread && is_archive_or_trash_path(&relative_path) {
            continue;
        }
        let token = fs::metadata(path).map(|metadata| {
            (
                mtime_nanos(metadata.modified().ok()),
                i64::try_from(metadata.len()).unwrap_or(i64::MAX),
            )
        });
        scan.files.push(ScannedFile {
            relative_path,
            path: path.to_path_buf(),
            token,
        });
    }
    scan
}

fn walk_error_path(err: &ignore::Error) -> Option<&Path> {
    match err {
        ignore::Error::WithPath { path, .. } => Some(path),
        ignore::Error::Loop { child, .. } => Some(child),
        ignore::Error::WithDepth { err, .. } | ignore::Error::WithLineNumber { err, .. } => {
            walk_error_path(err)
        }
        _ => None,
    }
}

/// A stored document's identity and change token (no content).
struct ExistingDoc {
    relative_path: String,
    token: (i64, i64),
    content_hash: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum IssueState {
    Stale,
    Preserved,
    Unverified,
    Pending,
    Held,
}

impl IssueState {
    const fn label(self) -> &'static str {
        match self {
            Self::Stale => "stale",
            Self::Preserved => "preserved",
            Self::Unverified => "unverified",
            Self::Pending => "pending",
            Self::Held => "held",
        }
    }
}

enum Action {
    /// Same content under a new token: update the token only.
    Touch {
        docid: String,
        token: (i64, i64),
    },
    Upsert {
        docid: String,
        doc: SourceDocument,
        content_hash: String,
        existed: bool,
    },
    /// Keep the stored row as it is, and record why.
    Keep {
        docid: String,
        relative_path: String,
        state: IssueState,
        reason: String,
    },
    Pending {
        relative_path: String,
        reason: String,
    },
    Delete {
        docid: String,
    },
}

struct SourcePlan {
    actions: Vec<Action>,
    coverage: SourceCoverage,
}

/// Decides what to do with every scanned file and every stored document of
/// one source. Content is read only for new or changed files (or all files
/// when `reread_all`). A stored document is deleted only when its file is
/// confirmed gone: the walk was complete for its directory and the path no
/// longer exists. Unreadable or unseen files keep their last indexed content.
fn plan_source(
    scan: &SourceScan,
    existing: &HashMap<String, ExistingDoc>,
    reread_all: bool,
    rebuild: bool,
    confirm_deletions: bool,
) -> SourcePlan {
    let mut coverage = SourceCoverage {
        source: scan.source.label().to_string(),
        root: scan.root.display().to_string(),
        root_present: scan.root_present,
        traversal_complete: scan.traversal_complete(),
        files_seen: scan.files.len(),
        walk_errors: scan.walk_errors,
        ..SourceCoverage::default()
    };
    let mut actions = Vec::new();
    let mut seen_docids = HashSet::new();
    let mut seen_paths = HashSet::new();

    for file in &scan.files {
        let docid = native_docid(scan.source, &scan.root_id, &file.relative_path);
        seen_docids.insert(docid.clone());
        seen_paths.insert(file.relative_path.as_str());
        let prior = existing.get(&docid);
        if let Some(action) =
            plan_file(scan, file, docid, prior, reread_all, rebuild, &mut coverage)
        {
            actions.push(action);
        }
    }

    let mut unseen: Vec<(&String, &ExistingDoc)> = existing
        .iter()
        .filter(|(docid, _)| !seen_docids.contains(*docid))
        .collect();
    unseen.sort_by(|a, b| a.0.cmp(b.0));
    let mut confirmed = Vec::new();
    for (docid, prior) in unseen {
        let reason = if seen_paths.contains(prior.relative_path.as_str()) {
            // The same file is now indexed under another root identity.
            None
        } else {
            unconfirmed_deletion(scan, &prior.relative_path)
        };
        if let Some(reason) = reason {
            coverage.unverified += 1;
            actions.push(Action::Keep {
                docid: docid.clone(),
                relative_path: prior.relative_path.clone(),
                state: IssueState::Unverified,
                reason,
            });
        } else {
            confirmed.push((docid, prior));
        }
    }

    // Content that reappears under another path in this run was moved, not
    // lost: it never counts toward the guard.
    let added_hashes: HashSet<String> = actions
        .iter()
        .filter_map(|action| match action {
            Action::Upsert {
                content_hash,
                existed: false,
                ..
            } => Some(content_hash.clone()),
            _ => None,
        })
        .collect();
    let vanished = confirmed
        .iter()
        .filter(|(_, prior)| !added_hashes.contains(&prior.content_hash))
        .count();
    let hold = !confirm_deletions && holds_deletions(vanished, existing.len());
    if hold {
        let reason = format!(
            "{vanished} of {} indexed {} documents disappeared in one run",
            existing.len(),
            scan.source.label()
        );
        coverage.held_reason = Some(reason.clone());
        for (docid, prior) in confirmed {
            if added_hashes.contains(&prior.content_hash) {
                coverage.deleted += 1;
                actions.push(Action::Delete {
                    docid: docid.clone(),
                });
            } else {
                coverage.held += 1;
                actions.push(Action::Keep {
                    docid: docid.clone(),
                    relative_path: prior.relative_path.clone(),
                    state: IssueState::Held,
                    reason: reason.clone(),
                });
            }
        }
    } else {
        coverage.deleted += confirmed.len();
        actions.extend(confirmed.into_iter().map(|(docid, _)| Action::Delete {
            docid: docid.clone(),
        }));
    }

    SourcePlan { actions, coverage }
}

/// The action for one listed file, or `None` when nothing changes.
fn plan_file(
    scan: &SourceScan,
    file: &ScannedFile,
    docid: String,
    prior: Option<&ExistingDoc>,
    reread_all: bool,
    rebuild: bool,
    coverage: &mut SourceCoverage,
) -> Option<Action> {
    let relative_path = file.relative_path.clone();
    let token = match &file.token {
        Ok(token) => *token,
        Err(err) => {
            count_read_error(coverage, err);
            let reason = format!("could not stat file: {err}");
            return Some(if prior.is_some() {
                coverage.unverified += 1;
                Action::Keep {
                    docid,
                    relative_path,
                    state: IssueState::Unverified,
                    reason,
                }
            } else {
                coverage.pending += 1;
                Action::Pending {
                    relative_path,
                    reason,
                }
            });
        }
    };

    if !reread_all && prior.is_some_and(|prior| prior.token == token) {
        coverage.unchanged += 1;
        return None;
    }

    let content = match fs::read_to_string(&file.path) {
        Ok(content) => content,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            // Removed between the walk and the read: confirm next run.
            coverage.unverified += usize::from(prior.is_some());
            return prior.map(|_| Action::Keep {
                docid,
                relative_path,
                state: IssueState::Unverified,
                reason: "file disappeared during the scan".to_string(),
            });
        }
        Err(err) => {
            tracing::warn!(path = %file.path.display(), error = %err, "memory source file could not be read; keeping indexed content");
            count_read_error(coverage, &err);
            let reason = format!("could not read file: {err}");
            let Some(prior) = prior else {
                coverage.pending += 1;
                return Some(Action::Pending {
                    relative_path,
                    reason,
                });
            };
            let state = if prior.token == token {
                coverage.preserved += 1;
                IssueState::Preserved
            } else {
                coverage.stale += 1;
                IssueState::Stale
            };
            return Some(Action::Keep {
                docid,
                relative_path,
                state,
                reason,
            });
        }
    };

    let content_hash = sha256_hex(content.as_bytes());
    if !rebuild && let Some(prior) = prior.filter(|p| p.content_hash == content_hash) {
        if prior.token == token {
            coverage.unchanged += 1;
            return None;
        }
        coverage.touched += 1;
        return Some(Action::Touch { docid, token });
    }
    if prior.is_some() {
        coverage.updated += 1;
    } else {
        coverage.added += 1;
    }
    Some(Action::Upsert {
        docid,
        doc: SourceDocument {
            source: scan.source,
            file: display_file(scan.source, &relative_path),
            title: title_from_markdown(&content).or_else(|| title_from_path(&relative_path)),
            relative_path,
            content,
            mtime_ns: token.0,
            size: token.1,
            root_id: scan.root_id.clone(),
        },
        content_hash,
        existed: prior.is_some(),
    })
}

/// Why a stored document that the scan did not list cannot be deleted, or
/// `None` when its file is confirmed gone.
fn unconfirmed_deletion(scan: &SourceScan, relative_path: &str) -> Option<String> {
    if !scan.root_present {
        return Some("source root is missing".to_string());
    }
    if scan.is_blocked(relative_path) {
        return Some("its directory could not be listed".to_string());
    }
    match fs::symlink_metadata(scan.root.join(relative_path)) {
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => None,
        Ok(_) => Some("file exists but was not listed".to_string()),
        Err(err) => Some(format!("could not confirm deletion: {err}")),
    }
}

fn count_read_error(coverage: &mut SourceCoverage, err: &std::io::Error) {
    *coverage
        .read_errors
        .entry(format!("{:?}", err.kind()))
        .or_default() += 1;
}

/// Writes one source's plan. Returns its coverage and the chunks written.
fn apply_plan(
    conn: &Connection,
    source: MemorySource,
    plan: SourcePlan,
    generation: i64,
    indexed_at: &str,
    rebuild: bool,
) -> Result<(SourceCoverage, usize)> {
    let SourcePlan {
        actions,
        mut coverage,
    } = plan;
    // One pass over the search table for every removed or replaced document:
    // `chunk_fts.docid` is not indexed, so a delete per document would scan
    // the whole table each time.
    let mut cleared = Vec::new();
    let mut deleted = Vec::new();
    for action in &actions {
        match action {
            Action::Upsert {
                docid,
                existed: true,
                ..
            } if !rebuild => cleared.push(docid.as_str()),
            Action::Delete { docid } => {
                cleared.push(docid.as_str());
                deleted.push(docid.as_str());
            }
            _ => {}
        }
    }
    clear_documents(conn, &cleared, &deleted)?;

    let mut chunks_written = 0usize;
    let mut issues = Vec::new();
    for action in actions {
        match action {
            Action::Touch { docid, token } => {
                conn.execute(
                    "UPDATE document SET source_mtime_ns = ?2, source_size = ?3, generation = ?4, indexed_at = ?5
                     WHERE docid = ?1",
                    params![docid, token.0, token.1, generation, indexed_at],
                )?;
            }
            Action::Upsert {
                docid,
                doc,
                content_hash,
                ..
            } => {
                replace_document(conn, &docid, &doc, &content_hash, generation, indexed_at)?;
                let chunks = chunk_markdown(&doc.content);
                chunks_written += chunks.len();
                // Old chunks were cleared above (or by the rebuild).
                insert_chunks(conn, &docid, &doc, &content_hash, &chunks)?;
            }
            Action::Keep {
                docid,
                relative_path,
                state,
                reason,
            } => {
                if rebuild {
                    chunks_written += rechunk_stored_document(conn, &docid)?;
                }
                issues.push((relative_path, state, reason));
            }
            Action::Pending {
                relative_path,
                reason,
            } => issues.push((relative_path, IssueState::Pending, reason)),
            Action::Delete { .. } => {}
        }
    }
    write_source_issues(conn, source, &issues, indexed_at)?;
    coverage.scanned_at = Some(indexed_at.to_string());
    write_meta(
        conn,
        &source_scan_key(source.label()),
        &serde_json::to_string(&coverage).context("serialize source coverage")?,
    )?;
    Ok((coverage, chunks_written))
}

/// Removes the chunks, search rows, and vector links of `cleared`, then the
/// document rows of `deleted`, in a few set-based statements.
fn clear_documents(conn: &Connection, cleared: &[&str], deleted: &[&str]) -> Result<()> {
    if cleared.is_empty() {
        return Ok(());
    }
    conn.execute_batch(
        "CREATE TEMP TABLE IF NOT EXISTS cleared_doc(docid TEXT PRIMARY KEY, remove INTEGER NOT NULL);
         DELETE FROM cleared_doc;",
    )?;
    {
        let mut stmt = conn
            .prepare_cached("INSERT OR REPLACE INTO cleared_doc(docid, remove) VALUES(?1, ?2)")?;
        for docid in cleared {
            stmt.execute(params![docid, deleted.contains(docid)])?;
        }
    }
    conn.execute_batch(
        "DELETE FROM chunk_fts WHERE docid IN (SELECT docid FROM cleared_doc);
         DELETE FROM chunk_vector WHERE chunk_id IN
           (SELECT chunk_id FROM chunk WHERE docid IN (SELECT docid FROM cleared_doc));
         DELETE FROM chunk WHERE docid IN (SELECT docid FROM cleared_doc);
         DELETE FROM document WHERE docid IN (SELECT docid FROM cleared_doc WHERE remove = 1);
         DELETE FROM cleared_doc;",
    )?;
    Ok(())
}

fn source_scan_key(source: &str) -> String {
    format!("source_scan:{source}")
}

/// Rebuilds the chunks of a stored document from its stored content.
fn rechunk_stored_document(conn: &Connection, docid: &str) -> Result<usize> {
    let doc = conn
        .query_row(
            "SELECT source, file, relative_path, title, content, content_hash, source_mtime_ns, source_size, root_id
             FROM document WHERE docid = ?1",
            [docid],
            |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    SourceDocument {
                        source: MemorySource::Thread,
                        file: row.get(1)?,
                        relative_path: row.get(2)?,
                        title: row.get(3)?,
                        content: row.get(4)?,
                        mtime_ns: row.get(6)?,
                        size: row.get(7)?,
                        root_id: row.get(8)?,
                    },
                    row.get::<_, String>(5)?,
                ))
            },
        )
        .optional()?;
    let Some((label, mut doc, content_hash)) = doc else {
        return Ok(0);
    };
    let Some(source) = MemorySource::from_label(&label) else {
        return Ok(0);
    };
    doc.source = source;
    let chunks = chunk_markdown(&doc.content);
    insert_chunks(conn, docid, &doc, &content_hash, &chunks)?;
    Ok(chunks.len())
}

fn write_source_issues(
    conn: &Connection,
    source: MemorySource,
    issues: &[(String, IssueState, String)],
    now: &str,
) -> Result<()> {
    let first_seen: HashMap<String, String> = {
        let mut stmt = conn
            .prepare("SELECT relative_path, first_seen_at FROM source_issue WHERE source = ?1")?;
        let rows = stmt.query_map([source.label()], |row| Ok((row.get(0)?, row.get(1)?)))?;
        rows.collect::<rusqlite::Result<_>>()?
    };
    conn.execute(
        "DELETE FROM source_issue WHERE source = ?1",
        [source.label()],
    )?;
    let mut stmt = conn.prepare_cached(
        "INSERT INTO source_issue(source, relative_path, state, reason, first_seen_at, last_seen_at)
         VALUES(?1, ?2, ?3, ?4, ?5, ?6)",
    )?;
    for (relative_path, state, reason) in issues {
        let first = first_seen.get(relative_path).map_or(now, String::as_str);
        stmt.execute(params![
            source.label(),
            relative_path,
            state.label(),
            reason,
            first,
            now
        ])?;
    }
    Ok(())
}

/// Warnings for sources whose last scan could not read or see every file.
fn coverage_warnings(sources: &[SourceCoverage]) -> Vec<String> {
    let mut warnings = Vec::new();
    for coverage in sources {
        let kept = coverage.kept_without_read();
        if !coverage.root_present && kept > 0 {
            warnings.push(format!(
                "{} root is missing ({}); kept {kept} indexed documents unchanged",
                coverage.source, coverage.root
            ));
            continue;
        }
        if coverage.walk_errors > 0 {
            warnings.push(format!(
                "{}: {} directories could not be listed; documents under them were kept",
                coverage.source, coverage.walk_errors
            ));
        }
        let unread = coverage.stale + coverage.preserved + coverage.pending;
        if unread > 0 {
            let kinds = coverage
                .read_errors
                .iter()
                .map(|(kind, count)| format!("{kind}={count}"))
                .collect::<Vec<_>>()
                .join(", ");
            warnings.push(format!(
                "{}: {unread} files could not be read ({kinds}); kept the last indexed copy of {}, {} not indexed yet",
                coverage.source,
                coverage.stale + coverage.preserved,
                coverage.pending
            ));
        }
        if coverage.held > 0 {
            warnings.push(format!(
                "{}: mass-deletion guard kept {} documents whose files are gone ({}); they stay searchable. If the files come back, the next run clears this. If you removed them on purpose, run `zdx memory index --confirm-deletions {}`",
                coverage.source,
                coverage.held,
                coverage.held_reason.as_deref().unwrap_or("bulk deletion"),
                coverage.source
            ));
        }
    }
    warnings
}

fn display_file(source: MemorySource, relative_path: &str) -> String {
    match source {
        MemorySource::Thread => format!("thread://{relative_path}"),
        MemorySource::Note => format!("note://{relative_path}"),
    }
}

/// Root directory holding a source's canonical files.
fn source_root(source: MemorySource, memory_config: &MemoryConfig) -> PathBuf {
    match source {
        MemorySource::Thread => config::paths::thread_exports_dir(),
        MemorySource::Note => memory_config.effective_notes_path(),
    }
}

/// Turns an indexed hit into a caller-usable result: an absolute canonical
/// path, plus the thread id for thread hits.
fn search_result(
    hit: ChunkHit,
    query: &str,
    memory_config: &MemoryConfig,
) -> NativeMemorySearchResult {
    let thread_id = thread_id_from_export_file(&hit.file);
    let relative_path = hit
        .file
        .split_once("://")
        .map_or(hit.file.as_str(), |(_scheme, rest)| rest);
    let path = MemorySource::from_label(&hit.source).map_or_else(
        || relative_path.to_string(),
        |source| {
            source_root(source, memory_config)
                .join(relative_path)
                .to_string_lossy()
                .into_owned()
        },
    );

    NativeMemorySearchResult {
        source: hit.source,
        path,
        thread_id,
        title: hit.title,
        snippet: snippet(&hit.text, query),
        score: Some(hit.score),
    }
}

fn normalized_relative_path(root: &Path, path: &Path) -> Result<String> {
    let relative = path
        .strip_prefix(root)
        .with_context(|| format!("{} is outside {}", path.display(), root.display()))?;
    let mut parts = Vec::new();
    for component in relative.components() {
        match component {
            Component::Normal(part) => parts.push(part.to_string_lossy().to_string()),
            Component::CurDir => {}
            Component::ParentDir | Component::RootDir | Component::Prefix(_) => {
                bail!("rejected escaping memory path: {}", path.display());
            }
        }
    }
    if parts.is_empty() {
        bail!("empty memory relative path: {}", path.display());
    }
    Ok(parts.join("/"))
}

fn is_archive_or_trash_path(path: &str) -> bool {
    path.split('/')
        .any(|component| component == "@Archive" || component == "@Trash")
}

fn title_from_markdown(content: &str) -> Option<String> {
    content.lines().find_map(|line| {
        line.strip_prefix("# ")
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToOwned::to_owned)
    })
}

fn title_from_path(path: &str) -> Option<String> {
    Path::new(path)
        .file_stem()
        .map(|stem| stem.to_string_lossy().to_string())
        .filter(|s| !s.is_empty())
}

fn chunk_markdown(content: &str) -> Vec<String> {
    let mut chunks = Vec::new();
    let mut current = String::new();
    for paragraph in content.split("\n\n") {
        let paragraph = paragraph.trim();
        if paragraph.is_empty() {
            continue;
        }
        push_bounded_text(&mut chunks, &mut current, paragraph);
    }
    if !current.trim().is_empty() {
        chunks.push(current.trim().to_string());
    }
    chunks
}

fn push_bounded_text(chunks: &mut Vec<String>, current: &mut String, text: &str) {
    if text.len() > MAX_CHUNK_BYTES {
        if !current.trim().is_empty() {
            chunks.push(current.trim().to_string());
            current.clear();
        }
        let mut start = 0;
        while start < text.len() {
            let end = safe_end(text, start, (start + MAX_CHUNK_BYTES).min(text.len()));
            chunks.push(text[start..end].trim().to_string());
            start = end;
        }
        return;
    }
    if current.len() + text.len() + 2 > MAX_CHUNK_BYTES && !current.trim().is_empty() {
        chunks.push(current.trim().to_string());
        current.clear();
    }
    if !current.is_empty() {
        current.push_str("\n\n");
    }
    current.push_str(text);
}

fn safe_end(text: &str, start: usize, mut end: usize) -> usize {
    while end > start && !text.is_char_boundary(end) {
        end -= 1;
    }
    end.max(start + 1).min(text.len())
}

fn lexical_hits(
    conn: &Connection,
    query: &str,
    source: Option<MemorySource>,
    overfetch: usize,
) -> Result<Vec<ChunkHit>> {
    let mut hits = fts_hits(conn, query, source, overfetch).unwrap_or_default();
    // Rows of a retired source stay until the next index run removes them.
    hits.retain(|hit| MemorySource::from_label(&hit.source).is_some());
    if hits.len() < overfetch {
        let mut seen: HashSet<String> = hits.iter().map(|hit| hit.docid.clone()).collect();
        for hit in like_hits(conn, query, source, overfetch)? {
            if MemorySource::from_label(&hit.source).is_some() && seen.insert(hit.docid.clone()) {
                hits.push(hit);
            }
            if hits.len() >= overfetch {
                break;
            }
        }
    }
    Ok(hits)
}

fn fts_hits(
    conn: &Connection,
    query: &str,
    source: Option<MemorySource>,
    limit: usize,
) -> Result<Vec<ChunkHit>> {
    let Some(fts_query) = fts_query::or_prefix_match(query) else {
        return Ok(Vec::new());
    };
    let source_filter = source.map(MemorySource::label);
    let sql = if source_filter.is_some() {
        "SELECT f.docid, d.source, d.file, d.title, f.text, -bm25(chunk_fts) AS score, c.ordinal, d.source_mtime_ns \
         FROM chunk_fts f JOIN document d ON d.docid = f.docid JOIN chunk c ON c.chunk_id = f.chunk_id \
         WHERE chunk_fts MATCH ?1 AND d.source = ?2 ORDER BY bm25(chunk_fts) ASC LIMIT ?3"
    } else {
        "SELECT f.docid, d.source, d.file, d.title, f.text, -bm25(chunk_fts) AS score, c.ordinal, d.source_mtime_ns \
         FROM chunk_fts f JOIN document d ON d.docid = f.docid JOIN chunk c ON c.chunk_id = f.chunk_id \
         WHERE chunk_fts MATCH ?1 ORDER BY bm25(chunk_fts) ASC LIMIT ?3"
    };
    let mut stmt = conn.prepare(sql)?;
    let limit_i64 = i64::try_from(limit).unwrap_or(i64::MAX);
    let rows = if let Some(source_filter) = source_filter {
        stmt.query_map(
            params![fts_query, source_filter, limit_i64],
            chunk_hit_from_row,
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?
    } else {
        stmt.query_map(
            params![fts_query, rusqlite::types::Null, limit_i64],
            chunk_hit_from_row,
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?
    };
    Ok(rows)
}

fn like_hits(
    conn: &Connection,
    query: &str,
    source: Option<MemorySource>,
    limit: usize,
) -> Result<Vec<ChunkHit>> {
    let source_filter = source.map(MemorySource::label);
    let like = format!("%{}%", escape_like(query));
    let sql = if source_filter.is_some() {
        "SELECT c.docid, d.source, d.file, d.title, c.text, 0.1 AS score, c.ordinal, d.source_mtime_ns \
         FROM chunk c JOIN document d ON d.docid = c.docid \
         WHERE d.source = ?1 AND (c.text LIKE ?2 ESCAPE '\\' OR d.file LIKE ?2 ESCAPE '\\' OR d.title LIKE ?2 ESCAPE '\\') \
         ORDER BY d.file ASC, c.ordinal ASC LIMIT ?3"
    } else {
        "SELECT c.docid, d.source, d.file, d.title, c.text, 0.1 AS score, c.ordinal, d.source_mtime_ns \
         FROM chunk c JOIN document d ON d.docid = c.docid \
         WHERE c.text LIKE ?2 ESCAPE '\\' OR d.file LIKE ?2 ESCAPE '\\' OR d.title LIKE ?2 ESCAPE '\\' \
         ORDER BY d.file ASC, c.ordinal ASC LIMIT ?3"
    };
    let mut stmt = conn.prepare(sql)?;
    let limit_i64 = i64::try_from(limit).unwrap_or(i64::MAX);
    let rows = if let Some(source_filter) = source_filter {
        stmt.query_map(params![source_filter, like, limit_i64], chunk_hit_from_row)?
            .collect::<rusqlite::Result<Vec<_>>>()?
    } else {
        stmt.query_map(
            params![rusqlite::types::Null, like, limit_i64],
            chunk_hit_from_row,
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?
    };
    Ok(rows)
}

fn chunk_hit_from_row(row: &rusqlite::Row<'_>) -> rusqlite::Result<ChunkHit> {
    Ok(ChunkHit {
        docid: row.get(0)?,
        source: row.get(1)?,
        file: row.get(2)?,
        title: row.get(3)?,
        text: row.get(4)?,
        score: row.get(5)?,
        ordinal: row.get(6)?,
        mtime_ns: row.get(7)?,
    })
}

fn escape_like(value: &str) -> String {
    value
        .replace('\\', "\\\\")
        .replace('%', "\\%")
        .replace('_', "\\_")
}

fn snippet(text: &str, query: &str) -> String {
    let needle = query
        .split_whitespace()
        .next()
        .unwrap_or(query)
        .to_ascii_lowercase();
    let lower = text.to_ascii_lowercase();
    let start = lower.find(&needle).map_or(0, |idx| idx.saturating_sub(120));
    let end = (start + 320).min(text.len());
    let start = safe_boundary_floor(text, start);
    let end = safe_boundary_floor(text, end);
    let mut out = text[start..end]
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ");
    if start > 0 {
        out.insert(0, '…');
    }
    if end < text.len() {
        out.push('…');
    }
    out
}

fn safe_boundary_floor(text: &str, mut idx: usize) -> usize {
    while idx > 0 && !text.is_char_boundary(idx) {
        idx -= 1;
    }
    idx
}

fn native_docid(source: MemorySource, root_id: &str, relative_path: &str) -> String {
    let digest = sha256_hex(format!("{root_id}:{}:{relative_path}", source.label()).as_bytes());
    format!(
        "zdxmem:{DOCID_VERSION}:{}:{}",
        source.label(),
        &digest[..16]
    )
}

fn thread_id_from_export_file(file: &str) -> Option<String> {
    file.strip_prefix("thread://")
        .and_then(|path| path.strip_suffix(".md"))
        .map(ToOwned::to_owned)
}

fn replace_document(
    conn: &Connection,
    docid: &str,
    doc: &SourceDocument,
    content_hash: &str,
    generation: i64,
    indexed_at: &str,
) -> Result<()> {
    conn.execute(
        "INSERT INTO document(docid, source, file, relative_path, title, content, content_hash, source_mtime_ns, source_size, root_id, generation, indexed_at)
         VALUES(?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12)
         ON CONFLICT(docid) DO UPDATE SET
           source=excluded.source, file=excluded.file, relative_path=excluded.relative_path,
           title=excluded.title, content=excluded.content, content_hash=excluded.content_hash,
           source_mtime_ns=excluded.source_mtime_ns, source_size=excluded.source_size,
           root_id=excluded.root_id, generation=excluded.generation, indexed_at=excluded.indexed_at",
        params![
            docid,
            doc.source.label(),
            doc.file,
            doc.relative_path,
            doc.title,
            doc.content,
            content_hash,
            doc.mtime_ns,
            doc.size,
            doc.root_id,
            generation,
            indexed_at,
        ],
    )?;
    Ok(())
}

/// Inserts a document's chunks. Callers clear old chunks first
/// (`clear_documents`).
fn insert_chunks(
    conn: &Connection,
    docid: &str,
    doc: &SourceDocument,
    content_hash: &str,
    chunks: &[String],
) -> Result<()> {
    let mut chunk_stmt = conn.prepare_cached(
        "INSERT INTO chunk(chunk_id, docid, source, ordinal, text, content_hash) VALUES(?1, ?2, ?3, ?4, ?5, ?6)",
    )?;
    let mut fts_stmt = conn.prepare_cached(
        "INSERT INTO chunk_fts(chunk_id, docid, source, title, path, text) VALUES(?1, ?2, ?3, ?4, ?5, ?6)",
    )?;
    for (idx, text) in chunks.iter().enumerate() {
        let chunk_id = format!("{docid}:{}", idx + 1);
        let ordinal = i64::try_from(idx).unwrap_or(i64::MAX);
        chunk_stmt.execute(params![
            chunk_id,
            docid,
            doc.source.label(),
            ordinal,
            text,
            content_hash
        ])?;
        fts_stmt.execute(params![
            chunk_id,
            docid,
            doc.source.label(),
            doc.title,
            doc.file,
            text,
        ])?;
    }
    Ok(())
}

fn open_cache(path: &Path) -> Result<Connection> {
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent).context("create cache directory")?;
    }
    match try_open_cache(path) {
        Ok(conn) => Ok(conn),
        Err(err) if is_cache_corruption(&err) => {
            let _ = fs::remove_file(path);
            let _ = fs::remove_file(path.with_extension("sqlite-wal"));
            let _ = fs::remove_file(path.with_extension("sqlite-shm"));
            try_open_cache(path).context("recreate native memory cache")
        }
        Err(err) => Err(err),
    }
}

fn open_existing_cache(path: &Path) -> Result<Connection> {
    if !path.exists() {
        bail!("native memory index is missing; run `zdx memory index`");
    }
    let conn = try_open_cache(path)?;
    let version = read_meta(&conn, "schema_version")?;
    if version.as_deref() != Some(SCHEMA_VERSION) {
        bail!("native memory index schema is incompatible; run `zdx memory index --rebuild`");
    }
    Ok(conn)
}

fn try_open_cache(path: &Path) -> Result<Connection> {
    let conn = Connection::open(path)?;
    conn.execute_batch("PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA foreign_keys=ON;")?;
    // No `integrity_check` here: it scans every page, which costs seconds
    // once the index reaches a few hundred MB and every search pays it. The
    // schema statement below fails with a corruption code on a broken file,
    // which is what `is_cache_corruption` recovers from.
    conn.execute_batch(CREATE_META_SQL)?;
    Ok(conn)
}

fn is_cache_corruption(err: &anyhow::Error) -> bool {
    err.downcast_ref::<rusqlite::Error>().is_some_and(|e| {
        matches!(
            e,
            rusqlite::Error::SqliteFailure(ffi, _)
                if matches!(
                    ffi.code,
                    rusqlite::ErrorCode::NotADatabase | rusqlite::ErrorCode::DatabaseCorrupt
                )
        )
    })
}

/// Creates missing tables. Only a schema version change drops data: that
/// would also drop the last readable copy of files that cannot be read now,
/// so add tables and columns in place instead of bumping `SCHEMA_VERSION`.
fn ensure_schema(conn: &Connection) -> Result<()> {
    let version_ok = read_meta(conn, "schema_version")?.as_deref() == Some(SCHEMA_VERSION);
    if !version_ok {
        conn.execute_batch(
            "DROP TABLE IF EXISTS chunk_fts;
             DROP TABLE IF EXISTS chunk;
             DROP TABLE IF EXISTS document;
             DROP TABLE IF EXISTS embedding_profile;
             DROP TABLE IF EXISTS embedding_vector;
             DROP TABLE IF EXISTS chunk_vector;
             DELETE FROM source_issue;",
        )?;
    }
    conn.execute_batch(CREATE_DATA_SQL)?;
    write_meta(conn, "schema_version", SCHEMA_VERSION)?;
    Ok(())
}

fn next_generation(conn: &Connection) -> Result<i64> {
    Ok(read_meta(conn, "generation")?
        .and_then(|value| value.parse::<i64>().ok())
        .unwrap_or(0)
        + 1)
}

fn read_meta(conn: &Connection, key: &str) -> Result<Option<String>> {
    conn.query_row("SELECT value FROM cache_meta WHERE key = ?1", [key], |r| {
        r.get::<_, String>(0)
    })
    .optional()
    .map_err(Into::into)
}

fn write_meta(conn: &Connection, key: &str, value: &str) -> Result<()> {
    conn.execute(
        "INSERT INTO cache_meta(key, value) VALUES(?1, ?2) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
        (key, value),
    )?;
    Ok(())
}

fn write_meta_tx(conn: &Connection, key: &str, value: &str) -> Result<()> {
    write_meta(conn, key, value)
}

/// Stored documents of one source, keyed by docid (no content).
fn load_existing_documents(
    conn: &Connection,
    source: MemorySource,
) -> Result<HashMap<String, ExistingDoc>> {
    let mut stmt = conn.prepare(
        "SELECT docid, relative_path, source_mtime_ns, source_size, content_hash
         FROM document WHERE source = ?1",
    )?;
    let rows = stmt.query_map([source.label()], |row| {
        Ok((
            row.get::<_, String>(0)?,
            ExistingDoc {
                relative_path: row.get(1)?,
                token: (row.get(2)?, row.get(3)?),
                content_hash: row.get(4)?,
            },
        ))
    })?;
    rows.collect::<rusqlite::Result<HashMap<_, _>>>()
        .map_err(Into::into)
}

fn count_rows(conn: &Connection, table: &str) -> Result<usize> {
    let sql = format!("SELECT COUNT(*) FROM {table}");
    let count: i64 = conn.query_row(&sql, [], |row| row.get(0))?;
    Ok(usize::try_from(count).unwrap_or(usize::MAX))
}

fn memory_db_path() -> PathBuf {
    config::paths::zdx_home()
        .join("cache")
        .join("memory.sqlite")
}

fn lock_path() -> PathBuf {
    config::paths::zdx_home().join("cache").join("memory.lock")
}

struct IndexLock {
    path: PathBuf,
}

impl IndexLock {
    fn acquire() -> Result<Self> {
        let path = lock_path();
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent).context("create memory lock directory")?;
        }
        match fs::OpenOptions::new()
            .create_new(true)
            .write(true)
            .open(&path)
        {
            Ok(_) => Ok(Self { path }),
            Err(err) if err.kind() == std::io::ErrorKind::AlreadyExists => {
                if is_stale_lock(&path) {
                    let _ = fs::remove_file(&path);
                    return Self::acquire();
                }
                bail!(
                    "native memory index is already building (lock: {})",
                    path.display()
                );
            }
            Err(err) => Err(err).context("create native memory lock"),
        }
    }
}

impl Drop for IndexLock {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.path);
    }
}

fn is_stale_lock(path: &Path) -> bool {
    fs::metadata(path)
        .and_then(|metadata| metadata.modified())
        .ok()
        .and_then(|modified| modified.elapsed().ok())
        .is_some_and(|age| age > LOCK_STALE_AFTER)
}

/// Size of the documents an index run (re)writes, for the embedding preflight.
#[derive(Default)]
struct PreflightTally {
    chunks: usize,
    estimated_tokens: u64,
    sources: BTreeSet<&'static str>,
}

impl PreflightTally {
    fn add(
        &mut self,
        doc: &SourceDocument,
        chunks: usize,
        profile: Option<&ResolvedEmbeddingProfile>,
    ) {
        if profile.is_some_and(|profile| !profile.sources.contains(&doc.source)) {
            return;
        }
        self.chunks += chunks;
        self.estimated_tokens += estimate_tokens(&doc.content);
        self.sources.insert(doc.source.label());
    }
}

fn embedding_preflight(
    memory_config: &MemoryConfig,
    tally: &PreflightTally,
    requested: bool,
    dry_run: bool,
) -> EmbeddingIndexSummary {
    let profile = memory_config
        .embeddings
        .as_ref()
        .and_then(|cfg| resolve_embedding_profile(cfg).ok());
    let chunks = tally.chunks;
    let estimated_tokens = tally.estimated_tokens;
    let sources = profile.as_ref().map_or_else(
        || {
            tally
                .sources
                .iter()
                .map(|label| (*label).to_string())
                .collect()
        },
        |profile| {
            profile
                .sources
                .iter()
                .map(|source| source.label().to_string())
                .collect()
        },
    );

    match profile {
        Some(profile) => EmbeddingIndexSummary {
            state: MemoryState::Unprobed,
            dry_run,
            provider: Some(profile.provider_id.clone()),
            endpoint_host: Some(profile.endpoint_host()),
            model: Some(profile.model.clone()),
            sources,
            chunks,
            pending_inputs: 0,
            cached_inputs: 0,
            estimated_tokens,
            estimated_usd: Some(profile.estimate_usd(estimated_tokens)),
            actual_tokens: None,
            actual_usd: None,
            detail: Some(if requested {
                "preflight only; hosted embedding runs report per-input pending/cached counts"
                    .to_string()
            } else {
                "embeddings configured but not requested; pass --embed to embed".to_string()
            }),
        },
        None => EmbeddingIndexSummary {
            state: MemoryState::NotConfigured,
            dry_run,
            provider: None,
            endpoint_host: None,
            model: None,
            sources,
            chunks,
            pending_inputs: 0,
            cached_inputs: 0,
            estimated_tokens,
            estimated_usd: None,
            actual_tokens: None,
            actual_usd: None,
            detail: Some(if requested {
                "hosted embeddings are not configured; set [memory.embeddings] (provider, model, sources, usd_per_million_tokens, max_run_tokens) to approve corpus upload"
            } else {
                "embeddings not requested"
            }
            .to_string()),
        },
    }
}

/// Resolved, validated hosted-embedding profile.
#[derive(Debug, Clone)]
struct ResolvedEmbeddingProfile {
    provider_id: String,
    model: String,
    base_url: String,
    api_key_env: &'static str,
    dimensions: Option<u32>,
    sources: Vec<MemorySource>,
    /// Labels of removed sources still listed in the config; ignored.
    retired_sources: Vec<String>,
    usd_per_million_tokens: f64,
    max_run_tokens: u64,
    /// Fingerprint over every input-affecting profile field; vectors are keyed
    /// by `(input_hash, fingerprint)` so profile changes re-embed cleanly.
    fingerprint: String,
}

impl ResolvedEmbeddingProfile {
    fn endpoint_host(&self) -> String {
        url::Url::parse(&self.base_url)
            .ok()
            .and_then(|url| url.host_str().map(ToOwned::to_owned))
            .unwrap_or_else(|| self.base_url.clone())
    }

    fn estimate_usd(&self, tokens: u64) -> f64 {
        #[allow(clippy::cast_precision_loss)]
        {
            tokens as f64 / 1_000_000.0 * self.usd_per_million_tokens
        }
    }

    fn api_key(&self) -> Result<String> {
        std::env::var(self.api_key_env).with_context(|| {
            format!(
                "missing {} for embedding provider '{}'",
                self.api_key_env, self.provider_id
            )
        })
    }
}

fn resolve_embedding_profile(
    cfg: &crate::config::MemoryEmbeddingsConfig,
) -> Result<ResolvedEmbeddingProfile> {
    let kind = crate::providers::provider_kind_from_id(&cfg.provider)
        .with_context(|| format!("unknown embedding provider '{}'", cfg.provider))?;
    let api_key_env = kind
        .api_key_env_var()
        .with_context(|| format!("provider '{}' has no API key env var", cfg.provider))?;
    let base_url = cfg
        .base_url
        .clone()
        .unwrap_or_else(|| kind.default_base_url().to_string());
    if cfg.model.trim().is_empty() {
        bail!("[memory.embeddings] model must not be blank");
    }
    let mut sources = Vec::new();
    let mut retired_sources = Vec::new();
    for label in &cfg.sources {
        if RETIRED_SOURCES.contains(&label.as_str()) {
            retired_sources.push(label.clone());
            continue;
        }
        let source = MemorySource::from_label(label)
            .with_context(|| format!("invalid [memory.embeddings] source '{label}'"))?;
        if !sources.contains(&source) {
            sources.push(source);
        }
    }
    if sources.is_empty() {
        bail!("[memory.embeddings] sources must list at least one of thread, note");
    }
    if cfg.usd_per_million_tokens <= 0.0 {
        bail!("[memory.embeddings] usd_per_million_tokens must be positive");
    }
    if cfg.max_run_tokens == 0 {
        bail!("[memory.embeddings] max_run_tokens must be positive");
    }

    let fingerprint = sha256_hex(
        format!(
            "embed-v1|{}|{}|{}|{}|{}|input-text-v1",
            cfg.provider,
            base_url,
            cfg.model,
            cfg.dimensions.map_or_else(String::new, |d| d.to_string()),
            CHUNKER_VERSION,
        )
        .as_bytes(),
    );

    Ok(ResolvedEmbeddingProfile {
        provider_id: cfg.provider.clone(),
        model: cfg.model.clone(),
        base_url,
        api_key_env,
        dimensions: cfg.dimensions,
        sources,
        retired_sources,
        usd_per_million_tokens: cfg.usd_per_million_tokens,
        max_run_tokens: cfg.max_run_tokens,
        fingerprint,
    })
}

const EMBED_BATCH_INPUTS: usize = 64;
const EMBED_BATCH_BYTES: usize = 100_000;

/// Embeds pending memory chunks with the configured hosted profile.
///
/// Vectors are stored by `(input_hash, profile_fingerprint)`, so unchanged
/// inputs are never re-purchased and interrupted runs resume where they
/// stopped. Provider calls happen outside `SQLite` transactions; each completed
/// batch persists in a short transaction. Agent tool calls never reach this
/// function — only `zdx memory index --embed` does.
///
/// # Errors
/// Returns an error when the profile is missing/invalid, the lexical index is
/// absent, budgets would be exceeded, or provider calls fail.
pub async fn embed_memory(
    memory_config: &MemoryConfig,
    dry_run: bool,
) -> Result<EmbeddingIndexSummary> {
    let Some(cfg) = memory_config.embeddings.as_ref() else {
        bail!(
            "hosted embeddings are not configured; set [memory.embeddings] (provider, model, sources, usd_per_million_tokens, max_run_tokens) in config.toml to approve corpus upload"
        );
    };
    let profile = resolve_embedding_profile(cfg)?;

    let conn = open_existing_cache(&memory_db_path())
        .context("hosted embeddings require the lexical index; run `zdx memory index` first")?;

    // Collect allowlisted chunks and dedupe identical inputs by content hash.
    let source_labels: Vec<String> = profile
        .sources
        .iter()
        .map(|source| source.label().to_string())
        .collect();
    let (chunk_hashes, input_texts) = collect_embedding_inputs(&conn, &source_labels)?;

    let existing: HashSet<String> = {
        let mut stmt =
            conn.prepare("SELECT input_hash FROM embedding_vector WHERE profile_fingerprint = ?1")?;
        let rows = stmt.query_map([&profile.fingerprint], |row| row.get::<_, String>(0))?;
        rows.collect::<rusqlite::Result<HashSet<_>>>()?
    };

    let pending: Vec<(&String, &String)> = input_texts
        .iter()
        .filter(|(hash, _)| !existing.contains(*hash))
        .collect();
    let cached_inputs = input_texts.len() - pending.len();
    let estimated_tokens: u64 = pending.iter().map(|(_, text)| estimate_tokens(text)).sum();
    let estimated_usd = profile.estimate_usd(estimated_tokens);

    let over_budget = estimated_tokens > profile.max_run_tokens;

    let mut summary = EmbeddingIndexSummary {
        state: MemoryState::Partial,
        dry_run,
        provider: Some(profile.provider_id.clone()),
        endpoint_host: Some(profile.endpoint_host()),
        model: Some(profile.model.clone()),
        sources: source_labels.clone(),
        chunks: chunk_hashes.len(),
        pending_inputs: pending.len(),
        cached_inputs,
        estimated_tokens,
        estimated_usd: Some(estimated_usd),
        actual_tokens: None,
        actual_usd: None,
        detail: None,
    };

    if dry_run {
        summary.state = if pending.is_empty() {
            MemoryState::Ready
        } else {
            MemoryState::Partial
        };
        summary.detail = Some(if over_budget {
            format!(
                "over budget: estimated {estimated_tokens} tokens (~${estimated_usd:.4}) exceeds max_run_tokens={}; a non-dry-run would refuse to upload",
                profile.max_run_tokens
            )
        } else {
            format!(
                "dry run: no provider calls were made; a non-dry-run would embed {} inputs (pricing source: config usd_per_million_tokens={})",
                pending.len(),
                profile.usd_per_million_tokens
            )
        });
        return Ok(summary);
    }

    if over_budget {
        bail!(
            "refusing hosted embedding run: conservative estimate {estimated_tokens} tokens (~${estimated_usd:.4}) exceeds configured budget (max_run_tokens={}); raise the budget or narrow [memory.embeddings] sources",
            profile.max_run_tokens
        );
    }
    let api_key = profile.api_key()?;
    let actual_tokens = run_embedding_batches(&conn, &profile, &api_key, &pending).await?;
    let complete = finalize_embedding_run(
        &conn,
        &profile,
        &chunk_hashes,
        &source_labels,
        actual_tokens,
    )?;

    summary.state = if complete {
        MemoryState::Ready
    } else {
        MemoryState::Partial
    };
    summary.actual_tokens = Some(actual_tokens);
    summary.actual_usd = Some(profile.estimate_usd(actual_tokens));
    summary.detail = Some(format!(
        "embedded {} inputs, reused {} cached (pricing source: config usd_per_million_tokens={})",
        summary.pending_inputs, summary.cached_inputs, profile.usd_per_million_tokens
    ));
    Ok(summary)
}

/// Chunk `(chunk_id, input_hash)` pairs for the embedding scope.
type ChunkHashRows = Vec<(String, String)>;

/// Loads allowlisted chunk `(chunk_id, input_hash)` pairs plus the deduped
/// `input_hash -> text` map for embedding.
fn collect_embedding_inputs(
    conn: &Connection,
    source_labels: &[String],
) -> Result<(ChunkHashRows, BTreeMap<String, String>)> {
    let placeholders = vec!["?"; source_labels.len()].join(", ");
    let sql = format!(
        "SELECT chunk_id, text FROM chunk WHERE source IN ({placeholders}) ORDER BY chunk_id"
    );
    let mut stmt = conn.prepare(&sql)?;
    let rows = stmt.query_map(rusqlite::params_from_iter(source_labels.iter()), |row| {
        Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
    })?;

    let mut input_texts: BTreeMap<String, String> = BTreeMap::new();
    let mut chunk_hashes: Vec<(String, String)> = Vec::new();
    for row in rows {
        let (chunk_id, text) = row?;
        let hash = sha256_hex(text.as_bytes());
        chunk_hashes.push((chunk_id, hash.clone()));
        input_texts.entry(hash).or_insert(text);
    }
    Ok((chunk_hashes, input_texts))
}

/// Calls the provider in bounded batches outside `SQLite` transactions and
/// persists each completed batch in a short transaction, so interrupted runs
/// resume without repurchasing stored vectors. Returns provider-reported
/// tokens.
async fn run_embedding_batches(
    conn: &Connection,
    profile: &ResolvedEmbeddingProfile,
    api_key: &str,
    pending: &[(&String, &String)],
) -> Result<u64> {
    let mut batches: Vec<Vec<(&String, &String)>> = Vec::new();
    let mut batch: Vec<(&String, &String)> = Vec::new();
    let mut batch_bytes = 0usize;
    for item in pending {
        if !batch.is_empty()
            && (batch.len() >= EMBED_BATCH_INPUTS || batch_bytes + item.1.len() > EMBED_BATCH_BYTES)
        {
            batches.push(std::mem::take(&mut batch));
            batch_bytes = 0;
        }
        batch_bytes += item.1.len();
        batch.push(*item);
    }
    if !batch.is_empty() {
        batches.push(batch);
    }

    let mut actual_tokens: u64 = 0;
    for batch in batches {
        let inputs: Vec<String> = batch.iter().map(|(_, text)| (*text).clone()).collect();
        let response = embed_batch_with_retry(profile, api_key, &inputs).await?;
        actual_tokens += response.prompt_tokens.unwrap_or(0);

        let created_at = now_rfc3339();
        let tx = conn.unchecked_transaction()?;
        {
            let mut stmt = tx.prepare_cached(
                "INSERT OR REPLACE INTO embedding_vector(input_hash, profile_fingerprint, dims, vector, created_at)
                 VALUES(?1, ?2, ?3, ?4, ?5)",
            )?;
            for ((hash, _), vector) in batch.iter().zip(response.vectors) {
                let normalized = normalize_vector(vector);
                stmt.execute(params![
                    hash,
                    profile.fingerprint,
                    i64::try_from(normalized.len()).unwrap_or(i64::MAX),
                    encode_vector(&normalized),
                    created_at,
                ])?;
            }
        }
        tx.commit()?;
    }
    Ok(actual_tokens)
}

/// One embeddings API batch with bounded retries on transient failures
/// (HTTP 5xx/429 and transport errors); non-transient errors abort the run,
/// which resumes later without repurchasing persisted batches.
async fn embed_batch_with_retry(
    profile: &ResolvedEmbeddingProfile,
    api_key: &str,
    inputs: &[String],
) -> Result<crate::providers::embeddings::EmbeddingsResponse> {
    const MAX_ATTEMPTS: u32 = 4;
    let mut delay = Duration::from_secs(2);
    let mut attempt = 1;
    loop {
        let result =
            crate::providers::embeddings::embed(&crate::providers::embeddings::EmbeddingsRequest {
                base_url: &profile.base_url,
                api_key,
                model: &profile.model,
                dimensions: profile.dimensions,
                inputs,
            })
            .await;
        match result {
            Ok(response) => return Ok(response),
            Err(err) if attempt < MAX_ATTEMPTS && is_transient_embed_error(&err) => {
                tracing::warn!(attempt, error = %format!("{err:#}"), "transient embeddings failure; retrying");
                tokio::time::sleep(delay).await;
                delay *= 2;
                attempt += 1;
            }
            Err(err) => return Err(err),
        }
    }
}

fn is_transient_embed_error(err: &anyhow::Error) -> bool {
    let message = format!("{err:#}");
    if message.contains("send embeddings request") {
        return true;
    }
    let has_status = ["with 500", "with 502", "with 503", "with 504", "with 429"]
        .iter()
        .any(|status| message.contains(status));
    // A 429 for an exhausted account or billing problem never clears on retry.
    has_status
        && crate::providers::ProviderError::new(
            crate::providers::ProviderErrorKind::HttpStatus,
            message,
        )
        .is_retryable()
}

/// Chunks per source, and how many have a vector for `fingerprint`.
fn embedding_coverage(
    conn: &Connection,
    fingerprint: &str,
) -> Result<BTreeMap<String, (usize, usize)>> {
    let mut stmt = conn.prepare(
        "SELECT c.source, COUNT(*), COALESCE(SUM(v.input_hash IS NOT NULL), 0)
         FROM chunk c
         LEFT JOIN chunk_vector cv ON cv.chunk_id = c.chunk_id AND cv.profile_fingerprint = ?1
         LEFT JOIN embedding_vector v ON v.input_hash = cv.input_hash AND v.profile_fingerprint = ?1
         GROUP BY c.source",
    )?;
    let rows = stmt.query_map([fingerprint], |row| {
        Ok((
            row.get::<_, String>(0)?,
            (
                usize::try_from(row.get::<_, i64>(1)?).unwrap_or(0),
                usize::try_from(row.get::<_, i64>(2)?).unwrap_or(0),
            ),
        ))
    })?;
    rows.collect::<rusqlite::Result<_>>().map_err(Into::into)
}

/// Keeps `embedding_complete` true only while every allowlisted chunk has a
/// vector for the stored profile. Lexical runs that change chunks clear it;
/// with a matching profile configured it is recomputed exactly.
fn refresh_embedding_complete(
    conn: &Connection,
    profile: Option<&ResolvedEmbeddingProfile>,
    chunks_changed: bool,
) -> Result<()> {
    let stored = read_meta(conn, "embedding_fingerprint")?;
    match profile.filter(|profile| stored.as_deref() == Some(profile.fingerprint.as_str())) {
        Some(profile) => {
            let coverage = embedding_coverage(conn, &profile.fingerprint)?;
            let complete = profile.sources.iter().all(|source| {
                coverage
                    .get(source.label())
                    .is_none_or(|(total, covered)| covered >= total)
            });
            write_meta(conn, "embedding_complete", if complete { "1" } else { "0" })
        }
        None if chunks_changed => write_meta(conn, "embedding_complete", "0"),
        None => Ok(()),
    }
}

/// Refreshes chunk-to-vector mappings, drops stale rows/orphan vectors, and/// records coverage state. Returns whether allowlisted coverage is complete.
fn finalize_embedding_run(
    conn: &Connection,
    profile: &ResolvedEmbeddingProfile,
    chunk_hashes: &[(String, String)],
    source_labels: &[String],
    actual_tokens: u64,
) -> Result<bool> {
    let tx = conn.unchecked_transaction()?;
    {
        let mut stmt = tx.prepare_cached(
            "INSERT OR REPLACE INTO chunk_vector(chunk_id, input_hash, profile_fingerprint) VALUES(?1, ?2, ?3)",
        )?;
        for (chunk_id, hash) in chunk_hashes {
            stmt.execute(params![chunk_id, hash, profile.fingerprint])?;
        }
    }
    tx.execute(
        "DELETE FROM chunk_vector WHERE chunk_id NOT IN (SELECT chunk_id FROM chunk)",
        [],
    )?;
    tx.execute(
        "DELETE FROM embedding_vector WHERE NOT EXISTS (
             SELECT 1 FROM chunk_vector cv
             WHERE cv.input_hash = embedding_vector.input_hash
               AND cv.profile_fingerprint = embedding_vector.profile_fingerprint
         )",
        [],
    )?;
    let covered: i64 = tx.query_row(
        "SELECT COUNT(*) FROM chunk_vector cv
         JOIN embedding_vector v ON v.input_hash = cv.input_hash AND v.profile_fingerprint = ?1
         WHERE cv.profile_fingerprint = ?1",
        [&profile.fingerprint],
        |row| row.get(0),
    )?;
    let complete = usize::try_from(covered).unwrap_or(0) >= chunk_hashes.len();
    write_meta(&tx, "embedding_fingerprint", &profile.fingerprint)?;
    write_meta(&tx, "embedding_complete", if complete { "1" } else { "0" })?;
    write_meta(&tx, "embedding_sources", &source_labels.join(","))?;
    write_meta(&tx, "embedding_last_run_at", &now_rfc3339())?;
    write_meta(
        &tx,
        "embedding_last_actual_tokens",
        &actual_tokens.to_string(),
    )?;
    tx.commit()?;
    Ok(complete)
}

fn estimate_tokens(text: &str) -> u64 {
    u64::try_from(text.len().div_ceil(4))
        .unwrap_or(u64::MAX)
        .max(1)
}

fn normalize_vector(mut vector: Vec<f32>) -> Vec<f32> {
    let norm = vector.iter().map(|v| v * v).sum::<f32>().sqrt();
    if norm > 0.0 {
        for value in &mut vector {
            *value /= norm;
        }
    }
    vector
}

fn encode_vector(vector: &[f32]) -> Vec<u8> {
    let mut bytes = Vec::with_capacity(vector.len() * 4);
    for value in vector {
        bytes.extend_from_slice(&value.to_le_bytes());
    }
    bytes
}

fn decode_vector(bytes: &[u8]) -> Vec<f32> {
    bytes
        .chunks_exact(4)
        .map(|chunk| f32::from_le_bytes([chunk[0], chunk[1], chunk[2], chunk[3]]))
        .collect()
}

fn dot(a: &[f32], b: &[f32]) -> f32 {
    a.iter().zip(b).map(|(x, y)| x * y).sum()
}

fn mtime_nanos(modified: Option<SystemTime>) -> i64 {
    modified
        .and_then(|t| t.duration_since(SystemTime::UNIX_EPOCH).ok())
        .map_or(0, |d| i64::try_from(d.as_nanos()).unwrap_or(i64::MAX))
}

fn format_system_time(time: SystemTime) -> String {
    let datetime: DateTime<Utc> = time.into();
    datetime.to_rfc3339_opts(SecondsFormat::Secs, true)
}

fn now_rfc3339() -> String {
    Utc::now().to_rfc3339_opts(SecondsFormat::Secs, true)
}

fn sha256_hex(bytes: &[u8]) -> String {
    format!("{:x}", Sha256::digest(bytes))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn chunking_bounds_long_text() {
        let content = "a".repeat(MAX_CHUNK_BYTES * 2 + 10);
        let chunks = chunk_markdown(&content);
        assert!(chunks.len() >= 2);
        assert!(chunks.iter().all(|chunk| chunk.len() <= MAX_CHUNK_BYTES));
    }

    #[test]
    fn archive_and_trash_are_excluded() {
        assert!(is_archive_or_trash_path("Foo/@Archive/Bar.md"));
        assert!(is_archive_or_trash_path("@Trash/Bar.md"));
        assert!(!is_archive_or_trash_path("Foo/Bar.md"));
    }

    #[test]
    fn mass_deletion_guard_boundaries() {
        // Nothing vanished.
        assert!(!holds_deletions(0, 0));
        assert!(!holds_deletions(0, 10));
        // Every stored document vanished: held at any size.
        assert!(holds_deletions(1, 1));
        assert!(holds_deletions(3, 3));
        // Small sources: fewer than five and not all is ordinary cleanup.
        assert!(!holds_deletions(2, 3));
        assert!(!holds_deletions(4, 5));
        assert!(!holds_deletions(4, 18));
        // Five or more and at least 20%.
        assert!(holds_deletions(5, 6));
        assert!(holds_deletions(5, 18));
        assert!(holds_deletions(5, 25));
        assert!(!holds_deletions(5, 26));
        assert!(!holds_deletions(19, 100));
        assert!(holds_deletions(20, 100));
        assert!(!holds_deletions(66, 333));
        assert!(holds_deletions(67, 333));
        assert!(!holds_deletions(2473, 12_369));
        assert!(holds_deletions(2474, 12_369));
    }

    fn embeddings_config(sources: &[&str]) -> crate::config::MemoryEmbeddingsConfig {
        crate::config::MemoryEmbeddingsConfig {
            provider: "openai".to_string(),
            model: "test-embed".to_string(),
            base_url: None,
            dimensions: None,
            sources: sources.iter().map(ToString::to_string).collect(),
            usd_per_million_tokens: 0.02,
            max_run_tokens: 1_000,
        }
    }

    #[test]
    fn retired_calendar_source_in_embedding_config_is_ignored() {
        let profile = resolve_embedding_profile(&embeddings_config(&["note", "calendar"])).unwrap();
        assert_eq!(profile.sources, vec![MemorySource::Note]);
        assert_eq!(profile.retired_sources, vec!["calendar".to_string()]);
        assert!(retired_sources_note(&profile).unwrap().contains("calendar"));

        assert!(resolve_embedding_profile(&embeddings_config(&["calendar"])).is_err());
        assert!(resolve_embedding_profile(&embeddings_config(&["bogus"])).is_err());
    }

    /// A store written before `calendar` was removed keeps working: its rows
    /// are hidden from search at once and removed by the next index run,
    /// without a rebuild and without touching notes or threads.
    #[test]
    fn retired_calendar_rows_are_hidden_then_purged() {
        let home = crate::test_support::temp_zdx_home();
        let notes = home.path().join("memory").join("Notes");
        fs::create_dir_all(&notes).unwrap();
        fs::write(notes.join("Tern.md"), "# Tern\n\nsandwich tern colony\n").unwrap();
        let memory_config = MemoryConfig::default();
        index_memory(&memory_config, NativeMemoryIndexOptions::default()).unwrap();

        let conn = open_existing_cache(&memory_db_path()).unwrap();
        let legacy = SourceDocument {
            source: MemorySource::Note,
            file: "calendar://2026-08-01.md".to_string(),
            relative_path: "2026-08-01.md".to_string(),
            title: Some("2026-08-01".to_string()),
            content: "tern sighting in the daily log".to_string(),
            mtime_ns: 1,
            size: 1,
            root_id: "legacy".to_string(),
        };
        // Every calendar row at once: purging a retired source is not a
        // disappearance, so the mass-deletion guard never holds it.
        for index in 0..8 {
            let docid = format!("zdxmem:v1:calendar:{index:016}");
            replace_document(&conn, &docid, &legacy, "hash", 1, "2026-08-01T00:00:00Z").unwrap();
            insert_chunks(
                &conn,
                &docid,
                &legacy,
                "hash",
                &chunk_markdown(&legacy.content),
            )
            .unwrap();
        }
        conn.execute_batch(
            "UPDATE document SET source = 'calendar' WHERE docid LIKE 'zdxmem:v1:calendar:%';
             UPDATE chunk SET source = 'calendar' WHERE docid LIKE 'zdxmem:v1:calendar:%';
             UPDATE chunk_fts SET source = 'calendar' WHERE docid LIKE 'zdxmem:v1:calendar:%';",
        )
        .unwrap();
        drop(conn);

        let search = |query: &str| {
            search_memory(&NativeMemorySearchOptions {
                query: query.to_string(),
                limit: 10,
                strategy: None,
                source: None,
                intent: None,
                candidate_limit: None,
                exclude_thread_id: None,
            })
            .unwrap()
        };
        let before = search("tern");
        assert_eq!(before.results.len(), 1);
        assert_eq!(before.results[0].source, "note");
        assert!(
            memory_status(&memory_config)
                .unwrap()
                .warnings
                .iter()
                .any(|warning| warning.contains("retired memory sources"))
        );

        let summary = index_memory(&memory_config, NativeMemoryIndexOptions::default()).unwrap();
        assert_eq!(summary.documents_removed, 8);
        assert!(summary.sources.iter().all(|source| source.held == 0));
        assert!(
            summary
                .warnings
                .iter()
                .any(|w| w.contains("removed 8 documents"))
        );
        let conn = open_existing_cache(&memory_db_path()).unwrap();
        assert_eq!(retired_document_count(&conn).unwrap(), 0);
        let leftover: i64 = conn
            .query_row(
                "SELECT (SELECT COUNT(*) FROM chunk WHERE source = 'calendar')
                      + (SELECT COUNT(*) FROM chunk_fts WHERE source = 'calendar')",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(leftover, 0);
        assert_eq!(search("tern").results.len(), 1);
    }
}
