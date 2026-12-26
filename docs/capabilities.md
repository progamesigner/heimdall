# Choose what each assistant can do

Use one resident per assistant. A resident has its own inbox. An OAuth connection can use a subset of that resident’s tools. Connections to the same resident share inbox items, including answers and decisions. Use separate residents if you want separate histories.

## Start with a project journal

Suppose you want an assistant to read milestones and propose additions to a journal. Create a resident with `heimdall resident add Scout` and keep its token private. Copy the UUID from `heimdall state`. Prepare a journal note in Muninn and put only shareable milestones in the folder.

Save this JSON as a private file on the Heimdall host. Replace the UUID in both places and check the paths. Set `HEIMDALL_BRIDGE` to its filename and `HEIMDALL_MUNINN_TOKEN` to the service credential if required. Restart Heimdall.

```json
{
  "Memory": {
    "URL": "https://muninn.example.com/mcp",
    "Grants": {
      "11111111-1111-4111-8111-111111111111": {
        "milestones": {
          "Path": "Agents/projects/odin/shared/",
          "Permissions": ["list", "search", "read"]
        },
        "journal": {
          "Path": "Agents/projects/odin/journal.md",
          "Permissions": ["read", "append"]
        }
      }
    }
  },
  "Capabilities": {
    "11111111-1111-4111-8111-111111111111": {
      "memory_append": "approval"
    }
  }
}
```

1. In the assistant, connect to Heimdall over OAuth. Select **Choose access with owner token** in the browser, pick Scout and check the tools you want. The optional boxes start unchecked.
2. Ask the assistant to list the milestones, then read the journal. It should see aliases and relative filenames. Check that `memory_update` is absent.
3. Ask it to append a line using the current journal version. Confirm that the call returns `pending` and the journal is unchanged.
4. Check the arguments with `heimdall state`. Approve or deny the request with `heimdall decide A-1 approve` or `heimdall decide A-1 deny`. Use the actual ID.
5. After approval, the assistant repeats the same call with the returned `approvalId`. Have it read the journal again to verify the addition.

## How permissions combine

| Setting | Effect |
| --- | --- |
| `Memory.Grants` | Names the exact files or folders and operations. Each operation applies only to its listed aliases. |
| `Projects` and `Memory.Notes` | Independently enable the original summary and single-note readers. |
| `Residents` | Lists assistants eligible for Huginn and private dispatch. Direct memory access is independent. |
| `Capabilities` | Applies a per-resident rule to each optional tool. `allow` permits direct calls, `approval` requires a decision for each call, and `deny` hides and blocks the tool. |
| Browser OAuth selection | Limits this connection to the checked optional tools and the resident’s current permissions. A checkbox covers all current and future aliases for that operation. |
| Resident token | Uses the resident’s full configured permissions, including any approval rules. |

For [memory](memory.md), the grant itself allows the named operations unless a capability rule restricts them. A capability rule alone cannot open a path. For [Huginn](huginn.md), explicitly list each tool you want under the resident’s capabilities. Omitting the entire policy for a Huginn resident preserves the original `handoff` and `notify_owner` tools. An empty policy object disables those two as well. Basic inbox, task, question and approval tools stay available.

An internal agent can use its own tools when answering `ask_agent`. Grant it access only to data that the outside assistant may receive. Direct Muninn permissions do not restrict an internal agent.

## Review and revoke

Run `heimdall connections`. The `tools` field records the grant at consent time. An empty list means basic access only. A null value marks an older or CLI-approved connection, limited to the original optional tools `handoff`, `notify_owner`, `project_status` and `read_project` where configured. Use browser consent for the new tools.

Run `heimdall connect revoke GRANT_ID` to disconnect a client. To narrow a resident’s access, edit the file and restart Heimdall. Refresh the tool list in the assistant. Granting a new tool to an OAuth client requires a new consent. Copies the assistant already received and schedules it already created remain outside Heimdall’s control.

## What an approval covers

Heimdall records the full JSON preview in its local event log. Keep secrets out of arguments. The preview must fit in 4,000 characters, including JSON punctuation and escaping. Split long additions into separate reviewed entries. Decisions expire 30 minutes after the request. These tool approvals are local to Heimdall and appear in the owner interface. The assistant’s ordinary `request_approval` tool cannot authorize a gated call.

An approval is valid once for the same resident, tool, arguments and bridge configuration. Heimdall consumes it before contacting the service. If delivery fails or a version changes, check the destination before requesting another approval. A schedule approval covers its entire recurrence.
