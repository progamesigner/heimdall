# Upgrade to the nine-tool core

This release replaces residents, tasks, questions and notices with agents, assignments and messages. It also removes the Huginn and Muninn bridge. Read this page before you replace a running daemon.

## Before you upgrade

1. If any assistant uses Huginn or Muninn through Heimdall, connect it to those services directly and test the new connection. Until that works, keep running the old build. The new one has no substitute for the bridge.
2. Unset `HEIMDALL_BRIDGE`. While it is set, `serve` refuses to start, so nobody loses access unnoticed. The variables `HEIMDALL_HUGINN_TOKEN`, `HEIMDALL_DISPATCH_TOKEN` and `HEIMDALL_MUNINN_TOKEN` are no longer read.
3. Keep the old binary and take a backup with it.

## What happens on first start

Heimdall copies the database to `heimdall.db.v5-TIMESTAMP.bak` in the state directory, then rewrites the event log. The number after `v` is the old schema version. The copy holds the same secrets as the database, so protect it and delete it once you no longer need to go back.

These stay the same: agent IDs and tokens, OAuth connections, event subscriptions, wake settings, inbox cursors, acknowledgements, approvals and record IDs such as `T-4` and `Q-2`. Every agent gets a handle made from its name. Nobody gains access. After the upgrade an agent can reach only the owner until you [allow more](access.md#let-agents-reach-each-other).

Refresh the tool list in each assistant and update any saved instructions or schedules that name the old tools.

| Old tool | Use now |
| --- | --- |
| `task_get` | `assignment_get` |
| `task_update` | `assignment_update` |
| `ask_owner` | `send` with `type` `question` to `@owner` |
| `message_owner` | `send` with `type` `message` to `@owner` |
| `post_notice` | `send` with `type` `notice` to `@owner` |
| Private `dispatch`, `dispatch_status` | `send` with `type` `assignment`, `assignment_get`. The agent needs permission to assign. |
| `handoff`, `ask_agent`, `notify_owner`, `task_list`, `task_suggest`, `schedule_create`, `project_status` | Connect to Huginn directly |
| `read_project`, `memory_*` | Connect to Muninn directly |

`taskId` is now `assignmentId`. `body` and `text` are now `content`. Old dispatch receipts no longer resolve, but the owner can still read those assignments. The old tools have no aliases. A call to one returns `unknown tool`.

Huginn used to forward questions and approvals to other channels. They now appear only in Raven's Rest, the CLI and the owner API.

## Changes for the owner

| Old | New |
| --- | --- |
| `heimdall resident …` | `heimdall agent …` |
| `heimdall dispatch Scout "Title" -body "…"` | `heimdall assign @scout "Title" -content "…"` |
| `heimdall answer Q-1 "…"` | `heimdall reply Q-1 "…"` |
| `connect approve … -resident Scout` | `connect approve … -agent @scout` |
| `POST /api/residents` and below | `POST /api/agents` and below |
| `POST /api/tasks`, `POST /api/residents/{id}/message` | `POST /api/messages` |
| `POST /api/tasks/{id}/status` | `PATCH /api/assignments/{id}` |

The CLI takes a handle or an ID. It no longer accepts display names, which can repeat. Raven's Rest needs no change. `/api/state` still has `residents` and `residentNames`, and the routes that answer a question or dismiss a notice remain. In webhook wakes, the `resident` field is now `agent`.

## Go back

Stop the new daemon and restore the copy with the **old** binary. You lose everything recorded since the upgrade, and connections you revoked since then work again.

```sh
./heimdall-old restore ~/.local/state/heimdall/heimdall.db.v5-TIMESTAMP.bak
```

The old binary refuses a database or backup written by the new one.
