# ronzz fork notes

This repository is the ronzz.ORG fork of
[`jmrplens/libgen-mcp`](https://github.com/jmrplens/libgen-mcp).

- **Source of truth:** `forgejo.ronzz.org/ronzz-org/libgen-mcp`
- **Mirror (CI):** `github.com/Ron-RONZZ-org/libgen-mcp`
- **Container:** `ghcr.io/ron-ronzz-org/libgen-mcp:sha-<short>` (linux/arm64)
- **Service:** `book-search` on ronzz-linux-server-2 (new compose network
  `openwebui_books-net`, mounts `/opt/openwebui/papers:/downloads`).

## Differences from upstream

- **HTTP saves when fetch is explicitly enabled.** Upstream treats every HTTP
  listener as link-only and ignores `LIBGEN_MCP_SERVER_FETCH=1` for the download
  contract (`cmd/server/main.go`, `tools.WithRemoteDownloads`). Here an explicit
  `LIBGEN_MCP_SERVER_FETCH=1` selects the saving contract even on `--http`, so the
  container writes `/downloads/...` paths the wiki writer accepts as `accessFile`.
  With the variable unset an HTTP deployment remains link-only, as upstream.
- **Slow tool calls survive the HTTP write timeout.** The listener's
  `WriteTimeout` is now cleared when the MCP endpoint handler starts, not only
  when the first response byte commits (`cmd/server/sse.go`). A long stateless
  `search`/`download` that writes nothing until it finishes would otherwise have
  its connection severed by the 60 s deadline.
- **Metrics wrapper unwraps.** `internal/mcpotel`'s `statusRecorder` gained an
  `Unwrap` so `http.NewResponseController` reaches the real connection and the
  endpoint's deadline clearing actually works.
- **Downloaded files are 0644.** The partial/final file mode is 0644 rather
  than 0600 (`internal/libgen/download.go`) so the shared `/downloads` copy is
  readable by the wiki writer and opencode, which run as different uids.
- **`LIBGEN_MCP_MIRRORS`** (comma-separated) adds operator-chosen libgen mirrors
  tried after `LIBGEN_MIRROR` and before the discovered list
  (`internal/config`, `internal/mirrors`). Used by book-search to keep known
  LibGen mirror hosts in the rotation on this host.
- **Download-first read on a hosted saving server.** When the deployment is
  remote and fetches files (`LIBGEN_MCP_SERVER_FETCH=1`, the book-search
  container), `read` does not fetch upstream itself: its schema offers only the
  absolute `path` `download` saved, confined to the download directory, and the
  handler refuses `md5`/`doi` with a message pointing at `download` first. The
  handshake instructions and the read tool description say so. Local stdio servers keep
  the upstream read (md5/doi fetch, full local path roots).
- **`results_per_page` rounds up.** The search schema accepts any positive
  integer; the handler rounds it up to the next catalog page size (25, 50 or
  100) instead of rejecting it.
- **CI:** `.github/workflows` keeps only `image.yml` — arm64 build, binary + HTTP
  boot smokes, and `mcp-deploy book-search` auto-deploy. Upstream's CI/release
  workflows were removed from the fork.

## Updating from upstream

```bash
git remote add upstream https://github.com/jmrplens/libgen-mcp.git  # once
git fetch upstream
git merge upstream/main
```

Keep the HTTP-save change and `LIBGEN_MCP_MIRRORS` on top; resolve conflicts in
`cmd/server/main.go`, `internal/config/config.go`, `internal/mirrors/mirrors.go`
and their tests.
