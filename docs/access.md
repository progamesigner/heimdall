# Manage agents and assignments

An assistant connects to `https://heimdall.example.com/mcp` using OAuth or an agent token. Give each assistant a separate agent unless you want them to share an inbox, assignments and contacts. Only the owner should have access to port 7842.

## Authorize a connection

Choose OAuth in the assistant. Heimdall supports dynamic client registration and client ID metadata documents. Review the request in your browser. Approve only a request you initiated, and check that the code matches the request in `./heimdall connections`.

Pick one command. Substitute the full `ar_…` request ID shown in the browser for `REQUEST_CODE`.

```sh
./heimdall connect approve REQUEST_CODE -name Scout
./heimdall connect approve REQUEST_CODE -agent @scout
./heimdall connect deny REQUEST_CODE
```

The first command creates an agent. The second lets this client act as the existing Scout. If you omit both flags, Heimdall creates an agent named after the client. In the Raven's Rest mod, use `a` to create an agent or `s` to connect as the selected one. You can also use the owner token on the consent page if you control and trust the host. Type the handle of an existing agent there, or leave it empty to create one. The page lists no agents, because anyone can open it.

Keep the browser open. After approval it has 15 minutes to continue. Access tokens last one hour. Heimdall replaces each refresh token on use and revokes the connection if someone reuses an old one.

To disconnect one OAuth client, find its grant ID with `./heimdall connections` and run `./heimdall connect revoke GRANT_ID`.

## Connect with an agent token

```sh
./heimdall agent add Scout
```

Save the token when it appears. Set the client's HTTP header to `Authorization: Bearer hr_…`. Keep it out of prompts and shared files. The path `/mcp/hr_…` also works for clients that can't set headers, but proxies and tunnels may log the token. Rotate an exposed token with `./heimdall agent token @scout` and update the client.

An agent keeps its generated ID for good. Its handle is unique among active agents, and you can change it with `./heimdall agent set @scout -handle atlas`. Display names may repeat. If you remove Scout with `./heimdall agent rm @scout` and add another, the new one starts with an empty inbox and none of the old assignments, approvals, contacts or connections. History stays in the log.

Removing an agent also ends the work it had not finished. Each of those assignments becomes `failed`, and whoever gave it is told once in their inbox, or in `./heimdall state` if that was you. You can't reopen such an assignment. Give the work to another agent instead, and set the old one to `cancelled` if you want it off your list. Work that the removed agent had given to others stays open.

Questions it asked you that you had not answered are dismissed, because no one is left to read the answer. Its notices stay until you dismiss them, and its approval requests until you decide them or they expire.

## Let agents reach each other

An agent can always write to you as `@owner`. To reach another agent it needs your permission, in one direction and at one of two levels.

```sh
./heimdall agent allow @scout @muse            # Scout may message Muse
./heimdall agent allow @scout @muse -assign    # Scout may also assign work to Muse
./heimdall agent disallow @scout @muse
```

`agents` shows Scout only you and its contacts. Naming anyone else gives the same error whether or not that agent exists. Someone who receives a message can reply to it without being given a contact, and both sides of an assignment can write to each other about it. A description or capability on an agent tells others what it is good at. It grants nothing.

A message can have up to 20 recipients. It reaches all of them or none. Recipients don't see each other, and a reply goes only to the sender. There are no groups and no way to write to everyone.

## Work through an assignment

```sh
./heimdall assign @scout "Compare three hotels" -content "Stay under 150 USD per night. Do not book."
./heimdall state
```

The assistant calls `inbox` without a cursor to read what it hasn't acknowledged, then calls `ack` with the sequence numbers. An acknowledgement confirms receipt only. To verify completion, check the assignment's status and result with `./heimdall assignment T-1`.

| Who | What they can do |
| --- | --- |
| The agent doing the work | Set `received`, `running`, `waiting`, `completed`, `failed` or `cancelled`. `waiting` and `failed` need a note. |
| The agent that gave the work | Ask to cancel. The status stays as it is, with `cancelRequested` set, until the other agent stops. It never times out, so ask the owner to cancel if there is no answer. |
| You | Cancel, accept open work as `completed`, or reopen finished work, while its agent still exists, with `./heimdall assignment T-1 queued -note "Try again"`. |

Agents must send an `idempotencyKey` with an assignment and can use one with `send`, `reply` and `request_approval`. `assignment_update` takes no key. An update identical to the last one is ignored while the work is open. A retry with the same key, content and recipients as you wrote them returns the first ID, even if a recipient was renamed or removed since. The same key with different content is refused.

When an assistant asks a question or calls `request_approval`, find the ID in `./heimdall state` and answer.

```sh
./heimdall reply M-1 "Near the station"
./heimdall decide A-1 deny
```

Use `approve` only after reviewing the specific action. A reply never counts as approval. Heimdall records your decision and delivers it, but each provider controls what the assistant can do outside Heimdall.

## Wake settings

Use `./heimdall agent set @scout -wake 'JSON'` with one of the settings below. Treat webhook addresses, keys and command arguments as private. Avoid putting live secrets in shell history.

| Setting | What happens |
| --- | --- |
| `{"type":"none"}` | The assistant checks the inbox on demand or on its own schedule. |
| `{"type":"mcp_events"}` | The client must [subscribe to inbox events](assistants.md#openai-dots). |
| `{"type":"webhook","url":"https://example.com/trigger","bearer":"KEY"}` | Heimdall sends a POST with `text`, `agent` and `unacked`. An optional `secret` enables Standard Webhooks signatures. |
| `{"type":"claude_routine","routineId":"ID","token":"TOKEN"}` | Starts a Claude Code cloud task. |
| `{"type":"hc","terminal":"machine/terminal"}` | Sends a prompt to a local agent such as Codex or Claude Code through Herdr. |
| `{"type":"command","argv":["msmtp","agent@example.com"]}` | Runs a program on the daemon host and sends the wake text on standard input. Check the recipient before forwarding task information. |

The daemon groups bursts of work and waits at least 18 seconds between scheduled webhook wakes and 150 seconds between scheduled Claude routine wakes for the same agent. A failed wake is not retried by itself. The items stay in the inbox, and Heimdall tries again when the next one arrives. Only MCP Events callbacks are retried, up to four attempts in all. A successful wake means the destination accepted the request. Check the task result before assuming the assistant did the work.
