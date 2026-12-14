# Mobile Crew for TuiTui

This is an optional, single-employee workflow. When disabled, the existing TuiTui
adapter and normal cc-connect session routing are unchanged. When enabled, it
owns private text/image/file conversations and interactive callbacks on that bot. It calls
the registered Codex and Claude Code agent adapters, not an additional public API.
Use a dedicated checkout and an explicit list of trusted accounts. Do not attach
the same bot or database to multiple processes.

Under the existing TuiTui platform options, set `group_policy = "disabled"`,
`allow_from` to a comma-separated list of account IDs, and
`mobile_crew_config` to an absolute path to an owner-only JSON file outside Git.
Keep the bot credentials in the service environment. The JSON keys are:

- `Employee`: unique display ID. `Language`: en, zh, zh-TW, ja or es.
- `DB`: absolute private SQLite filename. `Work`: optional legacy checkout.
- `Projects`: named presets with local Git roots (`Work`), source refs (`Branch`),
  and optional `Prepared` checkouts. `DefaultProject` is optional. `RequireProject`
  requests a project for every new task without changing older tasks. A prepared
  multi-repository checkout can specify trusted sibling paths in `AdditionalRoots`.
  `Aliases` optionally gives a preset additional names for workspace selection.
- `Codex`, `Claude`: absolute executable paths. Use wrappers that remove bot
  credentials and any inherited control-plane tokens before starting the CLI.
- `Pool` and `AgentFile`: optional private JSON paths. The former contains a
  loopback HTTP `gateway` origin, `adb` executable path, and `devices` array
  with device `id`, local ADB `address` and expected hardware `serial`. The
  latter contains an agent `secret`, must be owner-only and must not be a
  viewer or administrator credential.

## Private conversation

Send /task <goal> to open a development request. Ordinary chat is read-only.
Use /projects to list names, or /project <name> [branch] to select a target when
asked. You can also send /task --project <name> --branch <branch> <goal>. A task
keeps its target through approval, engine changes, Patrol, and restarts.
Start a new conversation to change an active task's repository or source branch.
For ordinary project presets, each task gets a worktree and a local development
branch from the selected ref already present on the worker. No URL from chat
is cloned. Prepared presets reuse their layout and refuse a branch mismatch.
A new chat turn posts a fresh progress card, then updates that card in place
until the answer. Development phases update the current task card.
Each action has an employee, conversation, actor, and event ID. The dispatcher
commits the action in SQLite before ACK. Only the owner may continue a request.
Answer questions in the active conversation or use `/reply <question-id> <text>`.
Review the full text before using the current card or `/approve <nonce>`.
`/revise <feedback>` revises the current proposal. During plan review,
`/revise spec <feedback>` invalidates both proposals. A bare yes is not an
approval. Approval is distinct from granting an agent a tool permission.

The writer is started only after both artifact digests and their approval
records match. Neither engine receives elevated or unrestricted mode.
A completed turn is not proof that tests passed or a change was delivered.
The most recent conversation window, original goal and current artifacts
travel with `/model codex` and `/model claude`. An in-flight engine switch
applies after the current run. `/status` refreshes the card; `/stop` pauses.
`/new` parks the previous conversation. `/sessions` lists recent IDs,
`/resume [id]` restores a checkpoint. After interruption, reconcile the checkout
before resuming. `/clear_cur` and `/clear` clear one or all of the sender's
conversations for this employee, not audit records, third-party chat logs,
project files, or evidence. Stop active execution before clearing.

## Images in private chat

Send an image with a caption, or send the image by itself. The controller
commits the accepted turn before downloading its attachments and passes the
image bytes alongside the prompt. Images must come from the platform
attachment fields; an image link pasted into a message is not fetched.
The active backend and model must support image inputs. A failed download is
reported separately instead of sending a text-only request. Images are not
queued as supplements while another turn is active.

## Files in private chat

Send a regular file with a question, or send the file first and wait for the
receipt before asking. A standalone upload replaces the most recent pending
file in that same conversation. The next accepted question uses it; a new
conversation does not inherit it. The attachment is downloaded only when the
agent needs it, staged temporarily outside the checkout, and removed after the
turn. The control layer never executes the attachment. If it cannot be
downloaded, the bot asks for a fresh copy instead of pretending it read it.

## Device tests

An approved implementation can request Patrol by returning `PATROL` on its
first line followed by relative `patrol_test/*_test.dart` paths. The controller
waits for a physical Android lease, checks the registered ID, address and
hardware identity, binds Patrol to that device, renews and releases it, and
returns the exit code and private evidence path to the next agent turn.
The worker must have local ADB access to the granted device. Cancellation
stops the test process group on Unix. Expiry bounds a lost lease after a crash.
Use dedicated test devices: physical-device reclamation can remove applications
installed after enrollment. No device identifier or API credential is shipped
with this extension.

## Verification

Run `go test ./platform/tuitui -run TestCrew`, `go test -race ./platform/tuitui -run TestCrew`,
and `go test ./...`. The device tests use an isolated HTTP fixture and stub
binaries. Verify delivery of cards and callbacks with a private test account
and validate real E2E against an approved test device separately.

## Lifecycle, queues, and approval policy

A chat turn has a separate progress card. A development task has a main card
and each review has its own versioned action card. The inbox, state change
and pending notification commit before ACK. A failed card delivery can
fall back to text without replaying the task. Use /status or /detail without
waiting for the agent. The runtime shows possible stalls based on model or
tool events rather than periodic redraws; waiting on a workspace, device,
decision, or explicit stop is distinct from a stalled execution.

New tasks require manual Spec and Plan approval by default. The optional
employee config `"RequireSpecPlanApproval": false` permits policy transitions
for new requests only. It does not waive artifact creation, questions,
tool permissions, or validation, and those transitions are not recorded
as human decisions. Older manual requests remain manual. Re-enabling manual
approval invalidates prior automatic decisions before the next write stage.

Use /append for a supplement, /queue to list pending inputs, /apply ID to
apply a supplement, /take ID to start a queued request, and /cancel_queued ID
to discard a pending input. The original task is never replaced by an
ordinary message while running. A supplement that changes an approved
development request reopens review. The operator must reconcile a prepared
checkout if its previous process or changes remain uncertain. An interruption
does not transfer ownership of a dirty shared checkout.

## Evidence and merge request receipts

The controller stores Patrol evidence with the observed workspace fingerprint,
requested test files, device identity, report and result. A match is scoped to
that requested suite, not all acceptance criteria. A result on a previous
fingerprint is not reported as verification of the new version.

Delivery is optional. The per-project `Delivery` object is operator-controlled:
`Origin` (HTTPS origin), `ProjectID`, `TokenFile`, `ReviewFile`,
`RequiredPatrol` (required relative test files), and optional `TargetBranch`.
The token and review files must be private, outside the checkout. The review
JSON must supply `Task`, `SHA`, and `Decision: "passed"` from an independent
review workflow. Do not permit model output to create that receipt. The Plan
must declare `MR: yes` and the task owner must explicitly approve the MR option
on that Plan. Policy approval does not include external write authorization.
The source checkout must be the matching, already-published task branch.
Additional changed repositories require their own registered targets and
verified evidence. The extension has no merge or release path.

Before creating an MR, the controller searches for a matching remote request
and verifies the commit. If a POST outcome is uncertain, subsequent attempts
only look up the result, including after restart. If any evidence or configured
destination is missing, the card reports unconfirmed delivery rather than
claiming success. Pipeline status is reported separately and only when linked
to the submitted revision.

Upgrades preserve the existing database. Back it up using SQLite's backup
mechanism rather than copying the database file in WAL mode. Validate the
upgrade on a copy first. If an upgraded service already handled new activity,
reconcile its changes before rolling back; never restore a stale snapshot
over the new activity.
