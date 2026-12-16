# MCP gateway

The MCP gateway is an **opt-in capability** (a site-level switch, not a plugin chain). It
aggregates upstream MCP servers registered on the admin plane into a downstream MCP endpoint:
authentication with the same data-plane `sk-…` key, per-key server/tool grants, server-prefixed
tool names, per-request session-ownership checks, and an audit row for every tool call. It is
**off by default**: with `-mcp-enabled=false` (the default) none of the `/mcp*` or
`/admin/mcp/*` routes are registered (404), and the existing LLM data plane is unchanged.
Enabling it requires no extra service, but an existing MySQL instance needs the incremental
schema script.

This document is the source of truth for capabilities, client setup examples and
authentication/authorisation semantics. The HTTP contract (endpoints, fields, error codes) is in
[API.md](API.md) §3.13 and §5 and [openapi.yaml](openapi.yaml); deployment and configuration
are in [deploy.md](deploy.md); the console page is described in
[WEBUI.zh-CN.md](WEBUI.zh-CN.md). The Chinese mirror is
[mcp.zh-CN.md](mcp.zh-CN.md).

## Core configuration

| Flag | Environment variable | Default | Notes |
|------|----------------------|---------|-------|
| `-mcp-enabled` | `AIGATE_MCP_ENABLED` | `false` | Site-level switch; with `false` no MCP route is registered. |
| `-mcp-call-retention-days` | `AIGATE_MCP_CALL_RETENTION_DAYS` | `30` | Days to retain `mcp_tool_calls` rows (`0` = keep forever); must be >= 0 and <= 36500. |

Precedence is flag > environment variable > default. The full configuration table is in
[deploy.md](deploy.md). The per-call upstream timeout is configured per server with
`timeout_seconds` (default 60) and applies **only to the context of a single RPC**, never to
`http.Client.Timeout`: SSE is a long-lived connection and a client-level timeout would cut the
session periodically. The tool catalog caches for 60 seconds by default (shorter if the upstream declares a shorter TTL hint), catalog fan-out is capped at 16,
and a single `tools/list` is capped at 2000 tools (truncated and marked in
`_meta["aigate/truncated"]`).

## Enabling it

1. **Create the tables**: a fresh install only needs `sql/init.sql` (it already contains every
   table); an existing MySQL instance runs `sql/20261214-mcp-gateway.sql`. That script contains
   only `CREATE TABLE IF NOT EXISTS` and **can be re-run**, unlike the other four incremental
   scripts. SQLite gets them from AutoMigrate at startup.
2. **Flip the switch**: restart with `-mcp-enabled=true` (or `AIGATE_MCP_ENABLED=true`).
   `GET /mcp/enabled` then returns `{"enabled": true}` without authentication — a boolean only,
   never a catalog or grant information.
3. **Register upstream servers**: `POST /admin/mcp/servers`, creating a credential first if
   `auth_mode=credential` is needed. `POST /admin/mcp/servers/test` probes an unsaved form and
   `POST /admin/mcp/servers/{id}/test` a saved server;
   `GET /admin/mcp/servers/{id}/tools` returns the full catalog (including filtered-out tools,
   each marked `allowed`). Every write reloads the registry and invalidates the catalog cache
   immediately.
4. **Grant servers to keys**: `PUT /admin/keys/{id}` accepts `mcp_servers` as a **full
   replacement**, e.g. `[{"server_id": 1, "allowed_tools": ["echo"]}]`; `allowed_tools: []`
   means all tools of that server (still bounded by the server-level allow/deny lists). Omitting
   the field leaves grants untouched. Admin `POST /admin/keys` does **not** accept it; the user
   plane `POST|PUT /api/user/keys` does, but only within the union of servers and tools already
   granted to that user's existing keys — anything beyond it is 403, so a regular user cannot
   self-grant arbitrary MCP servers.
5. **Connect a client**: see "Client setup examples" below.

The three tables are `mcp_servers` (registry), `api_key_mcp_servers` (per-key grants) and
`mcp_tool_calls` (tool-call audit). Deleting a server deletes its grant rows in one transaction;
deleting a credential still referenced by an MCP server returns 409
`credential is referenced by %d mcp server(s); detach them before deleting`.

## Endpoints

| Method | Path | Notes |
|--------|------|-------|
| POST | `/mcp` | Aggregate endpoint, Streamable HTTP JSON-RPC |
| GET | `/mcp` | SSE stream of the aggregate endpoint |
| DELETE | `/mcp` | End the session |
| GET | `/mcp/enabled` | Unauthenticated switch probe, returns only `{"enabled": true}` |
| POST / GET / DELETE | `/mcp/{name}` | Single-server endpoint, exposing only that server |
| GET | `/mcp/sse` | Legacy SSE: open the stream |
| POST | `/mcp/sse` | Legacy SSE: message return (with `?sessionid=`) |

`/mcp/enabled` and `/mcp/sse` are literal patterns and win over `/mcp/{name}`; `/mcp/a/b` is
404. `/mcp/sse/messages` is **not registered**: the legacy SSE `endpoint` event supplies the
return URL with `?sessionid=`, and clients POST to that URL. The aggregate endpoint can
**narrow** the scope with `?servers=a,b` or `x-mcp-servers: a,b` (query parameter first),
matching `name` or `alias`; it can never widen the granted set.
The narrowing is re-evaluated on every `sk-`-authenticated Streamable HTTP request (including
GET/DELETE carrying a session id). For legacy `/mcp/sse`, the server scope is fixed when the
`GET /mcp/sse` stream is opened (the SDK handler context derives from that GET); every later
request intersects that frozen set with the key's current grants — it can shrink, never grow —
and re-reads per-key `allowed_tools`. Message-return POSTs to `/mcp/sse` do **not** accept
`?servers=` / `x-mcp-servers`; `/mcp/{name}` has no narrowing.

## Authentication and authorisation

- Every MCP HTTP request (including GET/POST/DELETE carrying a session id) is authenticated
  again. `x-api-key` takes precedence over `Authorization: Bearer`; both carry an `sk-…`
  data-plane key. Tokens are never accepted from the query string. Key lookup by hash,
  `enabled` and expiry checks follow the data-plane semantics (an expired key also emits one
  `key.expired` event). A missing token yields `401 missing API key`; unknown, disabled and
  expired keys all yield `401 invalid API key`, so the reason cannot be distinguished.
- The accessible server set then comes from `api_key_mcp_servers`. Disabled or deleted servers
  are absent from the registry and never invented. The single-server endpoint additionally
  requires `name` to be granted, otherwise `403 MCP server is not available to this key`.
  Streamable HTTP computes the scope per request and passes it to the middleware through an
  internal header; the SDK handler context derives from the initialize request and only carries
  a narrowing fallback. Legacy SSE is the exception: the server scope from the stream-opening
  GET is placed in that GET's context (from which the SDK handler context derives), then
  intersected with the current grants on every request; tool-level grants are still re-read
  per request, and `?servers=` / `x-mcp-servers` do not apply to SSE POST.
- Three tool-narrowing layers apply in order: server-level `tool_denylist` (wins) →
  server-level `tool_allowlist` → per-key `allowed_tools`. No lower layer can bypass a higher
  one. `tools/list` shows only the final visible tools; `tools/call` with an ungranted tool name
  returns JSON-RPC `-32602`.
- Upstream credentials are injected by `auth_mode`: `none` injects nothing, `credential`
  references the credential vault and resolves it at call time (a disabled credential makes the
  call return `-32603` with no fallback to other credentials). `custom_headers` accepts string
  values only and forbids `Authorization` / `x-api-key`; cross-host redirects strip credential
  headers, and outbound traffic uses the SSRF policy in [deploy.md](deploy.md) (the always-denied
  set, including cloud metadata addresses, is blocked in every configuration).
- Responses, WebUI pages and audit rows never contain upstream credential plaintext; the admin
  server object returns only `credential_id`.

**Session binding.** The session id is bound to the key that opened it and re-checked on every
request: POSTing to someone else's legacy SSE `sessionid` returns 401, and reusing someone
else's `Mcp-Session-Id` on Streamable HTTP returns `403 session does not belong to this key`.
Neither transport may reuse another key's tool scope.

## Tool names and catalogs

Tool names are `{prefix}-{tool}`, with `prefix` taken from the server's `alias` (else `name`),
computed on write and unique. `name` / `alias` must match
`^[A-Za-z0-9][A-Za-z0-9_.]{0,63}$` (`-` is the separator and is not allowed) and cannot be a
reserved route word (`enabled` / `sse` / `toolsets`). Names are resolved back by longest known
prefix, not by splitting at the first `-`. Catalog fetches follow upstream `tools/list`
pagination and cache for 60 seconds by default (shorter with an upstream TTL hint); one failing server does not break the other servers on the
aggregate endpoint, and `-32603` is returned only when all of them fail.

## Auditing and retention

Every `tools/call` writes one `mcp_tool_calls` row: a 32-character hex `request_id` (also the
`X-AIGate-Request-Id` response header), `session_id`, key/user/group ids, server, raw upstream
tool name and namespaced tool name, request/response byte counts, `is_error`, `error_kind`,
`latency_ms`; the `cost_nanos` column was renamed from micros to nanos in 0.4.0 (reserved for
billing, no readers/writers yet). **No call bodies and no credential plaintext** are stored. `error_kind` is a
closed enum: `""`, `upstream_timeout`, `upstream_unreachable`, `upstream_error`,
`invalid_arguments`, `tool_not_found`, `forbidden`. Writes go through a bounded async queue that
drops and counts rows when full, never blocking requests; the gateway prunes once at startup and
then hourly according to `-mcp-call-retention-days`. The request-log plugin (`-request-log`)
does **not** cover MCP paths in M1 — see [request-log.md](request-log.md).

## Client setup examples

`<SK_TOKEN>`, `<ADMIN_TOKEN>` and `<AIGATE_PUBLIC_HOST>` below are placeholders; never commit
real tokens or internal endpoints. `http://127.0.0.1:8080` is just the local default listen
address.

### Claude Code

```bash
claude mcp add --transport http aigate http://127.0.0.1:8080/mcp \
  --header "x-api-key: <SK_TOKEN>"
```

Or configure `~/.claude.json`:

```json
{
  "mcpServers": {
    "aigate": {
      "type": "http",
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {"x-api-key": "<SK_TOKEN>"}
    }
  }
}
```

For a single server use `http://127.0.0.1:8080/mcp/<name>`; clients limited to legacy SSE use
`http://127.0.0.1:8080/mcp/sse`.

### Cursor

Project-level `.cursor/mcp.json`:

```json
{
  "mcpServers": {
    "aigate": {
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {"x-api-key": "<SK_TOKEN>"}
    }
  }
}
```

Clients without `x-api-key` support can use `Authorization: Bearer <SK_TOKEN>`; the two are
equivalent, with `x-api-key` taking precedence. `?servers=<name1>,<name2>` narrows the visible
tool set on the URL.

### OpenAI SDK (remote MCP tool)

```python
from openai import OpenAI

client = OpenAI()
resp = client.responses.create(
    model="<MODEL_ID>",
    input="Use the registered tools to answer the question.",
    tools=[{
        "type": "mcp",
        "server_label": "aigate",
        "server_url": "https://<AIGATE_PUBLIC_HOST>/mcp",
        "headers": {"x-api-key": "<SK_TOKEN>"},
        "require_approval": "never",
    }],
)
print(resp.output_text)
```

Note that `server_url` is called by OpenAI's servers, so it must be reachable from there (a
local loopback address will not work, and HTTPS is normally required); the key reaches AIGate
through `headers` and AIGate still performs its own authorisation. M1 has no embedded bridge
(the `aigate_proxy` tool loop in `/v1/responses` belongs to M4) — this is a standard remote MCP
tool.

### Admin API examples

```bash
# Register an upstream server (create the credential in the vault first).
curl -X POST http://127.0.0.1:8080/admin/mcp/servers \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"name":"github","alias":"gh","transport":"http",
       "url":"https://<UPSTREAM_HOST>/mcp","auth_mode":"credential",
       "credential_id":1,"timeout_seconds":60}'

# Grant key 7 access to that server and the echo tool (full replacement).
curl -X PUT http://127.0.0.1:8080/admin/keys/7 \
  -H "Authorization: Bearer <ADMIN_TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"mcp_servers":[{"server_id":1,"allowed_tools":["echo"]}]}'
```

`POST /admin/mcp/servers/test` and `POST /admin/mcp/servers/{id}/test` always return 200 with
`ok` (`{ok, latency_ms, server_name, server_version, tool_count, tools_preview, error_kind,
message}`); failures never echo the raw upstream error chain.

## Known limits (later milestones)

- M1 only has `auth_mode=none` / `credential`; upstream OAuth (including RFC 9728 downstream
  discovery) and `passthrough` belong to M3, and `/.well-known/oauth-protected-resource` is not
  registered yet.
- Toolsets, `/mcp-rest/*`, virtual tools, per-call pricing and request-log plugin coverage of
  MCP paths belong to M2; the embedded tool loop and guardrails in `/v1/responses` /
  `/v1/chat/completions` belong to M4.
- Upstream SSE reconnect/resume is disabled in M1; `protocol_version` is negotiated by the SDK
  and is not configurable by administrators.
- M1 creates a fresh upstream client/session for every `tools/call` and every catalog-cache miss —
  no connection reuse or idle reclamation (the §8.3 upstream session pool is M2 work). The cost is
  one extra `initialize` and credential read per call; M2 adds the session pool.
- Under stateful Streamable HTTP / SSE, a client's raw TCP disconnect is not observable inside the
  SDK handler (§8.9 step 7 M1 waiver): it can leave a spurious `upstream_timeout` audit row after
  the per-RPC timeout. M2 evaluates this together with reconnect/resume semantics.
