/**
 * Splits a user message for display. ZDX starts every prompt an orchestrator
 * sends to a worker with `[Sent by the orchestrator in thread <id>]`
 * (`frame_worker_prompt`), so the sender is reliable. The `User request:` and
 * `Orchestrator notes:` sections are only the orchestrator prompt's
 * convention: they are parsed only after that line, and `labeled` says
 * whether the body came from the label. No `$lib` imports, so
 * `sent-message.test.mjs` can load it under `bun test`.
 */
export interface SentMessage {
  /** Orchestrator thread id, when ZDX framed the message as a worker prompt. */
  sender?: string;
  /** The `User request:` section, else the whole message without the sender line. */
  body: string;
  /** True when `body` is the orchestrator's `User request:` section. */
  labeled: boolean;
  /** The `Orchestrator notes:` section, when present and not empty. */
  notes?: string;
}

const SENDER = /^\[Sent by the orchestrator in thread ([^\]\n]+)\][ \t]*(?:\r?\n|$)/;
const REQUEST = /^User request:[ \t]*/;
const NOTES = /^Orchestrator notes:[ \t]*/m;

export function parseSentMessage(text: string): SentMessage {
  const framed = SENDER.exec(text);
  if (!framed) return { body: text.trim(), labeled: false };

  const sender = framed[1].trim();
  const rest = text.slice(framed[0].length).trim();
  let body = rest;
  let notes: string | undefined;

  const notesAt = NOTES.exec(body);
  if (notesAt) {
    notes = body.slice(notesAt.index + notesAt[0].length).trim() || undefined;
    body = body.slice(0, notesAt.index).trim();
  }
  const request = REQUEST.exec(body);
  if (request) body = body.slice(request[0].length).trim();

  if (!body) return { sender, body: rest, labeled: false };
  return { sender, body, labeled: request !== null, notes };
}
