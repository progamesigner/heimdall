# Run and maintain Heimdall

## Network and storage

[Build from source](../README.md#try-one-task) or use Docker. Export `HEIMDALL_DATABASE_URL` and `HEIMDALL_OWNER_TOKEN` before starting the container. Use a PostgreSQL address reachable from inside the container.

```sh
docker build -t heimdall .
docker run --name heimdall -e HEIMDALL_DATABASE_URL -e HEIMDALL_OWNER_TOKEN \
  -p 127.0.0.1:7841:7841 -p 127.0.0.1:7842:7842 \
  -e HEIMDALL_PUBLIC_URL=https://heimdall.example.com heimdall
```

Run CLI commands inside this container with `docker exec heimdall /heimdall state`, replacing `state` as needed. The minimal image doesn't include local wake programs like `hc` or `msmtp`.

Forward HTTPS traffic to port 7841 only. Port 7842 serves the private owner API. Keep the container on a trusted network because both listeners bind to all interfaces inside the container.

For a temporary test with dummy data you can run `ssh -R 80:localhost:7841 nokey@localhost.run`. Use the assigned HTTPS origin as the public URL. The free domain can change within minutes, which breaks existing OAuth connections.

| Setting | Purpose |
| --- | --- |
| `-public` / `-owner` | Native listeners default to `127.0.0.1:7841` and `127.0.0.1:7842`. |
| `-public-url` / `HEIMDALL_PUBLIC_URL` | Exact public base URL for the OAuth issuer, without `/mcp`. If omitted, Heimdall uses the request host and assumes HTTPS outside localhost. |
| `HEIMDALL_DATABASE_URL` | Required for `serve`. Use a dedicated PostgreSQL database with permission to create tables. |
| `HEIMDALL_OWNER_URL` | CLI destination, normally `http://127.0.0.1:7842`. |
| `HEIMDALL_OWNER_TOKEN` | Required for the daemon and CLI. Give every replica the same random token and keep it private. |
| `HEIMDALL_LOG_LEVEL` | Defaults to `info`. Use `debug` to trace MCP methods and tool names during setup. |

## Kubernetes

- Multiple daemons can share one database. Another replica can take over unfinished notifications, so recipients may receive duplicates.
- Set `HEIMDALL_DATABASE_URL` and `HEIMDALL_OWNER_TOKEN` from a Secret and `HEIMDALL_PUBLIC_URL` to the HTTPS address that agents use.
- Set `terminationGracePeriodSeconds` to at least 40. Heimdall allows 35 seconds for shutdown, including up to 30 seconds for an in-flight delivery.
- Probe `GET /healthz` on port 7841. It answers as long as the process serves HTTP.
- Route only port 7841 through an Ingress. Limit port 7842 to the Pods of the owner's tools with a NetworkPolicy.

## Back up and recover

Use PostgreSQL backups. Keep them private because they contain credentials and webhook secrets. Stop all replicas before restoring. A restore can undo revocations and bring back pending work, so review access and deliveries before restarting.

## Development

Each test creates and drops its own schema. Use a disposable PostgreSQL database.

```sh
createdb heimdall_test
export HEIMDALL_TEST_POSTGRES_URL=postgres:///heimdall_test
go test -race ./...
```

[schema.sql](../internal/store/schema.sql) is the v0.2.0 baseline. Add numbered SQL files to [migrations](../internal/store/migrations). Startup applies them in order under the hub advisory lock. A lock wait over three seconds aborts the transaction. Retry startup after the lock clears.

Roll out the build with migration 002 first. It keeps schema version 1 and exposes the old names through writable views. Both builds can read and write the same grants and tokens. You can roll back to v0.2.0 while these views exist. Keep the public URL and owner token unchanged.

Wait until every v0.2.0 process has exited before rolling out migration 003. It drops the compatibility views and columns and sets schema version 2. The migration 002 build works with either version. Roll back to that build if needed. A v0.2.0 process will refuse to start on version 2.

The tool names from before the nine-tool core, such as `task_get` and `task_update`, have no aliases. Clients that used them get `unknown tool` and must refresh their tools. The Huginn and Muninn bridge is gone too, and its `HEIMDALL_BRIDGE`, `HEIMDALL_HUGINN_TOKEN`, `HEIMDALL_DISPATCH_TOKEN` and `HEIMDALL_MUNINN_TOKEN` settings are ignored.
