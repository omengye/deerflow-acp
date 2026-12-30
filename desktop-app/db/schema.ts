/**
 * Waku local state schema.
 *
 * Drizzle is a build-time tool here: `bun run db:generate` diffs this file and
 * writes plain SQL into `db/migrations`, which the Rust app applies at startup
 * (see `apply_migrations` in `src/persistence.rs`). drizzle-orm never ships in
 * the binary — Rust owns every query.
 *
 * Session history is kept out of the `sessions` row: the row holds only what
 * the session list renders, so listing is a scan over narrow rows. The
 * transcript lives in `session_details` and messages in `messages`, both
 * fetched only when a session is opened.
 */

import { index, integer, primaryKey, sqliteTable, text } from "drizzle-orm/sqlite-core";

export const projects = sqliteTable("projects", {
  id: text("id").primaryKey(),
  name: text("name").notNull(),
  path: text("path").notNull(),
  /** Order shown in the sidebar. */
  position: integer("position").notNull(),
  /** When the project was added, unix seconds. */
  createdAt: integer("created_at").notNull(),
});

export const sessions = sqliteTable(
  "sessions",
  {
    id: text("id").primaryKey(),
    projectId: text("project_id").notNull(),
    /** Explicit user title; "New task" means the automatic fallback is active. */
    title: text("title").notNull(),
    /** Provider-generated title, with the first prompt as a local fallback. */
    autoTitle: text("auto_title"),
    provider: text("provider").notNull(),
    model: text("model"),
    status: text("status").notNull(),
    /** Session creation time, unix seconds. */
    createdAt: integer("created_at").notNull(),
    /** Any mutation, unix seconds — including title edits and truncation. */
    updatedAt: integer("updated_at").notNull(),
    /** Completion of the most recent assistant turn, unix seconds. */
    lastReplyAt: integer("last_reply_at"),
    /** Identity for Bot and history matching before the transcript is loaded. */
    deerflowSessionId: text("deerflow_session_id"),
  },
  (table) => [
    index("sessions_by_project").on(table.projectId, table.updatedAt),
    index("sessions_by_updated_at").on(table.updatedAt),
    index("sessions_by_last_reply_at").on(table.lastReplyAt),
  ],
);

/**
 * Conversation messages, one row each.
 *
 * Split out of `sessions.data` so appending to a long conversation writes one
 * small row instead of rewriting the whole history, and so a message can be
 * read or counted without deserializing a transcript.
 */
export const messages = sqliteTable(
  "messages",
  {
    id: text("id").primaryKey(),
    sessionId: text("session_id").notNull(),
    turnId: text("turn_id"),
    /** Ordinal within the session; conversation order, not wall-clock. */
    position: integer("position").notNull(),
    role: text("role").notNull(),
    content: text("content").notNull(),
    /** User-visible text before provider-facing attachment mentions. */
    displayContent: text("display_content"),
    /** JSON-serialized MessageAttachment array. */
    attachments: text("attachments").notNull().default("[]"),
    createdAt: integer("created_at").notNull(),
    streaming: integer("streaming", { mode: "boolean" }).notNull(),
  },
  (table) => [index("messages_by_session").on(table.sessionId, table.position)],
);

/**
 * Tool and reasoning activity blocks, one row each.
 *
 * Split out of `session_details.data` so streaming saves touch only the active
 * block instead of re-serializing an entire long conversation's tool outputs.
 */
export const sessionTranscriptBlocks = sqliteTable(
  "session_transcript_blocks",
  {
    sessionId: text("session_id").notNull(),
    position: integer("position").notNull(),
    turnId: text("turn_id"),
    afterMessage: integer("after_message").notNull(),
    data: text("data").notNull(),
  },
  (table) => [primaryKey({ columns: [table.sessionId, table.position] })],
);

/**
 * The rest of `AgentSession` as JSON — turns, provider cursor, and session
 * metadata.
 *
 * Split from `sessions` because it is larger than list columns and rarely read
 * when listing sessions.
 */
export const sessionDetails = sqliteTable("session_details", {
  sessionId: text("session_id").primaryKey(),
  data: text("data").notNull(),
});

/** Durable cross-backend deletion intent; completed rows are tombstones. */
export const sessionDeletions = sqliteTable("session_deletions", {
  sessionId: text("session_id").primaryKey(),
  operationId: text("operation_id").notNull(),
  nativeSessionId: text("native_session_id"),
  workspacePath: text("workspace_path"),
  turnCount: integer("turn_count").notNull(),
  stage: text("stage").notNull(),
});

/** Restartable provider-history operations; the request identity is immutable. */
export const sessionHistoryOperations = sqliteTable("session_history_operations", {
  sessionId: text("session_id").primaryKey(),
  data: text("data").notNull(),
});
