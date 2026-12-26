# Share project updates with an assistant

Use a summary if the assistant only needs the current milestone. Share one live note for frequent updates. To let the assistant search a folder or contribute to it, give it a separate grant. Sharing is off by default.

## Choose what to share

Run `heimdall state` and copy the resident’s ID. A display name can belong to more than one resident. Use a separate resident for each assistant if they need different permissions.

Add the following fields to the JSON file named by `HEIMDALL_BRIDGE`. Replace the example ID in both places with the resident’s ID. Keep your existing [Huginn settings](huginn.md) and omit any section you don’t need.

```json
{
  "Projects": {
    "2b7529de-b45e-4060-9d68-7bb15a6ae1da": {
      "odin": "The prototype works locally. The next step is to review the rollout plan."
    }
  },
  "Memory": {
    "URL": "https://muninn.example.com/mcp",
    "Notes": {
      "2b7529de-b45e-4060-9d68-7bb15a6ae1da": {
        "odin": "Agents/projects/odin/shared-status.md"
      }
    }
  }
}
```

- For a **summary**, use `Projects`. The assistant calls `project_status` without arguments to see its summaries. Edit the file and restart Heimdall to change the text.
- For a **live note**, create a dedicated Markdown note in Muninn and map a short alias to its exact vault-relative path. Use the full MCP endpoint. If your endpoint requires a bearer token, set `HEIMDALL_MUNINN_TOKEN` in the daemon’s environment. Keep credentials out of the JSON file.

Use HTTPS or loopback HTTP. All requests use Muninn’s `default` agent and `default` user. Direct sharing works independently of Huginn.

## Let an assistant search or contribute

This example lets one resident search and read a folder. The assistant can also add entries to a separate log with your approval. Merge `Grants` into the existing `Memory` object and `Capabilities` at the top level.

```json
{
  "Memory": {
    "URL": "https://muninn.example.com/mcp",
    "Grants": {
      "2b7529de-b45e-4060-9d68-7bb15a6ae1da": {
        "updates": {
          "Path": "Agents/projects/odin/shared/",
          "Permissions": ["list", "search", "read"]
        },
        "log": {
          "Path": "Agents/projects/odin/assistant-log.md",
          "Permissions": ["read", "append"]
        }
      }
    }
  },
  "Capabilities": {
    "2b7529de-b45e-4060-9d68-7bb15a6ae1da": {
      "memory_append": "approval"
    }
  }
}
```

A directory ending in `/` covers all current and future Markdown notes below it. A file ending in `.md` covers only that file. Use full virtual paths beginning with the managed folder name, usually `Agents/`. Muninn’s own permissions still apply.

`Memory.Grants` and `Memory.Notes` are independent. The optional [Capabilities](capabilities.md) rules apply to each tool across the resident’s aliases. The default `allow` permits immediate use of granted operations, including writes. Choose `approval` to review each call or `deny` to disable the tool. A rule cannot grant access to additional paths.

| Permission | Tool | How to use it |
| --- | --- | --- |
| `list` | `memory_list` | List the names in an alias. |
| `search` | `memory_search` | Supply a `query`. Requires Muninn recall. |
| `read` | `memory_read` | Read the content and version. |
| `create` | `memory_create` | Supply `content`. Fails if the note exists. |
| `update` | `memory_update` | Replace the whole note with `content` if `version` still matches. |
| `append` | `memory_append` | Add `content` including any needed newline. Requires the current `version`. |

Every operation takes an `alias`. For reads and writes, supply a relative `path` such as `milestones/review.md` for a directory. Omit it for a file. Listing and search return up to 50 relative names in `items`. An empty name means the file alias itself. Repeat the same request with the returned `cursor` for another page. Search reveals which names match the query, even without read permission.

To add an entry to the log, call `memory_read` with `{"alias":"log"}`. Copy the returned version into a `memory_append` request.

```json
{"alias":"log","version":"<version from memory_read>","content":"\nReviewed the rollout plan."}
```

Wait for the decision in the inbox. If approved, repeat the same arguments with the returned `approvalId`. Each successful write returns the new version. Heimdall implements append by reading the note and conditionally replacing it with the combined text. If someone edited it, read again and review the change. After a timeout, check whether your edit landed before repeating it.

## Verify and revoke access

Restart Heimdall after configuration changes. For OAuth, select the tools on the browser consent page and reconnect to approve new tools. CLI OAuth approval supports only the original four optional tools (`project_status`, `read_project`, `handoff` and `notify_owner`). A resident token can use all tools enabled for its resident. Refresh the assistant’s tool list if necessary.

Ask the assistant to call `read_project` with `{"project":"odin"}`. Heimdall reads the latest note on each call. Try an unlisted alias from the same assistant and check that it cannot retrieve a note.

The assistant gets the entire note, including front matter, links and future edits. Keep it under 64 KiB and review it for private details. Heimdall doesn’t follow links, but the text can reveal private names and paths. If the original note includes sensitive information, use a separate summary or ask the internal agent for a specific answer.

To revoke access, remove the alias or resident from the relevant sections and restart Heimdall. This stops future access. Copies already delivered may remain in the assistant’s conversation history.

## Verify with a temporary vault

Developers with a local Muninn binary can run this test in an empty vault. It checks all six operations, including write conflicts.

```sh
HEIMDALL_TEST_MUNINN_BIN=/path/to/muninn go test -race ./internal/huginn -run TestMemory -count=1
```
