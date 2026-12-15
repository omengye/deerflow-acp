# DeerFlow skills

The desktop reads the live Go registry over the authenticated local management
connection. The settings page has two tabs. My skills opens first. Evolution
history follows each automatic change from generation to its final outcome.
Manage sources opens the source editor in advanced settings. The learning
indicator comes from the running service through `skill.learning.status`.

## My skills

`skill.list` returns current installations, including disabled skills. The
desktop requests 20 rows at a time, with server-side name search and enabled
or disabled filters. The service orders results by the most recent installation
update. Source and scope distinguish equal names. The global skills setting
remains part of the configuration draft.

Each row shows the purpose and a direct switch. Selecting a row loads
`skill.get`. Its details link to the same source and name in Evolution
history. Deletion is available only after opening details and confirming the
specific skill. Removing a skill persists across restarts and source scans.
Existing runs keep their original snapshots.

Enable, disable and delete send the observed target, complete head and a unique
request key. Only the matching service can retry an operation whose outcome is
unknown. A successful change refreshes the first page under the selected filter.
Source inspection records changes without publishing them. An export retry
queues work for the observed state.

## Evolution history

`skill.activity.list` returns one row per security-only generation job, even
before the review starts. The same ID follows the job across retries. The host
limits results to configured source identities, filters before pagination and
orders by proposal update time with the job creation time as fallback. A
stable job ID breaks ties. Cursors bind the source identities, search and
filter. The list omits full diffs.

| Filter | Stages |
| --- | --- |
| All | All current-policy jobs |
| In progress | Generating, reviewing, publishing, waiting, retrying |
| Published | The installation succeeded |
| Unpublished | Security rejection, failure, supersession, cancellation |

A successful safety review authorizes automatic publication under the original
source, workspace and base constraints. Starting the application never grants
publication authority to an older draft or restarts a retired review.
`skill.activity.get` resolves the selected job with the same source checks. It
returns the available diff, security result, cancellation eligibility and
whether a current installation exists. Confirming a cancellation sends the
observed job state version. The worker rejects stale requests and protects any
publication already admitted.

The first page refreshes every eight seconds while it shows active jobs and
the view is idle. A selected detail, a confirmation, diagnostics or a later
page pauses automatic refresh. Empty, loading, unavailable and failed requests
have distinct presentations. There is no manual review queue, attention count,
version browser or rollback action in the desktop protocol.

## Service changes and diagnostics

Rendering only reads cached state. Page entry and event handlers use the
background executor and service identity guard. A changed service invalidates
cached results. A fresh read restores navigation. The main view requests only
the selected list and the learning indicator. Learning details and feedback for
the selected chat are collapsed until requested.

## Generation requests, jobs and receipts

The operator form in Learning details has name and reason inputs. They are separate from
configuration fields and do not make the settings draft dirty. All operations
use the existing background MANAGE executor and cached projections.

1. Refresh generation capability from the running service. Source grants
   determine which targets accept submissions. The service also supplies the
   maximum job duration and worker count.
2. Select a source, enter the skill name and a bounded reason, then check the
   target version. `skill.generation.prepare` returns the full observed head,
   including an absent target, and builtin overlay provenance when applicable.
   The check cannot create a job or call a model. Builtin targets require an
   imported origin and an explicit overlay grant.
3. Submit candidate generation using that target/head and a fresh request key.
   Changing name, reason or source invalidates the prepared head. An in-flight
   check is bound to the editor generation. Unsaved/unapplied config prevents
   submission. A transport failure retains the exact original mutation for retry.
4. Refresh the all-jobs or current-skill page and select a job for detail. Each
   page holds at most 20 jobs. Service/capability changes mark navigation and
   actions stale; refresh restores them. Input text survives invalidation and
   a rebound source must be explicitly selected again.
5. Confirm cancellation of an active generation job before a proposal exists.
   Once it enters security review, use the action in the change details if
   cancellation is still available.

Receipts use sequence pagination with at most 20 rows per page. They identify
the job/attempt, generation or security stage and UTC accounting day,
reserved/charged/input/output tokens and whether usage is estimated. Response
validation rejects foreign jobs, malformed identities and inconsistent cursors.
No prompts, endpoint URLs or credentials are displayed. Refresh is explicit;
rendering never polls, starts a subprocess or reads files.

After generation is disabled and applied, refresh capability to browse retained
jobs/receipts for currently configured source identities. New automatic selection
also requires the separate applied discovery opt-in.

## Use evidence and operator feedback

The skill page has a separate cached signal/feedback browser. Refresh the signal
list, select one root/skill-version record and inspect its paged actual reads.
The original completed/failed/cancelled/uncertain counts describe task outcomes;
they do not prove that skill content caused success or failure.

Select 1–16 read references, potentially across pages, refresh the current
feedback revision, choose a report kind and enter a short summary. The form is
separate from configuration edits. Submit carries the observed read-set version,
feedback version and a stable request key. Source, skill content version and
root identity are fixed by the selected signal. Changing the signal, evidence
version or service revokes the selected references and submission state; the
unsubmitted summary text is retained.

Kinds distinguish helpful use/corrections from reports about network, quota,
permissions, cancellation and other issues. All remain operator reports with
unassessed causality. The UI's evidence-version match does not mean all work in
the root is complete; pending collection is displayed separately. The feedback
submission records the judgment. Background discovery may use repeated
corrections to generate a candidate. The worker publishes the resulting
package as soon as its security review passes.

Current feedback and immutable revision history have separate refresh controls.
History, signal and read pages hold at most 20 entries. Withdrawal requires the
observed versions and confirmation, submits empty text/read references, and
keeps history. An exact retry can return an old applied revision with a newer
current revision; it is presented as a receipt and requires a current-state
refresh. Reads cannot clear a pending mutation. Explicitly ending retry discards
its cached mutation identity before another signal can be edited.

Summaries are limited to 2000 UTF-8 bytes. The service removes common credential
patterns and URLs before persistence and reports when it changed the text;
operators should provide concise corrections rather than paste raw transcripts
or credentials. Rendering uses cached projections and native controls, without
background polling or render-time request creation. Source-level tests do not
replace real desktop pointer/keyboard and release acceptance.

## Missing-capability reports

The skill page also accepts reports for real tasks that have not read a skill.
The selected chat's DeerFlow provider cursor supplies the native session ID;
local Waku turn UUIDs are never used as Go run IDs. Refresh discovers root tasks
through `skill.missing.targets`, then selecting a task reads its current report.
Pages show at most 20 tasks, ordered by original root-run creation time. The
displayed status belongs to that root run, not its entire descendant tree.
Refresh from the first page to discover newer tasks.

Submit sends the selected root run, current report revision (zero for no report)
and a stable request key. Summaries are limited to 2000 UTF-8 bytes. Withdrawal
uses the same observed revision and preserves history; revision 1000 is reserved
for withdrawal. Current reports and paged history may contain source runs from
real descendants reported through the SDK. The backend validates that membership.
Reports remain operator judgments with unassessed attribution and do not start
generation or publication.

Local/native session changes, task changes and service changes revoke cached
submission conditions while retaining the draft. Requests and responses check
the current session binding; stale confirmations cannot submit a prior task.
Transport failures retain the exact mutation for reconciliation, including when
the operator selects another chat. A replay receipt identifies the original task
and applied revision separately from the service's latest revision; it never
becomes the current report. Refresh is explicit and rendering only reads cache.

All skill mutation retries now retain their original config path and user-data
directory. A same-directory service restart may replay the original request;
switching to a different store cannot send it there. Ending retry explicitly
clears that binding. This is a local service identity check, not a multi-user
authorization mechanism. Desktop interaction and packaged delivery remain
separate acceptance gates.

## Learning source inspection

Discovery uses eligible learning sources to decide when to generate a skill.
The worker submits each new package for security review and automatically
publishes passing creations and updates in the originating workspace.

The native learning-source view has an explicit read action on an experience or
one selected member of a current pattern. The authenticated local MANAGE request
is `skill.learning.source.get` with the native session ID and fixed
`source={kind,id,expected_revision,scope,experience_id}`. It grants no ACP/model
capability, model work, independent vote, review or publication authority. Historical
matches cannot silently rebase to a newer pattern through this view.

The service reconstructs the selected member's original bounded extraction view
and checks current contribution, captured input/frontier, settled tree, tool
receipts, actual skill reads and saved input/result/job identities. Workspace
inspection also requires the acting session and all pattern members' current
shared consent in the same workspace. Private retained sources remain inspectable
when paid learning is off. Desktop chats automatically contribute new tasks whenever
host learning is enabled. Changing workspace sharing or deleting a session clears
its unpublished learning sources.

Responses contain only the experience's cited redacted references, at most 32
entries and 512 KiB. Local observations, real-user input, lead-agent answer and
actual skill versions are distinct. External/MCP/unknown tools expose argument
shape only, never their result body. Hidden reasoning, delegated text, binary
attachments and raw errors are not part of this API. `checked_at_read` means the
selected member was checked then; quality remains unassessed and the cached view
cannot certify continuing authorization, full pattern/match evidence or causality.

The UI caches one preformatted detail, refreshed by explicit keyboard-native
controls. A new selection/read, page/scope/session/service change, source-changing
mutation or failed transport clears it; late responses cannot fill another
selection. Read failures create no pending mutation or replay receipt. Rendering
performs no I/O, and there is no new watcher or polling loop. Isolated state and
transport checks do not replace desktop type/build, daemon or visual acceptance.

## Source configuration

The cached settings draft has a separate `skill_sources` object, distinct from
the live skill catalog. Native fields edit import directory, export directory,
global selection and one selected managed source's ID/root/scope/workspace.
Add/remove operate only on the draft and follow the normal save/apply lifecycle.
The folder paths are relative to the configuration file unless absolute. All
directories must exist; the form does not create or scan directories at render.

`include_global: null` preserves native inheritance: import-directory profiles
include global skills by default, managed-only profiles do not. The source panel
shows this draft interpretation separately from running state. Scope and source
identity changes can make older tasks unavailable for restoration; removing a
source leaves its publication history and files in place. The backend checks
IDs, count, unknown fields, existing directories, links and workspace containment
before save and again at launch. The desktop requires matching parent/child
capabilities; missing or changed source definitions disable affected edits and
save while preserving the draft. Selection does not mark the draft dirty.
