<!-- Copyright 2026 Christopher O'Connell -->
<!-- SPDX-License-Identifier: Apache-2.0 -->

# Spec editor protocol v1

`spec editor --stdio` provides the editing session used by the native Paseo plugin. Run the command from the checkout that contains the Spec project. The CLI may continue reading, submitting proposals, and operating on the same checkout while the editor is open. A second editor for that Spec root receives a lock error.

## Connection

Exchange one UTF-8 JSON-RPC 2.0 object per line on stdin and stdout. Stderr is reserved for logs. The maximum size of a JSON frame is 4 MiB. The child closes its editing session when stdin closes. An oversized response returns a structured error and leaves the session open.

Send `initialize` first, with a list of supported protocol versions. The response includes the negotiated `protocolVersion`, the executable's `specVersion`, the canonical `root`, a `sessionId`, `positionEncoding`, and the advertised `capabilities`.

```jsonl
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersions":[1],"client":{"name":"paseo-spec","version":"0.1.0"}}}
{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"specVersion":"development","root":"/worktrees/demo","sessionId":"es_example","positionEncoding":"utf-16","capabilities":[]}}
```

Use the returned `sessionId` on subsequent requests. Release numbers and protocol versions are independent. Clients should ignore unknown fields and check capabilities before using optional behavior.

## Requests

Spec uses project-relative document paths and a stable document ID within a session. Revisions are separate for each draft and proposal. Every mutation that edits a document or proposal takes a positive, increasing `mutationId` and an `expectedRevision` for the entity it targets.

| Method | Additional parameters | Result |
| --- | --- | --- |
| `session.snapshot` | | Known paths, open documents, diagnostics, pending proposals, jobs, event `sequence`, and `highestMutation` |
| `document.open` | `path` | Document view |
| `document.edit` | `documentId`, `edits` | Updated document, previous revision, and applied edits |
| `document.undo`, `document.redo`, `document.discard` | `documentId` | Updated document, previous revision, and resulting edits |
| `document.save` | `documentId` | Updated document, `written` flag, and separate proposal decision receipts |
| `proposal.get` | `proposalId` | Proposal details, available actions, and staged hunk numbers |
| `proposal.applyHunks` | `proposalId`, `hunks`, `expectedDraftRevisions`, and `modelCheckHash` after explicit confirmation when required | Updated proposal, changed documents, applied hunk numbers, and failures |
| `proposal.answer` | `proposalId`, zero-based `question`, `answer` | Replacement proposal after rechecking the answer |
| `proposal.reject` | `proposalId`, `reason` | Updated proposal |
| `session.close` | | Confirmation when drafts are clean and no job is active |

A document view contains `id`, `path`, `text`, `revision`, `outline`, `dirty`, `conflict`, `canUndo`, and `canRedo`. Edit ranges use zero-based lines and UTF-16 code units. Offsets inside a surrogate pair are invalid. CRLF occupies one line break and is excluded from line lengths. Ranges in a batch identify non-overlapping sections of the same base revision.

Send draft revisions for all open documents affected by proposal staging, keyed by document ID. A hunk applied to a draft is staged until the matching save makes the change durable. Inspect the returned decision receipts even when `written` is true. An external change to a proposal may prevent recording a decision after the file itself was written.

An exact duplicate mutation in the live session returns its retained outcome. A reused ID with different arguments, an ID whose result has been evicted, and a stale entity revision each return distinct errors. After losing a durable mutation response, read a fresh snapshot. The protocol does not replay durable operations across process restarts.

## Notifications and errors

Spec sends `session.event` notifications with the session ID and a monotonically increasing `sequence`. Notifications may include affected document or proposal IDs and current revisions. Treat them as invalidations. Ignore events at or before the current snapshot sequence and request a new snapshot after reconnecting or observing a gap. Snapshots and notifications remain available while an answer is being checked.

Standard JSON-RPC error objects carry a numeric `code`, a human-readable `message`, and a stable Spec error name in `data.code`. When available, `data.details` holds current state or context, such as the latest draft on a stale edit or the model check hash needed for confirmation. Errors you can act on include `no_project`, `unsupported_protocol`, `lock_contention`, `stale_session`, `stale_draft`, `stale_proposal`, `disk_conflict`, `dirty_drafts`, `confirmation_required`, and `unknown_outcome`.
