# Heimdall

Heimdall lets you give an AI assistant a task, answer its questions and collect the result. Each assistant gets a separate identity (a *resident*) with its own inbox. You can use Heimdall on its own or [connect it to Huginn](docs/huginn.md) so an outside assistant can ask an internal agent for help.

For example, ask a ChatGPT dot to compare two trip plans. It can ask you which dates work and return a recommendation. If it needs to book anything, have it request approval first. The assistant must respect the decision. Heimdall can't block actions the assistant takes in other apps.

## Try one task

You'll need Go 1.27.5 and an assistant that supports MCP over HTTP. For a cloud assistant, set up an HTTPS reverse proxy to `127.0.0.1:7841` and replace the example host below. **Keep port 7842 private.** It controls all residents and tasks.

```sh
go build -o heimdall ./cmd/heimdall
./heimdall serve -public-url https://heimdall.example.com
```

1. In your [assistant's connector settings](docs/assistants.md), add `https://heimdall.example.com/mcp` and choose OAuth.
2. Check the client and destination on the consent page. In a second terminal, replace `REQUEST_CODE` with the full `ar_…` request ID in your browser. Keep the page open until it returns to the assistant.

   ```sh
   ./heimdall connect approve REQUEST_CODE -name Scout
   ./heimdall dispatch Scout "Compare a weekend in Kyoto with a weekend in Osaka. Return two trade-offs."
   ```

3. Ask the assistant to call `whoami` and `inbox`, read the task with `task_get` and report the result with `task_update`. Run `./heimdall state` to see the result.

Once that works, [set up automatic delivery](docs/assistants.md) if your assistant supports it. Connecting a tool alone doesn't start background work.

## Share a project

To let Scout check milestones and propose a journal entry, [choose its tools and notes](docs/capabilities.md). You can require approval for each write. An assistant can also [ask an internal agent](docs/huginn.md#return-an-answer-to-the-assistant) to investigate a question and return an answer.

## Guides

- [Choose an assistant](docs/assistants.md) covers Dots, Claude Duet, Muse, Gemini Agent, Grok Bot, Siri AI and Raycast AI.
- [Manage access and tasks](docs/access.md) explains resident tokens, connection revocation, approvals and wake settings.
- [Share Muninn notes](docs/memory.md) covers folders, permissions and version checks.
- [Connect Huginn](docs/huginn.md) covers handoffs and sharing selected project information.
- [Run and maintain Heimdall](docs/operations.md) covers Docker, backups, recovery, testing and schema changes.

Heimdall started as the daemon in Raven's Rest. Raven's Rest now runs as a Herdr mod and uses the same private owner API as the CLI.

## License

The source code and documentation for Heimdall are licensed under the [Apache License 2.0](LICENSE). Third-party materials retain their own licenses.

Copyright (c) progamesigner
