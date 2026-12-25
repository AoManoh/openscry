[English](./README.en.md) | 简体中文

# openscry

基于 Grok 的网页搜索 / 抓取 / 站点测绘，以 **CLI 核心 + 薄 MCP 适配层** 的形态用 Go 实现（单文件二进制，零外部依赖）。

openscry 是 Python 版 `GrokSearch` MCP 服务的 Go 重写。它消费 `grok2api`（OpenAI 兼容反代），把能力同时暴露为可复现的 CLI 子命令和供 Windsurf/Cascade 等客户端使用的 MCP 工具。

## 能力

| CLI                 | MCP 工具             | 说明                                                          |
| ------------------- | -------------------- | ------------------------------------------------------------- |
| `openscry search` | `web_search`       | 经 grok2api 的深度网页搜索，可限定时间范围，并核对回答中的 X 帖子 |
| `openscry x`      | `x_search`         | 用多条检索式并行查 X 帖子，返回核对过作者、时间、点赞数的原帖（需启用 `x_search`） |
| `openscry fetch`  | `web_fetch`        | 网页正文，以及 X 账号的最新帖子和单条帖子（含图片、视频地址）  |
| `openscry map`    | `web_map`          | 站点结构发现（Tavily /map 或 HTTP BFS 爬取）                  |
| `openscry plan`   | `research_plan`    | 离线研究计划生成（模型驱动的结构化 JSON）                     |
| —                  | `web_search_batch` | 并发批量搜索（多 query，故障逐项隔离，上限 32）               |
| —                  | `get_config_info`  | 运行时配置与上游连通性自检（绝不泄露密钥）                    |

MCP 工具面通过 `--tools` 分级：

- **core（默认，6 个）**：web_search / web_fetch / web_map / research_plan / web_search_batch / get_config_info；`GROK_SEARCH_TOOLS` 含 `x_search` 时另有 x_search
- **all**：core + 异步任务族 submit_search_task / get_search_task_result / cancel_search_task / list_search_tasks

异步任务存储语义：任务只存放在进程内存中，容量 256；超容时先驱逐最旧的终态任务，若 256 个都未结束则取消并删除最旧的运行中任务；任务不跨服务重启保留，重启后对旧 `task_id` 的查询返回任务不存在。

## 设计原则

- **模型由用户指定，绝不默认。** `GROK_MODEL` 必填；不可用的模型显式失败（exit 1 / MCP `isError=true`），绝不静默切换到其他模型。
- **搜索只返回完整答案。** 上游必须同时发送正常的 `finish_reason`（`stop` 或 `end_turn`）和 `[DONE]`。缺少任一标记、截断、过滤、流内报错或数据帧损坏时，搜索失败，不返回部分正文。与 v0.2.2 不同，调用方应检查 CLI 退出码、MCP `isError`、批量子项 `status=error` 或后台单项任务 `state=failed`。同一批次的其他搜索不受影响。
- **生成请求不重复发送。** 生成按次计费。上游收到请求后，如果超时、断线、返回其他 5xx 或空答案，openscry 不再发第二次，直接返回错误。只有确定上游没有处理请求时才重试，最多发送 3 次：一是请求没有发出，例如连接被拒；二是上游在 HTTP/2 连接上声明没有受理（`REFUSED_STREAM` 或 `GOAWAY`）；三是上游返回 429 或 503 并带 `Retry-After`，表示它拒绝了这次请求并给出重试时间（例如 grok2api v3 并发已满、没有可用账号或被限流时），openscry 按要求等待后重试。等待时间超过 60 秒或超过剩余时间时直接返回错误。
- **区分完整回答与检索证据。** `web_search` 和 CLI 报告请求模型、工具次数和耗时。`cited` 表示上游报告了正数次工具调用，且回答或注解中有引用；若仅复述输入网址且没有上游引用注解，仍标为 `unverified`。对 `GROK_PREFETCH_MODELS` 中的模型，`cited` 表示回答引用了 openscry 交给它的检索结果。`cited` 不证明模型读过每个页面，也不证明网页支持每个结论。`extra_sources` 只提供单独列出的补充阅读材料。
- **批量与后台结果。** `completion_state` 表示流是否完整，`evidence_status` 表示检索证据。`server_tool_calls` 未报告时为 `null`，明确未调用时为 `0`。`search_mode` 为 `native` 表示请求声明了托管工具，`undeclared` 表示没有声明，`prefetch` 表示 openscry 先检索、再让模型根据结果作答。`cited_sources_count` 和 `supplemental_sources_count` 分别统计引用与补充来源，后者保留 `origin` 提供方。`model` 是请求模型，`duration_ms` 和 `elapsed_s` 表示本次耗时。
- **失败原因可供程序判断。** 上游调用失败时，除文字外还给出 `code`、`status`、`retryable`（再发一次是否安全）、`sent`（请求是否已经发出，已发出的可能已计费）、`retry_after_ms` 和 `request_id`，没有取得的信息不输出。单次调用在 `structuredContent`，批量子项和后台任务在 `structured_error`。`request_id` 同时以 `X-Request-ID` 发给上游，可用来查找对应的请求记录。
- **时效性。** `recency`（CLI 为 `--recency`）限定内容的发布时间，如 `24h`、`7d`，由 openscry 按当前时间换算，调用方不需要知道当天日期。`x_search` 精确到秒；`web_search` 中的 X 帖子由上游按日期过滤，需要启用 `x_search`；`extra_sources` 的结果由 Tavily、Firecrawl 按日期过滤；模型自己检索的网页没有过滤参数，由模型按要求取舍。
- **按主题查 X 帖子。** `x_search` 同时执行 1 到 8 条检索式，每条最多取回 10 条帖子，一次调用约 10 到 15 秒。Grok 只负责找出帖子，正文、作者、发布时间和点赞数由 openscry 读取原帖取得。符合条件的不够时，上游会用其他帖子补满，因此按原帖再核对一遍：早于 `recency`（精确到秒）、点赞少于 `min_likes`、回复别人的帖子（除非设了 `include_replies`），以及查图片视频时没有图片视频的，都会剔除。结果写明每条检索式取回几条、保留几条。
  - **检索词**决定能找到什么。新闻里很少出现领域名，要用不同的词分别查：事件用词、术语、报道该领域的账号、产品和公司名。检索式沿用 X 的搜索语法；`A OR B C` 这类写法会自动补上括号，引号或括号不配对时直接报错，不发出请求。
  - **点赞下限**要按领域的受众定。上游的热门排序不等于按点赞数排序，影视、体育、加密货币这类领域设得太低，会漏掉最热的帖子。检索式里写 `min_faves:N` 只对那一条生效。
  - **费用**由上游按取回的帖子计算，每条约 0.005 美元，被剔除的也算；结果写明上游报告的数额。这类请求要求模型不经思考直接执行，以免多搜；不支持的模型会以 400 拒绝，openscry 去掉这个参数再发一次，被拒绝的请求没有开始生成。
- **X 帖子。** `web_fetch` 打开 `https://x.com/<账号>` 返回该账号最新的帖子（通常 12 条），`https://x.com/<账号>/media` 只返回带图片或视频的，`/with_replies` 还包括回复别人的，帖子地址返回该帖和作者的后续串帖；每条都带发布时间、外部链接、图片和视频文件的直接地址。`web_search` 会核对回答提到的每条 X 帖子，单独列出时间、互动量和资源地址；帖子不存在、作者与链接不符（包括账号已改名）或超出时间范围时标为 `PROBLEM`；有 X 帖子时，搜索会多用约 3 到 8 秒。内容来自 FxTwitter 和 vxTwitter 的公开接口，不需要登录或密钥，openscry 只把账号名或帖子编号发给它们；受保护的账号读不到。账号的帖子列表每 30 分钟更新一次，结果中写明更新时间；接口给不出近期的列表，或 `/media` 的列表里没有图片和视频时，改用 Grok 的 X 检索查找最新 10 条，这一步计费，实测约 0.05 美元，并在警告中说明；它需要启用 `x_search`，没有启用时返回旧列表并给出警告。发布时间由帖子编号换算，不依赖这两个接口。
- **抓取。** 依次使用 Firecrawl、Tavily、Grok 和普通 HTTP。Firecrawl 每次重新读取网页；Tavily 更快，但可能返回几天前的副本，也可能漏掉代码和标题，由它返回时会给出警告。`.pdf` 地址先用 Tavily，因为 Firecrawl 对 PDF 按页计费。Firecrawl 确认网页不存在时，不再调用计费的模型。MCP 单次默认返回前 30,000 个字符，用 `offset` 续读，`max_chars` 可放宽到 200,000；CLI 返回全文。文档站混在正文里的整行 JSON 配置会去掉，并在警告中写明字符数。
- **抓取警告与规划。** `web_fetch` 在正文前显示警告，CLI 将警告写入标准错误。Grok 生成的内容未经原文核实，引用前请查阅页面。前面的抓取方式失败时会列出名称；`GROK_FETCH_FALLBACK=strict` 禁用最后的 HTTP 提取，但仍允许 Grok 生成内容。HTTP 提取按低保真文本处理，收到部分响应或超出 4 MiB 输入、12,000 字符正文限制时会标注预览。GitHub blob/raw 链接会改写为 raw.githubusercontent.com；地址改写或 HTTP 重定向后，`fetched=` 标出实际地址。`research_plan` 不解析残缺的 JSON。
- **搜索工具由请求显式声明。** 每次搜索都在请求的 `tools` 数组声明托管搜索工具（默认 `web_search`，可加 `x_search`），不依赖上游"自动搜索"；grok2api v3 的 Console 路由只执行客户端声明的工具。`GROK_SEARCH_TOOLS=none` 可关闭。
- **单一代码路径。** CLI 与 MCP 适配层共用同一套核心包（`internal/search` / `fetch` / `mapper` / `planner`）。
- **上游故障时停止发送。** 连续 5 次超时、连接失败、限流、5xx 或响应中途断开后，搜索暂停 30 秒再试探恢复；用户取消、模型名错误和本地排队超时不计入。各操作有自己的超时：search 取 `GROK_REQUEST_TIMEOUT`（默认 120s），fetch 30s，map 90s。

## 构建

```sh
go build -o openscry ./cmd/openscry
```

## 配置

```sh
# 必填
export GROK_API_URL=https://你的-grok2api-host/v1
export GROK_API_KEY=你的-api-key
export GROK_MODEL=grok-4.20-fast      # 用户指定，绝不默认

# 可选
export GROK_REQUEST_TIMEOUT=120s      # 搜索类操作（web_search / web_search_batch / 异步搜索 / research_plan）的默认预算；fetch 30s、map 90s 为固定档位；显式 timeout 参数优先
export GROK_SEARCH_PROVIDER=auto      # auto|chat|responses
export GROK_SEARCH_TOOLS=web_search   # 搜索请求声明的托管工具，逗号分隔；可加 x_search；none 关闭
export GROK_PREFETCH_MODELS=          # 在你的网关上不能联网的模型，逗号分隔，如 build/*,grok-4.7*；先检索再作答，需要 Tavily 或 Firecrawl 密钥
export GROK_FETCH_FALLBACK=full       # full|strict
export GROK_CONCURRENCY=8             # MCP worker 池大小（stdio 请求处理）
export GROK_QUEUE_SIZE=64             # MCP 队列容量；批量调用和其他调用各有一个队列
export GROK_QUEUE_WAIT_TIMEOUT=10s    # 队列满时 tools/call 等待空位的上限；0 立即拒绝；上限 10m；仅 stdio
export GROK_UPSTREAM_CONCURRENCY=32   # 全局并发上游 grok2api 调用上限（两种传输都生效）；0 禁用
export GROK_MCP_TOOLS=core            # core|all，MCP 暴露的工具面
export GROK_HTTP_ADDR=                # 设置后 mcp 走 HTTP（如 127.0.0.1:8080）
export GROK_HTTP_API_KEY=             # HTTP 传输强制鉴权密钥
export TAVILY_API_KEY=                # 启用 fetch/map 的 Tavily 级
export FIRECRAWL_API_KEY=             # 启用 fetch 的 Firecrawl 级；没有时抓取可能得到旧内容
export FXTWITTER_API_URL=             # 读取公开 X 帖子的接口，默认公共服务；可换成自建地址，none 停用
export VXTWITTER_API_URL=             # 同上，两者互为补充
export GROK_DEBUG=false               # true 时 openscry mcp 输出 Debug 级 stderr 日志
```

完整参考见 `.env.example`。

批量与单次查询的名额：`GROK_CONCURRENCY` 和 `GROK_UPSTREAM_CONCURRENCY` 大于 1 时，各留一个名额不给批量检索和后台任务，批量运行期间提出的单次查询不用等批量结束。

`GROK_QUEUE_WAIT_TIMEOUT` 说明：只作用于 stdio 传输。批量检索（`web_search_batch`）和等待后台任务的调用（`get_search_task_result`）排一个队列，其余调用排另一个，容量各为 `GROK_QUEUE_SIZE`。队列满时，`tools/call` 最多等待该时长争取空位；等不到就以 `isError=true` 的工具结果返回过载错误，写明在飞请求数、队列容量、实际等待时长以及稍后重试或降低并发的建议。`ping`、`tools/list` 等协议请求不排队，在任何负载下都能即时响应。默认 `10s`；`0` 表示队列满即拒绝；超过 `10m` 裁剪为 `10m`；负值或无法解析的值启动即报错。服务同时受理的调用最多为 `GROK_CONCURRENCY + 2 × GROK_QUEUE_SIZE` 个，再多的立即拒绝。

HTTP 传输的限制：请求正文上限 4 MiB，超过返回 `413`；读完一个请求最多 15 秒；单次调用最长 10 分钟，到时返回错误结果；同时处理的请求达到 `GROK_CONCURRENCY + GROK_QUEUE_SIZE` 个时返回 `503` 与 `Retry-After`。`/ready` 不需要密钥，2 秒内的访问共用一次上游探测。

`GROK_PREFETCH_MODELS` 说明：哪些模型不能联网由网关的部署方式决定，默认为空。若用某个模型搜索时总是显示 `tools: 0 server-side calls`，说明它没有联网，可以列在这里。末尾的 `*` 匹配任意后缀，不区分大小写。openscry 先用 Tavily、Firecrawl 检索（默认 6 条，`extra_sources` 更大时按它的值），再让模型根据结果作答；检索不到结果时直接报错，不发出生成请求。回答中不属于检索结果的链接不进入来源列表，正文里的编号改为 `[[?]]`，并在警告中说明条数。`web_fetch` 不让这些模型代读网页。设置了该项却没有 `TAVILY_API_KEY` 或 `FIRECRAWL_API_KEY` 时，启动报错。

`GROK_SEARCH_TOOLS` 说明：默认 `web_search`，对 grok2api v3 的 Console 与 Grok Web 路由都可用；`web_search,x_search` 额外检索 X（Twitter）内容，但 Grok Web 路由不支持 `x_search`（上游返回 400，openscry 原样透出），只在 `GROK_MODEL` 指向 Console 模型（如 `grok-4.3`）时追加；`none` 恢复只发 `model/messages/stream` 的旧请求形态。清单含 `x_search` 时，MCP 才提供 `x_search` 工具。清单作用于 `web_search` / `web_search_batch` / 异步搜索任务；`web_fetch` 的 Grok 层只在清单含 `web_search` 时声明 `web_search`（xAI 的 web_search 工具组含 browse_page / open_page，模型借此才能真正打开目标 URL），`research_plan` 按离线设计不带工具。

## 使用

```sh
./openscry search "Go 的 GC 如何工作？"
./openscry search --model grok-4.3-console --platform GitHub "最好的 Go MCP SDK"
./openscry x --recency 24h --min-likes 100 '(robot OR humanoid) (launch OR demo OR recall)' '"Boston Dynamics" OR Unitree OR "Figure AI"'
./openscry x --latest 'from:NASA filter:videos'    # 检索式里写了 filter:media 或 filter:videos 时，列出图片、视频的直接地址
./openscry fetch https://go.dev/doc/effective_go
./openscry fetch https://x.com/golang          # 账号的最新帖子
./openscry map --depth 2 --limit 20 https://pkg.go.dev/std
./openscry plan "对比 Go 与 Rust 的内存管理"

# MCP 适配层（默认 stdio JSON-RPC；core 工具面）
./openscry mcp
./openscry mcp --tools all              # 暴露全部工具（含异步任务族）
./openscry mcp --http 127.0.0.1:8080    # 走 HTTP JSON-RPC（需 GROK_HTTP_API_KEY）

./openscry version   # 输出 build 信息中的版本：发布 tag（v0.5.0）、本地构建伪版本或 devel
```

## 在 IDE中配置 MCP

在 `mcp_config.json` 的 `mcpServers` 中加入 openscry。**推荐在线方式**——无需本地构建，`go run` 会自动从 GitHub 拉取源码并编译；固定到发布 tag（如 `@v0.5.0`）而不是 `@main`，升级时改 tag 后重启会话即可（版本记录见 [CHANGELOG.md](CHANGELOG.md)）：

```json
{
  "mcpServers": {
    "openscry-mcp": {
      "command": "go",
      "args": ["run", "github.com/AoManoh/openscry/cmd/openscry@v0.5.0", "mcp", "--tools", "all"],
      "env": {
        "GROK_API_URL": "https://你的-host/v1",
        "GROK_API_KEY": "你的-key",
        "GROK_MODEL": "grok-4.20-fast"
      }
    }
  }
}
```

首次启动会拉取并编译（稍慢），之后走缓存秒级启动。

**客户端的工具时限要大于 `GROK_REQUEST_TIMEOUT`（默认 120 秒）。** 需要多次搜索的问题可能超过 60 秒，客户端提前放弃时，已经发出的生成仍会计费。Codex 默认只等 60 秒，需要在 `config.toml` 的 `[mcp_servers.openscry-mcp]` 下加上 `tool_timeout_sec = 150`。

**国内用户网络不好时**，在 `env` 中追加下面两项，走国内镜像加速拉取（海外或网络通畅的用户可省略）：

```json
"GOPROXY": "https://goproxy.cn,direct",
"GOSUMDB": "sum.golang.google.cn"
```

若首次因校验失败，把 `GOSUMDB` 改为 `off` 即可。

也可以**先本地构建**，再用二进制路径（适合离线或锁定版本）：

```json
{
  "mcpServers": {
    "openscry-mcp": {
      "command": "/path/to/openscry",
      "args": ["mcp", "--tools", "all"],
      "env": {
        "GROK_API_URL": "https://你的-host/v1",
        "GROK_API_KEY": "你的-key",
        "GROK_MODEL": "grok-4.20-fast"
      }
    }
  }
}
```

## 目录结构

```
cmd/openscry/          入口 + 子命令分发（基于 flag，无框架）
internal/config/       基于环境变量的配置（缺 GROK_MODEL 时 fail-loud）
internal/grok/         grok2api OpenAI 兼容流式客户端 + 类型化错误
internal/search/       搜索核心、批量、X 帖子检索（弹性层：熔断 + 重试 + 超时）
internal/sources/      信源提取与归一化（多策略，去重合并）
internal/refsource/    extra_sources 参考信源补强（Tavily/Firecrawl /search）
internal/fetch/        web_fetch 多级回退链（Firecrawl/Tavily/Grok/HTTP）
internal/xposts/       公开 X 帖子读取（FxTwitter/vxTwitter）
internal/mapper/       web_map 站点结构发现（Tavily /map + HTTP BFS 爬取）
internal/planner/      research_plan 生成器（模型驱动结构化 JSON）
internal/prompt/       系统提示词
internal/resilience/   熔断器、重试预算、超时档
internal/tasks/        异步任务 store（goroutine + 取消 + 长轮询 + LRU）
internal/mcpserver/    MCP 适配层（stdio/HTTP JSON-RPC，并发引擎，工具面门控）
```
