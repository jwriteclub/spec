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
| `document.reading` | `path`, `expectedRevision` | Parsed Markdown blocks for the matching draft revision |
| `document.edit` | `documentId`, `edits` | Updated document, previous revision, and applied edits |
| `document.undo`, `document.redo`, `document.discard` | `documentId` | Updated document, previous revision, and resulting edits |
| `document.save` | `documentId` | Updated document, `written` flag, and separate proposal decision receipts |
| `proposal.get` | `proposalId` | Proposal details, available actions, and staged hunk numbers |
| `proposal.preview` | `proposalId`, `expectedRevision`, `path`, `hunks` | Current document view and the selected text edits as placed by Spec |
| `proposal.recheck` | `proposalId`, `expectedRevision`, increasing `mutationId` | Updated proposal after checking it against saved files |
| `proposal.applyHunks` | `proposalId`, `hunks`, `expectedDraftRevisions`, optional `saveCleanDrafts`, and `modelCheckHash` after explicit confirmation when required | Updated proposal, changed documents, applied hunk numbers, failures, and save decisions |
| `proposal.saveDrafts` | `proposalId`, `expectedRevision`, `expectedDraftRevisions`, increasing `mutationId` | Saved documents, updated proposal, and separate decision receipts |
| `proposal.answer` | `proposalId`, zero-based `question`, `answer` | Replacement proposal after rechecking the answer |
| `proposal.reject` | `proposalId`, `reason` | Updated proposal |
| `check.preview` | | Saved anchor changes with before and after text, and a preview revision |
| `check.run` | `mode`, increasing `mutationId`, and for `propose` the selected `names`, `reason`, and `previewRevision` | Result message, stage lines, notes, and any filed proposal IDs |
| `commit.preview` | Optional `changeIds` and their inventory `previewRevision` | Saved changes or the selected patch, trailers, message template, and confirmation token |
| `commit.draft` | Confirmation token as `previewRevision` and increasing `mutationId` | Draft message and its source |
| `commit.create` | Confirmation token as `previewRevision`, an editable `message`, and increasing `mutationId` | Commit hash, files, and trailers |
| `session.close` | | Confirmation when drafts are clean and no job is active |

A document view contains `id`, `path`, `text`, `revision`, `outline`, `dirty`, `conflict`, `canUndo`, and `canRedo`. Edit ranges use zero-based lines and UTF-16 code units. Offsets inside a surrogate pair are invalid. CRLF occupies one line break and is excluded from line lengths. Ranges in a batch identify non-overlapping sections of the same base revision.

When present, `highlights` classifies ranges in the document revision for syntax coloring. The optional `proposal.preview` capability enables read-only inline review, including for proposals with an unfinished required check. Previewing uses the current draft and leaves it unchanged. A proposal view can include `acceptBlocked` with Spec's reason for withholding acceptance.

The optional `document.reading` capability exposes the parsed Markdown tree for native display. A null block list indicates that the document has no Markdown representation, such as a formal model. The optional `proposal.recheck` capability exposes the normal Spec recheck action for an eligible proposal. It preserves the proposal ID and does not apply the edit. Rejection reasons are recorded on the proposal and visible to its originator through the normal CLI receipt.

The optional `check.run` capability enables both check methods. They operate on saved work and refuse to start while drafts are dirty. The `analyze` mode runs advisory analysis of text changed since HEAD. The `check` mode checks changed anchors and keeps their text in place. The `propose` mode validates the preview revision, then moves the selected anchor edits into a review proposal and restores their HEAD text in the worktree. Snapshots expose `activeCheck` for progress and `lastCheck` for the most recent result.

The optional `commit.create` capability enables the commit methods. Get the saved change inventory, then preview selected IDs against its revision. Spec returns the exact patch and trailers and binds a confirmation token to that selection and saved snapshot. The draft may use the configured model or a generated template. Send the user's edited message with the token to confirm. Spec verifies the saved snapshot under the commit lock and runs the usual Git hooks and signing.

Send draft revisions for all open documents affected by proposal staging, keyed by document ID. A hunk applied to a draft is staged until a save makes the change durable. When `proposal.saveDrafts` is advertised, set `saveCleanDrafts` on `proposal.applyHunks` to automatically save if every changed document was clean before staging. A save failure leaves the staged changes available and is reported as `saveError`. Call `proposal.saveDrafts` to explicitly save the documents that contain staged hunks for that proposal, including other draft edits in those documents. Inspect decision receipts after either save. An external change to a proposal may prevent recording a decision after the file itself was written.

An exact duplicate mutation in the live session returns its retained outcome. A reused ID with different arguments, an ID whose result has been evicted, and a stale entity revision each return distinct errors. After losing a durable mutation response, read a fresh snapshot. The protocol does not replay durable operations across process restarts.

## Notifications and errors

Spec sends `session.event` notifications with the session ID and a monotonically increasing `sequence`. Notifications may include affected document or proposal IDs and current revisions. Treat them as invalidations. Ignore events at or before the current snapshot sequence and request a new snapshot after reconnecting or observing a gap. Snapshots and notifications remain available while an answer is being checked.

Standard JSON-RPC error objects carry a numeric `code`, a human-readable `message`, and a stable Spec error name in `data.code`. When available, `data.details` holds current state or context, such as the latest draft on a stale edit or the model check hash needed for confirmation. Errors you can act on include `no_project`, `unsupported_protocol`, `lock_contention`, `stale_session`, `stale_draft`, `stale_proposal`, `disk_conflict`, `dirty_drafts`, `confirmation_required`, and `unknown_outcome`.
