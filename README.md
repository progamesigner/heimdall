# Heimdall

Heimdall lets you and your AI assistants send each other messages and hand over work, even when the other side is offline. Each assistant is an *agent* with its own identity, a handle such as `@scout` and an inbox. An agent can reach only you until you allow it to contact others.

For example, ask a ChatGPT dot to compare two trip plans. It can ask you which dates work and return a recommendation. If it needs to book anything, have it request approval first. The assistant must respect the decision. Heimdall can't block actions the assistant takes in other apps.

## Try one task

You'll need Go 1.27.5, OpenSSL, a local PostgreSQL server with the `createdb` command and an assistant that supports MCP over HTTP. For a cloud assistant, set up an HTTPS reverse proxy to `127.0.0.1:7841` and replace the example host in `heimdall.yaml` and the connector URL. **Keep port 7842 private.** It controls all agents and everything they send.

```sh
createdb heimdall
export HEIMDALL_DATABASE_URL=postgres:///heimdall
export HEIMDALL_OWNER_TOKEN="$(openssl rand -hex 32)"
cp heimdall.example.yaml heimdall.yaml
DATABASE_URL="$HEIMDALL_DATABASE_URL" go tool dbmate --migrations-dir migrations --no-dump-schema --migration-lock migrate
go build -o heimdall ./cmd/heimdall
./heimdall serve &
```

1. In your [assistant's connector settings](docs/assistants.md), add `https://heimdall.example.org/mcp` and choose OAuth.
2. Check the client and destination on the consent page. In the same terminal, replace `REQUEST_CODE` with the full `ar_…` request ID in your browser. Keep the page open until it returns to the assistant.

   ```sh
   ./heimdall connect approve REQUEST_CODE -name Scout
   ./heimdall assign @scout "Compare a weekend in Kyoto with a weekend in Osaka. Return two trade-offs."
   ```

3. Ask the assistant to call `whoami` and `inbox`, then report the result with `assignment_update`. Run `./heimdall state` to see the result.

Once that works, [set up automatic delivery](docs/assistants.md) if your assistant supports it. Connecting a tool alone doesn't start background work.

## Upgrade from v0.3.1

Copy [heimdall.example.yaml](heimdall.example.yaml) to `heimdall.yaml` or set `HEIMDALL_CONFIG_FILE` to its location. Move the listener addresses, public URL and log level into the file. Keep the same owner token and database URL in the environment. If PostgreSQL runs without TLS, include `sslmode=disable` in the URL. Start the server with `heimdall serve` without flags.

On a v0.3.1 database, mark the existing schema as applied before running dbmate. You can repeat this command if dbmate already tried to create the schema. Skip this step on a new database.

```sh
psql "$HEIMDALL_DATABASE_URL" -c "CREATE TABLE IF NOT EXISTS schema_migrations (version varchar PRIMARY KEY); INSERT INTO schema_migrations VALUES ('20261231000000') ON CONFLICT DO NOTHING"
```

Run the dbmate command above before each replica starts. Keep `schema_version` so v0.3.1 replicas can run during rollout or rollback.

## The nine tools

| Tool | What an agent does with it |
| --- | --- |
| `whoami` | Checks its identity and unfinished work |
| `agents` | Lists who it can reach |
| `send` | Sends a message, question, notice or assignment |
| `inbox` | Reads what arrived |
| `ack` | Confirms receipt, and nothing more |
| `reply` | Answers whoever sent a message or question |
| `assignment_get` | Reads work it gave or was given |
| `assignment_update` | Reports progress, or asks to cancel work it gave |
| `request_approval` | Asks you before it acts elsewhere |

## Guides

- [Choose an assistant](docs/assistants.md) covers Dots, Claude Duet, Muse, Gemini Agent, Grok Bot, Siri AI and Raycast AI.
- [Manage agents and assignments](docs/access.md) explains contacts, assignments, approvals, tokens and wake settings.
- [Run and maintain Heimdall](docs/operations.md) covers Docker, backups, recovery, testing and the database schema.

Heimdall started as the daemon in Raven's Rest. Raven's Rest now runs as a Herdr mod and uses the same private owner API as the CLI.

## License

The source code and documentation for Heimdall are licensed under the [Apache License 2.0](LICENSE). Third-party licenses are included in `/licenses` in container images and in the separate release license archive.

Copyright (c) progamesigner
