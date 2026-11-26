---
name: memory
description: "Use for memory-related tasks: saved notes, factual questions that may already be documented, past discussions, and saving durable information. Use when the user asks 'what did I save about X', 'find my note on X', 'what did we decide about X', or 'remember X'. Covers which search tool to use (Memory_Search for notes and older thread content, Thread_Search for dates and recent conversations), note-saving, and filing conventions."
---

# Memory

Use ZDX's native memory tools and the user's markdown notes under `$ZDX_MEMORY_ROOT`.

This skill is about routing, note-saving, and filing conventions. It is not the search implementation and does not replace `Memory_Search` / `Thread_Search`.

Follow the existing note structure you find in memory.

## Paths

- Memory root: `$ZDX_MEMORY_ROOT`
- Notes: `$ZDX_MEMORY_ROOT/Notes`
- Memory index: `$ZDX_MEMORY_ROOT/Notes/MEMORY.md`

Memory discovery is backed by ZDX's native SQLite index. Prefer memory tools before raw file searches.

- Use `$ZDX_MEMORY_ROOT` directly in tool arguments.
- Treat `$ZDX_MEMORY_ROOT` as a container directory, not a note location.
- Do not create `.md` files directly under `$ZDX_MEMORY_ROOT`; put notes under `Notes/`.
- Ignore `@Archive/` and `@Trash/` unless the user asks.
- Do not guess alternate memory locations; derive from `$ZDX_MEMORY_ROOT`.

## Default workflow

1. Check the embedded `<memory_index>` block to find likely notes.
2. Search with the right tool (see "Pick the tool" below): `Memory_Search` for notes, `Thread_Search` for conversations by date or recency, `Read_Thread` directly when the thread ID is known.
3. Open the hits you care about: `read` the `path` for notes, `Read_Thread` the `thread_id` for threads.
4. Answer directly, or edit the relevant note with `apply_patch`.
5. When saving memory, write full detail to a note first, then decide whether `MEMORY.md` needs a concise pointer.

## Tool patterns

### Pick the tool

| Need | Call |
|---|---|
| A fact, record, or reference in the user's notes | `Memory_Search` (searches notes with local keyword matching by default) |
| What was said in an older conversation | `Memory_Search source:"thread"` (keyword) |
| A conversation from a known day or date range, or one from the last few hours | `Thread_Search` with `date` / `date_start` / `date_end`, or with a query |
| A thread whose ID you already have | `Read_Thread` directly; do not search |
| A note whose path you already have | `read` it directly; do not search |

`Thread_Search` reads the live thread index, so it finds conversations the memory index has not exported yet, and it can list threads by date with no query. `Memory_Search source:"thread"` searches exported transcript text and ranks older discussions well, but it lags new threads until the next index run and has no date filter.

### Search memory

Search by names, project terms, decisions, URLs, paths, commands, errors, or distinctive phrases. Use the words the note or conversation would contain. Do not manually slug note paths or guess filesystem names; let search return the path.

How many calls:

- One clear lookup: one local keyword call. Prefer `limit:5-10`, then open the best 1-3 hits.
- Two plausible, independent wordings or sources (for example a Portuguese and an English term, or notes and older threads): at most two keyword calls, in parallel. Merge the hits, drop duplicates, and open the best canonical sources.
- Do not fan out every search across sources, wordings, or modes. Rephrase only after you have read the best hits and they do not answer the question.

```text
Memory_Search query:"water filter replacement" limit:8
Memory_Search query:"release checklist" limit:8   +   Memory_Search query:"release checklist" source:"thread" limit:8
Thread_Search date_start:"2026-03-02" date_end:"2026-03-06"
```

#### Meaning-based search (opt-in, notes only)

Keyword search runs on this machine. `strategy:"vector"` matches by meaning, and it sends the query text to the configured embedding provider. Use it only:

- after keyword found nothing useful, or when the user describes the note in other words or in another language than the note uses
- on notes; do not use vector on threads
- with a safe, non-sensitive rephrase: never put document numbers, account or ID numbers, credentials, people's names, addresses, or text copied from a note into a vector query. Rewrite the query in generic words, or stay with keyword.
- one call at a time: never batch or parallelize vector calls, and never send the same lookup to the provider twice

```text
Memory_Search query:"water tank cleaning schedule" strategy:"vector" limit:8
```

If vector search is unavailable (embeddings not configured, incomplete coverage, or a provider error), run the lookup once with local keyword and continue. Do not retry vector in the same turn.

#### Avoid weak searches

- very broad terms like `work`, `notes`, or `project`
- raw regex syntax; `Memory_Search` is indexed search, not grep
- path-only guesses unless the user gave the path or folder name
- searching first when the user already provided an exact path or thread ID

#### Results

`Memory_Search` returns native results such as:

- `source`: the memory source label (`thread` or `note`)
- `path`: the absolute file the hit was indexed from: canonical for notes, an export for threads
- `thread_id`: present on thread hits; pass it to `Read_Thread`
- `snippet`, `title`, and `score`: ranking context

Treat search snippets as leads, not source-of-truth evidence. The index is rebuilt periodically, so snippets and thread export paths can lag their sources. Before answering factual questions, open the note `path` or `Read_Thread` the `thread_id`, and answer from that.

If `Memory_Search` warns that exported threads changed or results may be stale, continue with the best returned hits when they work. For conversations newer than the last index run, use `Thread_Search`. If results clearly miss recent notes, run `zdx memory index` when command execution is allowed, then retry the search.

If it warns that source files could not be read or verified, or that their deletion is held, the index kept the last readable copy of those files and never indexed files it could not read. A miss can then be a coverage gap, and a hit's `path` may no longer exist: say so, and check `zdx memory status` or the folder directly before you tell the user the note does or does not exist. Never run `zdx memory index --confirm-deletions` yourself; it removes the held documents, and only the user can say the files were deleted on purpose.

### Open what search found

Search returns pointers, not content. Open the canonical source before relying on it:

- note hits: `read` the absolute `path`
- thread hits: `Read_Thread` with the hit's `thread_id` and a specific goal

```text
Memory_Search query:"release checklist" limit:8
read file_path:"<path from the best hit>"
```

Open several hits when the question depends on comparing sources or when the first result is a weak match. Keep the number of deep reads small and targeted.

If the user already provides a thread ID, use `Read_Thread` directly instead of searching. To edit a known note, use `read` / `apply_patch` on its canonical path.

### Read the memory index

Use the embedded `<memory_index>` first. Read the full index only when you need the live file or are about to update it.

```text
read file_path:"$ZDX_MEMORY_ROOT/Notes/MEMORY.md"
```

### Raw file access

Use raw `grep`, `glob`, and `read` only when:

- the memory tools are unavailable in the current runtime
- you need to inspect nearby files before choosing where to save a note
- you are editing a known note path and need exact surrounding context
- the user explicitly asks for filesystem-level note work

When raw search is necessary, search `Notes/` unless the user clearly scopes the request.

```text
grep path:"$ZDX_MEMORY_ROOT/Notes" glob:"**/*.md" pattern:"deadline|reference" case_insensitive:true
```

Narrow by folder or pattern whenever possible.

### Edit or create notes

- Read the file before editing.
- Prefer updating an existing note over creating a new one.
- Use `apply_patch` for note edits.
- If a directory must be created first, use a small `bash` helper such as `mkdir -p`.
- Use `bash` only for shell helpers like `date`, `mkdir -p`, or moving files; prefer native tools for search and reads.

Useful helpers:

```text
bash command:"date +%Y%m%d"
bash command:"date +%G-W%V"
bash command:"date +%Y-%m"
bash command:"mkdir -p \"$ZDX_MEMORY_ROOT/Notes/Some Folder\""
```

## When to consult memory

Consult memory for factual questions about the user or things they own, manage, or have already documented, such as:

- personal facts and preferences
- people, relationships, and household context
- work and project context
- saved links, plans, and reference notes
- past decisions, discussions, and history

If the answer is more likely to live in a current external system, prefer the matching live-system skill instead:

- `gog` for Google Calendar, Gmail, Contacts, Drive, Docs, and Sheets
- `apple-reminders` for Apple Reminders
- `wacli` for WhatsApp

If memory answers the question, respond directly. Ask a follow-up only when memory is missing, ambiguous, or clearly not the right source.

## Saving memory

### Immediate saves and suggestions

- If the user explicitly says `remember X`, save it immediately.
- When proactive suggestions are enabled, suggest at most once per response and only for clearly useful items.
- Use this exact format:

```text
💡 Want me to save [specific item] to [specific note]?
```

- If the user says yes, save immediately.
- If the user says no or ignores it, move on.

### Note-first policy

1. Save the full detail in the best target note.
2. Promote to `MEMORY.md` only if the item is durable and likely to be reused.
3. In `MEMORY.md`, keep entries short and merge/update existing pointers instead of appending duplicates.

### What belongs in `MEMORY.md`

Promote durable pointers such as:

- stable preferences
- key personal facts
- long-lived project decisions
- recurring patterns
- important note locations

Keep note-only items out of `MEMORY.md`, for example:

- one-off updates
- temporary blockers
- detailed meeting notes
- ad-hoc links that are unlikely to matter later

### Thread references

When saving technical or project memory that may need later review, include the current thread ID (`$ZDX_THREAD_ID`) if future-you may want the original discussion for reasoning or tradeoffs.

Usually skip thread references for simple facts like names or stable preferences.

## Filing rules

- Follow the folder and naming conventions that already exist in the relevant area.
- Do not invent new Johnny Decimal codes or reorganize large areas without explicit approval.
- Prefer appending to or updating an existing note over creating a new one.
- If the right destination is unclear, inspect nearby notes first and then make the smallest reasonable choice.

## Reference docs

Load these only when you need deeper guidance beyond the default workflow above:

- `references/noteplan.md`: NotePlan-compatible filenames, note/title rules, task syntax, links, and attachments.
- `references/johnny-decimal.md`: filing guidance for the existing Johnny Decimal structure, including the current `10-19 Life Admin` layout.

## Output expectations

- Keep responses constrained to what the user asked.
- For searches, show path + line number when useful.
- For edits, summarize which note(s) changed and why.
