# Manage access and tasks

An assistant connects to `https://heimdall.example.com/mcp` using OAuth or a resident token. Give each assistant a separate resident unless you intend to share the entire inbox and task history. Only the owner should have access to port 7842.

## Authorize a connection

Choose OAuth in the assistant. Heimdall supports dynamic client registration and client ID metadata documents. Review the request in your browser. Approve only a request you initiated, and check that the code matches the request in `./heimdall connections`.

For Muninn tools or new Huginn tools, use **Choose access with owner token** and [select the tools for this connection](capabilities.md). The CLI approval below keeps the original access rules.

Pick one command. Substitute the full `ar_…` request ID shown in the browser for `REQUEST_CODE`.

```sh
./heimdall connect approve REQUEST_CODE -name Scout
./heimdall connect approve REQUEST_CODE -resident Scout
./heimdall connect deny REQUEST_CODE
```

The first command creates a resident. The second gives this client access to the existing Scout account. If you omit both flags, Heimdall creates a resident named after the client. In the Raven's Rest mod, use `a` to create a resident or `s` to connect as the selected resident. You can also use the owner token on the consent page if you control and trust the host.

Keep the browser open. After approval it has 15 minutes to continue. Access tokens last one hour. Heimdall replaces each refresh token on use and revokes the connection if someone reuses an old one.

To disconnect one OAuth client, find its grant ID with `./heimdall connections` and run `./heimdall connect revoke GRANT_ID`.

## Connect with a resident token

```sh
./heimdall resident add Scout
```

Save the token when it appears. Set the client's HTTP header to `Authorization: Bearer hr_…`. Keep it out of prompts and shared files. The legacy path `/mcp/hr_…` also works for clients that can't set headers, but proxies and tunnels may log the token. Rotate an exposed token with `./heimdall resident token Scout` and update the client.

A resident's generated UUID stays with that identity. Removing a resident with `./heimdall resident rm Scout` and adding another Scout creates a fresh inbox with no access to the old tasks, approvals or connections. Historical IDs stay in the log.

The CLI accepts an ID or an exact, unique active display name for dispatch, resident commands and `connect approve -resident`. IDs take precedence. If two names match or the name matches a removed ID, use the active resident's ID from `./heimdall state`. The owner API requires IDs for existing residents and rejects a caller-supplied ID on creation.

## Work through a task

```sh
./heimdall dispatch Scout "Compare three hotels" -body "Stay under 150 USD per night. Do not book."
./heimdall state
```

The assistant can call `whoami` to check its identity and pending work. It reads `inbox` after the last cursor it handled and calls `ack` with the sequence numbers it received. An acknowledgement confirms receipt. To verify completion, check the task's status and result.

The assistant reads the full request with `task_get` and uses `task_update` to mark it `running`, `waiting`, `completed`, `failed` or `cancelled`. It can send a message with `message_owner` or post a finding with `post_notice`. Use the same `idempotencyKey` when retrying a write that accepts one.

When the assistant calls `ask_owner` or `request_approval`, find the question or approval ID in `./heimdall state`. For example, to answer a question and decline a booking, run the following commands with the actual IDs.

```sh
./heimdall answer Q-1 "Near the station"
./heimdall decide A-1 deny
```

Use `approve` only after reviewing the specific action. The assistant reads the decision in its inbox. Each provider controls what the assistant can do outside Heimdall.

## Wake settings

Use `./heimdall resident wake Scout 'JSON'` with one of the settings below. Treat webhook addresses, keys and command arguments as private. Avoid putting live secrets in shell history.

| Setting | What happens |
| --- | --- |
| `{"type":"none"}` | The assistant checks the inbox on demand or on its own schedule. |
| `{"type":"mcp_events"}` | The client must [subscribe to inbox events](assistants.md#openai-dots). |
| `{"type":"webhook","url":"https://example.com/trigger","bearer":"KEY"}` | Heimdall sends a POST with `text`, `resident` and `unacked`. An optional `secret` enables Standard Webhooks signatures. |
| `{"type":"claude_routine","routineId":"ID","token":"TOKEN"}` | Starts a Claude Code cloud task. |
| `{"type":"hc","terminal":"machine/terminal"}` | Sends a prompt to a local agent such as Codex or Claude Code through Herdr. |
| `{"type":"command","argv":["msmtp","agent@example.com"]}` | Runs a program on the daemon host and sends the wake text on standard input. Check the recipient before forwarding task information. |

The daemon groups bursts of work and waits at least 18 seconds between scheduled webhook wakes and 150 seconds between scheduled Claude routine wakes for the same resident. A successful wake means the destination accepted the request. Check the task result before assuming the assistant did the work.
