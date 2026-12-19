# mcp-compat

Small, dependency-free Go reverse proxy for one MCP client compatibility issue: some clients only expose the first text block of a tool result and omit embedded text resources. A successful `tools/call` reply may contain the entire file inside `content[].resource.text`, yet the model only sees a confirmation message.

The shim rewrites **only** responses to matched, authenticated-looking `tools/call` requests. It puts the embedded text resource data into the first ordinary text block and mirrors that change into `structuredContent.content`, when present. Non-text resources, images, and unrelated fields remain unchanged. It does **not** fetch resources, validate OAuth tokens, log content, or modify MCPHub source code.

## Deploy

Prerequisite: Go 1.23 or later (for building), and a working MCPHub reachable by HTTP locally. Zoraxy should remain your public HTTPS entrypoint.

```bash
# On MCPHub's Linux container:
git clone https://github.com/gabrielzv1233/mcp-compat.git
cd mcp-compat
go test -race ./...
go build -trimpath -o mcp-compat .
sudo install -m 0755 mcp-compat /usr/local/bin/mcp-compat
sudo install -d -m 0755 /etc/mcp-compat
sudo install -m 0644 config.example.json /etc/mcp-compat/config.json
sudoedit /etc/mcp-compat/config.json
sudo install -m 0644 mcp-compat.service /etc/systemd/system/mcp-compat.service
sudo systemctl daemon-reload
sudo systemctl enable --now mcp-compat
sudo journalctl -u mcp-compat -n 30 --no-pager
```

**Edit the config before starting:** Change `upstream` to MCPHub's actual *local* listening port, and change `paths` to the exact `/mcp/...` URL that Gemini is connected to. The example `3000` port is illustrative. Do not put this shim on the same port as MCPHub. `listen: 0.0.0.0:3100` permits Zoraxy on another host to reach it, so firewall TCP/3100 to Zoraxy's IP; never expose it directly on the internet.

Point **only Zoraxy's `mcp.swaws.dev` upstream** at `http://10.10.10.13:3100` once the service passes local tests. Keep the original route settings, public domain and TLS certificate unchanged. Your existing MCP URL remains the same. If MCPHub relies on `TRUST_PROXY`, configure it for the newly added trusted hop as appropriate. Do not enable client-IP or authorization decisions based on untrusted forwarding headers.

**Rollback:** point Zoraxy back at the original MCPHub port. Stop the shim with `systemctl disable --now mcp-compat` when no longer needed. No MCPHub data, OAuth settings, or repository code changes are involved.

## Configuration

`config.example.json` contains the full schema. Match categories are exact and combined with AND:

- `hosts`: exact case-insensitive request Host (as seen by the shim, without port in this deployment).
- `user_agents`: exact case-sensitive User-Agent, e.g. `Google` from captured Gemini calls. This is a routing hint, **not** a security identity.
- `paths`: exact request paths, e.g. `/mcp/MCPGroup`.
- `require_authorization`: require a non-empty `Bearer ` prefix to select the compatibility transformation. MCPHub still authenticates the token.
- `max_request_bytes` (default 1 MiB): maximum JSON-RPC request size eligible for inspection. Larger calls are forwarded unchanged.
- `max_response_bytes` (default 8 MiB): maximum JSON response / individual SSE event size eligible for transformation. Larger responses/events pass through unchanged.

If any category doesn't match, the original request is proxied without application-level inspection or response changes. GET/HEAD, OAuth, `.well-known`, dashboards, WebSocket upgrades, non-JSON calls, notifications, and calls to other MCP endpoints are not transformed. Ordinary reverse proxy behavior still adjusts hop-by-hop headers and HTTP framing. The proxy does **not** claim byte-for-byte equivalence at the TCP/TLS level.

The shim refuses unknown config fields to catch typos. No dependencies, admin interface, generic rewrite engine, credential storage, or per-request logging.

## Why both JSON and SSE?

Streamable HTTP MCP supports both `application/json` and `text/event-stream` replies. For matched tool calls, the shim examines only JSON-RPC `result.content` containing embedded **text** resources. SSE events are parsed one at a time, with notifications, event IDs and heartbeats passed through. The shim streams completed SSE frames immediately without waiting for the connection to close. Unsupported payloads are relayed as-is.

The compatibility rule consolidates text resources and other existing text into a **single leading text block**, with resource URI and MIME labels, because the Gemini telemetry showed that Google's `verbalizedOutput` contained only the first text confirmation even though the complete embedded resource was present in the raw reply. It updates `structuredContent.content` independently when that field mirrors the content. Structured data outside that field is retained.

## Verify

`go test -race ./...`, `go vet ./...`, `go build ./...` exercise the parser, JSON/SSE transformations, passthrough gating, streaming and oversized payloads using local test servers.

For an actual end-to-end check, record Gemini Developer Mode's tool response and `verbalizedOutput` before and after switching Zoraxy. The raw response should still include all file text, but the first text block and Google-visible output should now contain the file, not just the download confirmation. This last Google-side behavior **must be verified live**. The tests don't assume Gemini's external implementation.

No server requests or contents are logged by this shim; the systemd journal contains startup/config and upstream-transport failures only.
