# Connect Huginn

Choose what should happen to the answer before you connect an assistant.

- Use `handoff` to send a request to Huginn and keep the reply there.
- Use [`ask_agent`](#return-an-answer-to-the-assistant) to give the outside assistant the agent’s answer. This requires a dedicated HTTP target.
- Use [`dispatch`](#from-huginn-to-an-outside-assistant) when Huginn needs an outside assistant to do the work.
- To share selected Muninn notes directly, see [project sharing](memory.md).

## Set up an internal agent

Copy a resident UUID from `heimdall state`. Save this example as a private JSON file and set `HEIMDALL_BRIDGE` to its path. Substitute your endpoint, agent, linked account handle, private chat and resident ID.

```json
{
  "URL": "https://huginn.example.com",
  "Agent": "research",
  "Account": "owner",
  "Channel": "telegram",
  "Chat": "123456",
  "Residents": ["11111111-1111-4111-8111-111111111111"],
  "Capabilities": {
    "11111111-1111-4111-8111-111111111111": {
      "handoff": "allow",
      "notify_owner": "allow",
      "task_suggest": "approval",
      "schedule_create": "approval"
    }
  }
}
```

Set `HEIMDALL_HUGINN_TOKEN` on both services using your secret manager. Restrict the agent to tools that outside requests should be able to trigger. Give it read access to the intended Muninn scope if needed. External requests can start paid runs. Keep dispatch and sensitive actions off this agent. For example, if the Huginn agent is named `research` and the channel is named `telegram`, add this key to the Huginn configuration.

```yaml
api_keys:
  heimdall:
    token: ${HEIMDALL_HUGINN_TOKEN}
    agents: [research]
    agent: research
    messages: {channel: telegram, chat: "123456"}
    runs: {executors: []}
```

Restart after changing the configuration. For OAuth, authorize a new connection as the existing resident and select the optional tools you want it to use. Refresh the connector’s tool list. A resident token has the resident’s full configured access.

`Capabilities` controls each resident's optional tools. Use `allow` for direct access, `approval` for a one-time owner decision or `deny` to hide a tool. Without a policy for the resident, the original Huginn tools `handoff` and `notify_owner` remain available. Once you specify a policy for a resident, list each Huginn tool you want to keep. Check the separate `Projects` and `Memory` grants too. Remove the UUID from `Residents` to disable Huginn access.

When a call returns `pending`, review its arguments with `heimdall state`. Use `heimdall decide A-1 approve` or `heimdall decide A-1 deny`, substituting the actual approval ID. After approval the assistant repeats the exact arguments with the extra `approvalId` field. Each approval covers one call. A change to the arguments or bridge configuration invalidates it.

## From an outside assistant to Huginn

To send a request for the owner to review, call `handoff` with a reason and a unique key.

```json
{"reason":"Check the Odin release status in Muninn and report to the owner.","content":"Compare with the last milestone.","idempotencyKey":"odin-check-42"}
```

Heimdall posts to `/v1/events` with `respond: true`. HTTP targets use a separate thread per resident. Telegram targets use the configured chat. The event and run IDs confirm acceptance. The internal reply stays in Huginn.

- `notify_owner` takes `text` and `idempotencyKey` and sends an event without starting a run. Both tools accept a local `taskId` for context. Reuse the key and body for retries within Huginn's 24-hour deduplication window.
- `ask_owner` and `request_approval` also create Huginn interactions for these residents. Supply an idempotency key. If forwarding fails, the request may still be pending locally. Retry with the same key or use the owner interface. Heimdall polls every two seconds and puts answers in the inbox. The external assistant must honor the decision. An expired request grants no permission.
- `post_notice` and `message_owner` stay local.

## Return an answer to the assistant

Use a dedicated Huginn HTTP chat, for example `"Channel": "http", "Chat": "external-research"`. Omit the `messages` binding from that Huginn API key so that it can address an HTTP conversation. Keep the `runs` block and restrict the key to the intended agent. A bridge has one target. Use a separate deployment and key if you also need Telegram delivery.

Add `"ask_agent": "allow"` to the resident’s `Capabilities`. This lets the assistant receive the agent’s **entire final text**. Restrict the internal agent's tools, memory and data access to what you are willing to share. For project updates, give the agent read-only access to a curated note. Granting `ask_agent` can expose information the internal agent can read even when the outside assistant has no direct Muninn access.

1. Call `ask_agent` with `{"question":"What is the next Odin release milestone?","idempotencyKey":"odin-42"}`. Choose a fresh key for each question. The result contains a signed receipt.
2. Call `ask_agent` again with only `{"receipt":"RECEIPT_FROM_STEP_1"}`. While the run is queued or running, wait before checking again. A successful text reply includes `status` and `answer`. If you configured `approval`, each call requires a separate decision.

Each question uses its own HTTP thread. The receipt binds the resident and bridge destination to a specific run and conversation. Another resident cannot use the receipt. Rotating the Huginn service token invalidates old receipts. Heimdall returns only a completed, unmasked message from the configured agent for that run. Attachments, tool results, other conversations and intermediate output stay in Huginn. A missing text reply, expired run or oversized history can leave the result unavailable.

## Review work and create schedules

- **List tasks** with `task_list` and `{}`. Grant `"task_list": "allow"` only if the assistant can see task titles across the entire configured chat and agent, including work started by others. The tool returns titles, statuses and states for up to ten recent tasks. It omits descriptions, summaries and IDs.
- **Suggest a task** with `task_suggest` and `{"title":"Review release blockers","idempotencyKey":"review-42"}`. Heimdall asks the configured agent to propose it for owner review. Huginn’s [task API](https://github.com/progamesigner/huginn/blob/main/docs/tasks.md#tasks-over-http) only lists tasks. The agent needs its own tasks tool to create a suggestion. Check Huginn to see whether it did so.
- **Create a schedule** with `schedule_create` and `{"prompt":"Summarize open issues","cron":"0 8 * * 1-5","timezone":"Asia/Taipei"}`. This runs in the configured chat’s default conversation. Choose one of `at` (a timestamp with UTC offset), `cron` or `rrule`. The timezone defaults to UTC. The response includes `scheduleId` and `nextRunAt`. An approval covers the entire recurrence. If delivery is uncertain, check [Huginn schedules](https://github.com/progamesigner/huginn/blob/main/docs/automation.md#schedules-over-http) before retrying. Each submission can create another schedule. Removing the grant in Heimdall leaves existing schedules active. Cancel them in Huginn.

## From Huginn to an outside assistant

Set a separate random `HEIMDALL_DISPATCH_TOKEN` on both services. For dispatch alone the JSON file needs only `Residents`. Use a private encrypted connection between hosts. Never expose port 7842 publicly. Add this MCP server to an existing trusted coordinator on the same host.

```yaml
mcp_servers:
  heimdall:
    transport: http
    url: http://127.0.0.1:7842/mcp
    auth: ${HEIMDALL_DISPATCH_TOKEN}
    allow: [dispatch, dispatch_status]
agents:
  coordinator:
    mcp:
      heimdall: {}
```

Call `dispatch` with `to` (the UUID), `title` and optional `body`. Keep the returned receipt private. Call `dispatch_status` with that receipt to read status, note and result. Each dispatch creates a new job. Check the owner interface before repeating an ambiguous dispatch.

Huginn can track the larger goal with its tasks tool. Heimdall stores the job and inbox locally. A coordinator needs to check the receipt to learn when the job finishes.
