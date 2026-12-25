English | [简体中文](./README.md)

# openscry

Grok-backed web search, fetch and site mapping, built as a **CLI core + thin MCP adapter** in Go (single binary, zero external dependencies).

openscry is the Go rewrite of the Python `GrokSearch` MCP server. It consumes `grok2api` (an OpenAI-compatible reverse proxy) and exposes its capabilities both as reproducible CLI subcommands and as MCP tools for clients like Windsurf/Cascade.

## Capabilities

| CLI                 | MCP Tool             | Description                                                                     |
| ------------------- | -------------------- | ------------------------------------------------------------------------------- |
| `openscry search` | `web_search`       | Deep web search via grok2api, with a time range and checked X posts             |
| `openscry x`      | `x_search`         | Several X searches at once, returning the posts with checked author, time and likes (needs `x_search` enabled) |
| `openscry fetch`  | `web_fetch`        | Page content; an X account's latest posts or one post, with photo and video URLs |
| `openscry map`    | `web_map`          | Site structure discovery (Tavily /map or HTTP BFS crawl)                        |
| `openscry plan`   | `research_plan`    | Offline research plan generation (model-driven structured JSON)                 |
| —                  | `web_search_batch` | Concurrent batch search (multi-query, per-item failure isolation, capped at 32) |
| —                  | `get_config_info`  | Runtime config + upstream connectivity self-check (never leaks secrets)         |

The MCP tool surface is gated by `--tools`:

- **core (default, 6):** web_search, web_fetch, web_map, research_plan, web_search_batch, get_config_info; plus x_search when `GROK_SEARCH_TOOLS` includes it
- **all:** core + async task family submit_search_task, get_search_task_result, cancel_search_task, list_search_tasks

Async task storage semantics: tasks live in process memory only, bounded to 256; when the bound is exceeded the oldest finished tasks are evicted first, and if all 256 are still running the oldest running task is cancelled and dropped. Tasks do not survive a server restart; after a restart, querying an old `task_id` reports that the task does not exist.

## Design principles

- **Model is user-supplied, never defaulted.** `GROK_MODEL` is required. An unavailable model fails explicitly (exit 1 / MCP `isError=true`), never silently switches.
- **Search requires a complete answer.** The upstream must send both a normal `finish_reason` (`stop` or `end_turn`) and `[DONE]`. Missing markers, truncation, filtering, stream errors and malformed data frames fail the search without returning partial text. When upgrading from v0.2.2, check the CLI exit code, MCP `isError`, batch item `status=error` or individual task `state=failed`. Other batch items are independent.
- **A generation is never sent twice.** Generations are billed per request. Once the upstream has received a request, a timeout, a dropped connection, any other 5xx or an empty answer is returned as an error and not repeated. A request is retried, up to 3 attempts, only when the upstream certainly did not process it: it never left (such as a refused connection), the upstream declared over HTTP/2 that it had not accepted it (`REFUSED_STREAM` or `GOAWAY`), or the upstream answered 429 or 503 with `Retry-After`, meaning that it refused the request and named a time to retry (for example when grok2api v3 has reached its concurrency limit, has no available account, or is rate limited). openscry then waits as asked. If that wait exceeds 60 seconds or the time left, the error is returned at once.
- **Completion and retrieval are distinct.** `web_search` and the CLI report the requested model, hosted tool usage and elapsed time. `cited` requires a positive tool count and citations in the answer or annotations. A response that only repeats input URLs without citation annotations remains `unverified`. For models listed in `GROK_PREFETCH_MODELS`, `cited` means that the answer cites results openscry retrieved for it. `cited` does not prove that the model read every page or that the pages support every claim. `extra_sources` adds a separate list of reading suggestions.
- **Batch and background results.** `completion_state` describes the stream and `evidence_status` describes retrieval evidence. `server_tool_calls` is `null` when unreported and `0` for a reported zero. `search_mode` is `native` if the request declared hosted tools, `prefetch` if openscry retrieved results first and the model answered from them, and `undeclared` otherwise. `cited_sources_count` and `supplemental_sources_count` count citations and suggestions respectively; suggestions retain their provider in `origin`. `model` names the requested model. `duration_ms` and `elapsed_s` report elapsed time.
- **Failures carry fields a program can check.** When an upstream call fails, the result also contains `code`, `status`, `retryable` (whether sending it again is safe), `sent` (whether the request left; if so it may have been billed), `retry_after_ms` and `request_id`. Fields without a value are omitted. A single call puts them in `structuredContent`; batch items and background tasks put them in `structured_error`. `request_id` is also sent upstream as `X-Request-ID`, so the matching request record can be found.
- **Timeliness.** `recency` (`--recency` in the CLI) limits results by publication time, such as `24h` or `7d`. openscry works out the dates, so the caller does not need to know today's date. `x_search` is exact to the second; X posts in `web_search` are filtered by day by the upstream, which requires `x_search` to be enabled; `extra_sources` results are filtered by Tavily and Firecrawl; pages the model finds by itself have no such filter and rely on the model following the instruction.
- **X posts about a topic.** `x_search` runs 1 to 8 queries at once, each returning at most 10 posts, in about 10 to 15 seconds. Grok only finds the posts; openscry reads their text, author, time and likes from the posts themselves. The upstream fills a short result with posts that do not match, so every post is checked again: those older than `recency` (exact to the second), with fewer likes than `min_likes`, replies to others (unless `include_replies` is set), and those without photos or videos when a query asks for them are dropped. The result says how many posts each query returned and kept.
  - **The words** decide what is found. News seldom contains the name of its field, so search separately for what happens in it, its terms, the accounts that report on it, and its products and companies. Queries use X search syntax; parentheses are added to ones such as `A OR B C`, and unbalanced quotes or parentheses are rejected before anything is sent.
  - **The minimum number of likes** should fit the audience of the field. The upstream's top ranking is not an order by likes, so in fields such as film, sports or crypto a low value misses the most popular posts. `min_faves:N` inside a query applies to that query only.
  - **The cost** is set by the upstream, about $0.005 for every returned post, including the dropped ones; the reported amount is stated. These requests tell the model not to reason, to avoid needless searches; a model that rejects this with a 400 is asked again without it, and a rejected request has not started a generation.
- **X posts.** `web_fetch` on `https://x.com/<handle>` returns the account's latest posts (usually 12), `https://x.com/<handle>/media` only those with photos or videos, `/with_replies` also its replies to others, and a post address returns the post and the rest of its author's thread. Each post comes with its time, outbound links, and the direct addresses of its photos and videos. `web_search` checks every X post its answer mentions and lists them with time, engagement and resources; a post that does not exist, is by another author than the link says (including renamed accounts) or is out of range is marked `PROBLEM`. When an answer mentions X posts, this adds about 3 to 8 seconds. The data comes from the public FxTwitter and vxTwitter APIs, without a login or key; openscry sends them only the handle or post ID, and protected accounts cannot be read. An account's post list is refreshed every 30 minutes and the result states when; if the services cannot provide a recent list, or a `/media` list has no photos or videos, the newest 10 posts are looked up with Grok's X search. That step is billed, about $0.05 when measured, and stated in a warning. It requires `x_search`; without it the older list is returned with a warning. Post times are derived from the post ID and do not depend on these services.
- **Fetching.** Firecrawl, Tavily, Grok and basic HTTP are tried in that order. Firecrawl reads the live page; Tavily is faster but may return a copy several days old or miss code and headings, so its results carry a warning. `.pdf` addresses go to Tavily first because Firecrawl bills PDFs per page. Once Firecrawl confirms that a page does not exist, the billed model is not asked. MCP returns the first 30,000 characters by default; read on with `offset`, or raise `max_chars` up to 200,000. The CLI returns the whole page. Lines of JSON site configuration that documentation sites leave in the page body are removed, and a warning states how many characters.
- **Fetch warnings and planning.** `web_fetch` shows warnings before the body; the CLI writes them to stderr. Grok output is model-generated and must be checked against the page before quoting. Warnings name any earlier failed tiers. `GROK_FETCH_FALLBACK=strict` disables basic HTTP, not Grok. Basic HTTP text is low-fidelity; partial responses and results exceeding the 4 MiB input or 12,000-character body limit are marked as previews. `fetched=` shows the final address after a GitHub blob/raw rewrite to raw.githubusercontent.com or an HTTP redirect. `research_plan` rejects incomplete JSON.
- **Search tools are declared on the request.** Every search declares hosted search tools in the request `tools` array (default `web_search`, optionally `x_search`) instead of relying on upstream "implicit search"; grok2api v3's Console route only runs tools the client declares. `GROK_SEARCH_TOOLS=none` disables it.
- **One code path.** CLI and MCP adapter share the same core packages.
- **Stops sending while the upstream is failing.** After 5 consecutive timeouts, connection failures, rate limits, 5xx responses or broken streams, searches pause for 30 seconds before probing for recovery. User cancellations, wrong model names and local queueing timeouts do not count. Each operation has its own timeout: search takes `GROK_REQUEST_TIMEOUT` (default 120s), fetch 30s, map 90s.

## Build

```sh
go build -o openscry ./cmd/openscry
```

## Configure

```sh
# Required
export GROK_API_URL=https://your-grok2api-host/v1
export GROK_API_KEY=your-api-key
export GROK_MODEL=grok-4.20-fast      # user-supplied, never defaulted

# Optional
export GROK_REQUEST_TIMEOUT=120s      # default budget for search-class operations (web_search / web_search_batch / async search / research_plan); fetch 30s and map 90s are fixed profiles; an explicit timeout argument wins
export GROK_SEARCH_PROVIDER=auto      # auto|chat|responses
export GROK_SEARCH_TOOLS=web_search   # hosted tools declared on search requests, comma-separated; add x_search; none disables
export GROK_PREFETCH_MODELS=          # models without web access on your gateway, comma-separated, e.g. build/*,grok-4.7*; retrieve first, then answer; needs a Tavily or Firecrawl key
export GROK_FETCH_FALLBACK=full       # full|strict
export GROK_CONCURRENCY=8             # MCP worker pool size (stdio request processing)
export GROK_QUEUE_SIZE=64             # MCP queue capacity; batch calls and other calls have one queue each
export GROK_QUEUE_WAIT_TIMEOUT=10s    # max wait for a queue slot when the queue is full; 0 rejects at once; max 10m; stdio only
export GROK_UPSTREAM_CONCURRENCY=32   # global cap on simultaneous grok2api calls (both transports); 0 disables
export GROK_MCP_TOOLS=core            # core|all, advertised MCP tool surface
export GROK_HTTP_ADDR=                # when set, mcp serves over HTTP (e.g. 127.0.0.1:8080)
export GROK_HTTP_API_KEY=             # required auth key for the HTTP transport
export TAVILY_API_KEY=                # enables Tavily tiers in fetch/map
export FIRECRAWL_API_KEY=             # enables Firecrawl tier in fetch; without it, fetched pages may be older copies
export FXTWITTER_API_URL=             # public X post data; defaults to the public service, accepts a self-hosted address, none turns it off
export VXTWITTER_API_URL=             # same; the two complement each other
export GROK_DEBUG=false               # true enables Debug-level stderr logging in openscry mcp
```

See `.env.example` for the complete reference.

Slots for batch and single calls: when `GROK_CONCURRENCY` and `GROK_UPSTREAM_CONCURRENCY` are greater than 1, each keeps one slot that batch searches and background tasks cannot use, so a single search asked while a batch is running does not wait for the batch to finish.

About `GROK_QUEUE_WAIT_TIMEOUT`: it only applies to the stdio transport. Batch searches (`web_search_batch`) and calls that wait for background tasks (`get_search_task_result`) share one queue and all other calls use another; each holds `GROK_QUEUE_SIZE` calls. When a queue is full, a `tools/call` waits up to this long for a slot and, if none frees up, is rejected with an `isError=true` tool result that states the in-flight count, the queue capacity, how long the call waited, and the advice to retry later or reduce concurrency. `ping`, `tools/list` and the other protocol requests are not queued and stay responsive under any load. Default `10s`; `0` rejects as soon as the queue is full; values above `10m` are clamped to `10m`; negative or unparsable values fail at startup. The server accepts at most `GROK_CONCURRENCY + 2 × GROK_QUEUE_SIZE` calls at a time and rejects any beyond that immediately.

HTTP transport limits: request bodies are limited to 4 MiB (`413` beyond that); reading a request may take up to 15 seconds; a call may run for up to 10 minutes and then returns an error result; when `GROK_CONCURRENCY + GROK_QUEUE_SIZE` requests are in progress, further ones get `503` with `Retry-After`. `/ready` needs no key, and requests within 2 seconds share one upstream probe.

About `GROK_PREFETCH_MODELS`: which models lack web access depends on how your gateway is deployed, so the default is empty. If searches with a model always report `tools: 0 server-side calls`, it has no web access and can be listed here. A trailing `*` matches any suffix; case is ignored. openscry first searches with Tavily and Firecrawl (6 results by default, or `extra_sources` if larger) and has the model answer from those results. If the search returns nothing, the call fails without sending a generation. Links in the answer that are not among the results are left out of the source list, their inline number becomes `[[?]]`, and a warning states how many. `web_fetch` does not ask these models to read pages. Startup fails if this is set without `TAVILY_API_KEY` or `FIRECRAWL_API_KEY`.

About `GROK_SEARCH_TOOLS`: the default `web_search` works on both the Console and Grok Web routes of grok2api v3; `web_search,x_search` additionally searches X (Twitter) content, but the Grok Web route rejects `x_search` (upstream 400, surfaced as-is by openscry), so only add it when `GROK_MODEL` points at a Console model (e.g. `grok-4.3`); `none` restores the legacy request shape (`model/messages/stream` only). MCP offers the `x_search` tool only when the list contains it. The list applies to `web_search` / `web_search_batch` / async search tasks; the Grok tier of `web_fetch` declares `web_search` only when the list contains it (xAI's web_search tool group includes browse_page / open_page, which is what lets the model actually open the target URL), and `research_plan` stays tool-free by design.

## Usage

```sh
./openscry search "How does Go's GC work?"
./openscry search --model grok-4.3-console --platform GitHub "best Go MCP SDK"
./openscry x --recency 24h --min-likes 100 '(robot OR humanoid) (launch OR demo OR recall)' '"Boston Dynamics" OR Unitree OR "Figure AI"'
./openscry x --latest 'from:NASA filter:videos'    # with filter:media or filter:videos, the direct photo and video URLs are listed
./openscry fetch https://go.dev/doc/effective_go
./openscry fetch https://x.com/golang          # the account's latest posts
./openscry map --depth 2 --limit 20 https://pkg.go.dev/std
./openscry plan "Compare Go and Rust memory management"

# MCP adapter (stdio JSON-RPC by default; core tool surface)
./openscry mcp
./openscry mcp --tools all              # expose all tools (incl. async task family)
./openscry mcp --http 127.0.0.1:8080    # serve over HTTP JSON-RPC (requires GROK_HTTP_API_KEY)

./openscry version   # prints the version from build info: release tag (v0.5.0), local pseudo-version or devel
```

## IDE MCP configuration

Add openscry under `mcpServers` in your `mcp_config.json`. **Online mode is recommended** — no local build needed, `go run` pulls the source from GitHub and compiles it automatically. Pin a release tag (such as `@v0.5.0`) rather than `@main`; to upgrade, change the tag and restart the session (see [CHANGELOG.md](CHANGELOG.md)):

```json
{
  "mcpServers": {
    "openscry-mcp": {
      "command": "go",
      "args": ["run", "github.com/AoManoh/openscry/cmd/openscry@v0.5.0", "mcp", "--tools", "all"],
      "env": {
        "GROK_API_URL": "https://your-host/v1",
        "GROK_API_KEY": "your-key",
        "GROK_MODEL": "grok-4.20-fast"
      }
    }
  }
}
```

The first launch fetches and compiles (slightly slow); subsequent launches start in seconds from cache.

**The client's tool timeout must be longer than `GROK_REQUEST_TIMEOUT` (120 seconds by default).** Questions that need several searches can take more than 60 seconds, and a generation already sent is billed even if the client gives up. Codex waits only 60 seconds by default; add `tool_timeout_sec = 150` under `[mcp_servers.openscry-mcp]` in `config.toml`.

**For users in mainland China with poor connectivity**, add these two entries to `env` to pull through domestic mirrors (omit them if your network is fine or you are outside China):

```json
"GOPROXY": "https://goproxy.cn,direct",
"GOSUMDB": "sum.golang.google.cn"
```

If the first launch fails on checksum verification, set `GOSUMDB` to `off`.

You can also **build locally** and point to the binary (good for offline or pinned versions):

```json
{
  "mcpServers": {
    "openscry-mcp": {
      "command": "/path/to/openscry",
      "args": ["mcp", "--tools", "all"],
      "env": {
        "GROK_API_URL": "https://your-host/v1",
        "GROK_API_KEY": "your-key",
        "GROK_MODEL": "grok-4.20-fast"
      }
    }
  }
}
```

## Layout

```
cmd/openscry/          entry point + subcommand dispatch (flag-based, no frameworks)
internal/config/       env-based configuration (fail-loud on missing GROK_MODEL)
internal/grok/         grok2api OpenAI-compatible streaming client + typed errors
internal/search/       search core, batch and X post search (resilience layer: breaker + retry + timeout)
internal/sources/      source extraction + normalization (multi-strategy, dedup merge)
internal/refsource/    extra_sources reference enrichment (Tavily/Firecrawl /search)
internal/fetch/        web_fetch multi-tier fallback chain (Firecrawl/Tavily/Grok/HTTP)
internal/xposts/       public X post reader (FxTwitter/vxTwitter)
internal/mapper/       web_map site structure discovery (Tavily /map + HTTP BFS crawl)
internal/planner/      research_plan generator (model-driven structured JSON output)
internal/prompt/       system prompts
internal/resilience/   circuit breaker, retry budget, timeout profiles
internal/tasks/        async task store (goroutine + cancel + long-poll + LRU)
internal/mcpserver/    MCP adapter (stdio/HTTP JSON-RPC, concurrent engine, tool gating)
```
