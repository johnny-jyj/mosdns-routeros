# mosdns-routeros

基于原版 [mosdns](https://github.com/IrineSistiana/mosdns) 新增一个 `routeros` 插件：把 DNS 解析结果中的 IPv4 地址，通过 RouterOS 二进制 API 以 `/32` 静态路由写入 MikroTik 设备（目标是 CRS504 这类支持 L3 硬件卸载的交换机），下一跳为配置的 gateway。路由由交换芯片硬件转发，DNS 分流即路由分流。

原版 mosdns 的功能、配置方式见 [wiki](https://irine-sistiana.gitbook.io/mosdns-wiki/)。本仓库除 `plugin/executable/routeros/`、`plugin/executable/prefer_probe/`（见 [prefer_probe](#prefer_probe和-routeros-配套的-aaaaa-首选) 一节）、它们在 `plugin/enabled_plugins.go` 里各一行的注册、`pkg/upstream/transport/conn_traditional.go` 里一处上游缺陷的修复（应答早于查询开始等待时被丢掉，查询要等 1 秒后的重发）与本 README 外不改动上游代码，可直接合并上游更新。

## 工作方式

- 使用 [go-routeros v3](https://github.com/go-routeros/routeros) 建立**一条**持久 API 连接（8728，或 8729 TLS），`Async` 模式多路复用，所有命令复用该连接，没有每命令握手。`third_party/go-routeros` 固定了上游 [PR #32](https://github.com/go-routeros/routeros/pull/32) 的最小修复，并补上 Async 已结束时的 writer 解锁，避免快速回复丢失、单请求取消破坏共享 reader 或后续命令永久阻塞。
- 插件自己维护路由池：同一 IP 重复解析不再调用 API；同一 IP 出现不同 gateway 时打 warning，按 `conflict` 策略处理；被 `static` CIDR 覆盖的 IP 不重复添加。
- 所有路由带统一 `comment` 作为归属标记。启动时读取路由器上带该标记的路由并对账（接管 / 纠正 gateway / 补加 / 删除），退出时按 `on_exit` 清理，断线重连后自动再对账一次。
- 运行期间**不会**按时间删除动态路由（RouterOS 侧没有过期机制，插件也不做，避免与 cache 的 TTL 纠缠）。清理手段：退出、`POST /flush`、`max_routes` 上限触发的近似 LRU 淘汰，或定时重启 mosdns。
- 只处理 A 记录；AAAA 忽略并限频 warning（CRS 的 IPv6 L3HW 开销大，不建议使用）。
- 应答里不该成为主机路由的地址不写路由：`0.0.0.0`、回环、链路本地、组播、广播永远不写，`exclude` 里的网段按配置不写。DNS 应答本身原样返回，同一条应答里的其他地址照常写。见 [exclude](#exclude不写路由的地址)。
- 启动后做一次只读的 L3HW 体检并写日志，之后不再主动查询路由器。

## 配置

```yaml
api:
  http: 127.0.0.1:9091           # 管理 API；不是 http_server 插件

plugins:
  - tag: ros
    type: routeros
    args:
      # --- 连接 ---
      address: 192.168.88.1:8728   # 省略端口时按 tls 自动用 8728 / 8729
      username: mosdns             # 建议专用用户，policy 至少 api,read,write
      password: "******"
      tls: false                   # true 走 API-SSL；只影响启动时的一次握手
      insecure_skip_verify: false  # tls=true 且自签证书时置 true
      timeout: 2s                  # 对路由器：拨号/登录超时；有命令在等回复而路由器连续这么久没有任何动静，就断开重连。默认 2s。见"timeout 和 wait_timeout"一节
      # command_timeout: 10m       # 对路由器：一条命令最多等多久回复（排队的时间算在内），兜底用。默认 10m，不能小于 timeout
      # remove_timeout_per_route: 200ms   # 对路由器：remove 每删一条路由允许的时间。一条 remove 命令最多带 64 条，允许 条数 × 这个值。默认 200ms

      # --- 路由属性 ---
      gateway: 192.168.88.254      # 默认下一跳；$ros 不带参数时使用；必须是 IPv4 主机地址
      # comment: mosdns:ros        # 默认由插件 tag 生成；显式配置时必须保证每个管理实例唯一
      # routing_table: main        # 可省略
      # distance: 1                # 可省略

      # --- 动态路由池 ---
      max_routes: 40000            # 动态 /32 上限，超过按近似 LRU 淘汰（CRS504 host 表 64K，与 ARP 邻居共用）
      # exclude: ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"]   # 应答落在这些 IPv4 地址/网段里时不写路由。不写就是这三个内网段；写 [] 表示都不排除。见"exclude"一节
      conflict: keep               # 同 IP 不同 gateway：keep 保留旧的 / replace 改为新 gateway；都打 warning
      wait: true                   # true：等应答里每个 IP 的路由都写完再返回 DNS 应答（超时则直接返回）；false：后台队列异步下发
      wait_timeout: 2s             # 对 DNS 客户端：wait: true 时应答最多等这么久让路由器确认路由，到点照常应答。默认 2s，和 timeout 互不影响
      hw_delay: 100ms              # wait: true 时，add/set 返回后再把应答留这么久，等路由写进交换芯片；默认 100ms，0 为不等。见"hw_delay"一节
      on_exit: clean               # clean：退出时删除本插件的全部路由（含 static）；keep：留在路由器上
      on_start: adopt              # adopt：接管路由器上带标记的残留路由；clean：删除非 static 的残留
      # api_token: "change-me"     # 配置后管理 API 要求 Authorization: Bearer；不配置则只接受 loopback

      # --- 静态路由：启动时添加、永不淘汰 ---
      static:
        - gateway: 192.168.88.254
          ips: ["1.1.1.1", "8.8.8.0/24"]
          files: ["/etc/mosdns/proxy_ip.txt"]   # 每行一个 IP/CIDR，# 注释；IPv6 行跳过
        - gateway: 192.168.88.253
          files: ["/etc/mosdns/game_ip.txt"]

  - tag: proxy_seq
    type: sequence
    args:
      - exec: $forward_remote
      - exec: $ros                 # 默认 gateway
      # - exec: $ros 192.168.88.253   # 本条 sequence 指定其他 gateway
```

校验规则：`address`、`username`、`gateway` 必填；`static[].gateway` 必填（不继承默认值）；同一 CIDR 在不同 `static` 组里指向不同 gateway 会启动报错；`exclude` 里写了不是 IP/CIDR 的内容会启动报错；`wait: true` 时 `wait_timeout + hw_delay` 必须小于 5 秒，`command_timeout` 不能小于 `timeout`，否则启动报错。

### `exclude`：不写路由的地址

`$ros` 把应答里的 A 记录写成 `/32`，而应答的内容不由本机决定：拦截类上游会返回 `0.0.0.0` 或 `127.0.0.1`，内外网分离解析的名字会返回内网地址，恶意域名可以返回任意地址。这样的地址写成经 gateway 的主机路由，轻则占用路由池和交换芯片的 host 表项，重则把发往某台内网主机的流量引到 gateway 上。

- **永远不写**（不需要配置，也关不掉）：`0.0.0.0`、`127.0.0.0/8`、`169.254.0.0/16`、`224.0.0.0/4`、`255.255.255.255`。
- **按 `exclude` 不写**：一个 IPv4 地址和网段的列表。
  - 不写这个选项：排除三个内网段 `10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`。gateway 和路由器自己的地址一般都在这里面。
  - 写了：用你写的列表**代替**默认值，不是在默认值上追加。要在默认值之外再排除别的网段，把三个内网段也一起写上。
  - 确实要给内网地址写路由：`exclude: []`，什么都不排除。

  ```yaml
      exclude: ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10"]   # 默认的三个，再加一个
  ```

- 被排除的地址只是不写路由：查询不会失败，DNS 应答原样返回，同一条应答里其他地址照常写、照常等。每 10 秒最多打一条 warning（`no route written for an answer address`，带地址、原因和域名）。
- 只管 DNS 应答产生的动态路由，不影响 `static`。
- `on_start: adopt` 接管残留路由时用同一条规则：旧版本留下的、现在不该写的 `/32` 不接管，直接删除。从没有 `exclude` 的旧版本升级时，路由器上已有的内网地址 `/32` 会在启动时被删掉。
- 判断在未命中路由池之后才做，池命中的查询不经过它。

从旧版本升级且曾省略 `comment` 时，旧路由使用的是 `mosdns`。为避免遗留路由，升级时先显式保留 `comment: mosdns` 完成接管/清理；确认路由器上已无旧标记路由后，再切换到新的按 tag 默认值。

### 与 cache 配合

- 动态路由不过期，所以路由还在时 cache 命中跳过 `$ros` 不会造成路由丢失。路由被删掉之后（`POST /flush`、`max_routes` 淘汰），或者当时没有写成（路由器拒绝、池满、`flush` 进行中），被 cache 住的名字要等记录的 TTL 到期、查询重新走到 `$ros` 才会再写。
- 定时重启方案：`on_exit: clean`（默认），重启时 cache 和路由一起清空，状态一致。
- lazy cache + `dump_file` 热重启方案：`on_exit: keep` + `on_start: adopt`，重启后缓存命中的 IP 仍有路由。

### HTTP 接口

接口挂载在核心 `api.http`，不是 `http_server` 插件，路径前缀为 `/plugins/<tag>/`。未配置 `api_token` 时只接受 loopback 客户端。远程访问时核心 API 仍应只监听 loopback，由 HTTPS 反向代理暴露，并同时配置 token 和防火墙来源限制；不要在明文 LAN HTTP 上传输 Bearer token。

| 接口 | 说明 |
|---|---|
| `GET /routes` | 池内全部路由（static + dynamic，含状态与 RouterOS `.id`） |
| `GET /stats` | 池计数、最近一次对账结果、连接状态，以及当场拉取的 `l3hw-settings/monitor` 字段 |
| `POST /flush` | 删除全部动态路由并对账一次；还必须带 `X-Mosdns-Confirm: flush` |

这些接口没有自动调用者，不访问就不产生任何流量。

```bash
curl -H 'Authorization: Bearer change-me' http://127.0.0.1:9091/plugins/ros/stats
curl -X POST -H 'Authorization: Bearer change-me' -H 'X-Mosdns-Confirm: flush' \
  http://127.0.0.1:9091/plugins/ros/flush
```

## prefer_probe：和 routeros 配套的 A/AAAA 首选

`prefer_probe` 是本仓库新增的另一个插件（`plugin/executable/prefer_probe/`），用来代替 `prefer_ipv4` / `prefer_ipv6`。功能相同：一个名字有首选类型的记录时，另一种类型的查询得到空应答。区别只有一个：**判断在 DNS 答案确定的那一刻做出，不等 sequence 里后面的插件**。

### 为什么配了 routeros 要用它

`prefer_ipv4` 收到 AAAA 时会补发一条参考 A，等参考 A 把后面的整条 sequence 走完，才知道这个名字有没有 A。配了 `$ros` 且 `wait: true` 时，参考 A 要等路由写完才算走完，于是"有没有 A"被绑在了"路由写完没有"上。`prefer_ipv4` 只等 500 ms，到点就把 AAAA 应答原样放行；客户端有 IPv6 时会走 IPv6，绕开本插件写的路由。

"有没有 A"在上游应答回来时就知道了，和路由无关。`prefer_probe` 在那一刻判断。

实测（CRS504-4XQ，冷启动后 25 个名字同时首次解析 A 和 AAAA，同一个二进制，只换配置，每种配置冷启动 3 次）：

| | `prefer_ipv4` | `prefer_probe` + `probe_done` |
|---|---|---|
| AAAA 耗时中位数 | 502–503 ms | 1.8–2.7 ms |
| AAAA 耗时最大 | 505–506 ms | 4.9–6.7 ms |
| 等满 500 ms 后被原样放行的名字 | 19 个 | 0 |
| 其中带 AAAA 记录到达客户端的 | 4–5 个 | 0 |
| A 耗时中位数（等路由，两者相同） | 579–609 ms | 547–659 ms |
| 25 个主机并行建连的墙钟 | 1.52 s | 1.43–1.53 s，TLS 超时 0，重传 0 |

`prefer_probe` 不加任何 `probe_done` 时，同样的测试结果和 `prefer_ipv4` 相同（AAAA 502 ms，19 个等满，5 个带记录）。

AAAA 的耗时就是上游解析参考 A 的耗时（上游对某个名字慢时观察到过 86 ms、110 ms）。参考 A 的解析比 `timeout` 还慢时（例如上游丢包，mosdns 的 UDP 上游 1 秒后才重发），那个名字的 AAAA 仍会等满 `timeout` 后放行；要覆盖一次重发可以写 `prefer_probe ipv4 1500ms`。

### 写法

sequence 里两个词，不需要新的插件块，也不需要另写一条解析用的 sequence：

- `prefer_probe <ipv4|ipv6> [timeout]`：放在原来 `prefer_ipv4` / `prefer_ipv6` 的位置。
- `probe_done`：紧跟在每个 forward 之后，表示"DNS 解析到这里结束，答案已经定了"。不带参数。

```yaml
      - exec: prefer_probe ipv4          # 首选 v4，timeout 用默认的 500ms
      - exec: prefer_probe ipv4 1s       # 首选 v4，timeout 指定为 1 秒
      - exec: prefer_probe ipv6 300ms    # 首选 v6，timeout 指定为 300 毫秒
```

- 类型必填，只能是 `ipv4` 或 `ipv6`。
- `timeout` 可省，默认 `500ms`。写法是 Go 的时长字符串，带单位，如 `300ms`、`1s`、`1.5s`；必须大于 0、小于 5 秒（原因见下面"`timeout` 和 mosdns 的 5 秒"）。
- 写错（缺类型、类型拼错、时长不带单位、不是正数或不小于 5 秒、多写了参数，或者 `probe_done` 后面带了参数）在加载配置时报错，mosdns 不启动。

`timeout` 的含义：原始应答（首选 v4 时就是 AAAA）已经回来、但还不知道有没有首选类型的记录时，再等多久。到点就把原始应答放行。

- 调大：首选更严格，A 解析慢的名字不会漏 AAAA；代价是 A 解析丢包时 AAAA 多等同样长的时间。
- 调小：反过来。

#### `timeout` 和 mosdns 的 5 秒

mosdns 自己给每条查询 5 秒：从收到查询起算，5 秒内没有应答，服务端就结束这条查询，给客户端回 SERVFAIL。这是 mosdns 的限制，不是本插件的；它是代码里的固定值（`pkg/server_handler/entry_handler.go` 的 `defaultQueryTimeout`），**配置文件里没有选项可以改**，对所有插件都一样。

它和 `timeout` 的关系：

- `timeout` 从原始应答回来的那一刻起算，那时这条查询已经用掉了一段时间。所以 `timeout` 写成 5 秒或更大永远等不满。这样的配置在加载时报错，mosdns 不启动；插件不会替你悄悄改成一个小一点的值。
- `timeout` 写多少就等多少，没有别的隐藏上限。
- 小于 5 秒的 `timeout` 也可能等不满：原始应答自己回来得很晚时（例如第 4 秒才回来，而 `timeout` 是 `2s`），等到第 5 秒 mosdns 就结束这条查询，客户端收到 SERVFAIL。`prefer_ipv4` 的 500 ms 遇到同样情况也是这个结果。上游应答 3 秒以上才回来时客户端多半已经重试或放弃，所以一般不需要为此调整。
- 建议范围：`500ms`–`2s`。

### 配套配置

把 `prefer_ipv4` 换成 `prefer_probe ipv4`，每个 forward 后加一行 `probe_done`：

```yaml
  - tag: remote_query
    type: sequence
    args:
      - exec: $forward_remote
      - exec: probe_done             # 解析到这里结束
      - exec: $ros                   # wait: true 时在这里等路由写完

  - tag: local_query
    type: sequence
    args:
      - exec: $forward_local
      - exec: probe_done             # 后面没有 $ros 也照样加，见下

  - tag: main_sequence
    type: sequence
    args:
      - exec: prefer_probe ipv4      # 原来是 prefer_ipv4
      - exec: $cache
      - matches: has_resp
        exec: accept
      - matches: qname $remote_site
        exec: goto remote_query
      - exec: goto local_query
```

配套使用时各自负责什么：

- A 查询：照常走主 sequence，`$ros` 在 `wait: true` 下等路由写完再应答。
- AAAA 查询：参考 A 走到 `probe_done` 时就给出空应答，不等路由。
- 参考 A 本身继续走完，路由和 cache 照常写。`probe_done` 只上报，不截断。

### 行为

以 `prefer_probe ipv4` 为例（`ipv6` 完全对称）。

| 查询 | 情况 | 结果 |
|---|---|---|
| A | 任何 | 直通。返回时应答里有 A 记录就记住这个名字 |
| AAAA | 名字已被记住有 A | 立即返回空应答 |
| AAAA | 参考 A 走到 `probe_done`，应答里有 A 记录 | 记住名字，立即返回空应答 |
| AAAA | 参考 A 走到 `probe_done`，应答里没有 A 记录 | 返回原始 AAAA 应答 |
| AAAA | 参考 A 没经过 `probe_done` 就走完了 | 按它最终的应答判断（同 `prefer_ipv4`） |
| AAAA | 参考 A 出错 | 返回原始 AAAA 应答 |
| AAAA | 原始 AAAA 已返回，还没有判断结果 | 再等最多 `timeout`，超时返回原始 AAAA 应答 |
| 其他类型、多 question | 任何 | 直通 |

- 参考 A 和原始 AAAA 并行发出，和 `prefer_ipv4` 一样。
- 名字缓存沿用 `prefer_ipv4` 的参数：64K 条、1 小时。
- `probe_done` 对不是参考查询的普通查询什么都不做，不改应答。

### probe_done 是什么，加和不加的区别

插件只有一条规则：**参考查询的答案一确定，就判断**。它有两个途径得知答案确定了，哪个先到用哪个：

1. 参考查询走到了一个 `probe_done`。这是你在配置里告诉它"解析到这里结束了"。
2. 参考查询的 sequence 走完了。走完了答案自然已经定了。

所以加和不加的区别只有一个：**AAAA 的判断要不要把"解析之后的那一段"也等完**。一处都不加时只剩途径 2，行为和 `prefer_ipv4` 完全一样。

| 路径 | 解析之后还有什么 | 不加 `probe_done` | 加 `probe_done` |
|---|---|---|---|
| 后面有 `$ros`（`wait: true`） | 等路由写完：冷突发里 0.3–1 s，最长到 `routeros` 的 `wait_timeout + hw_delay` | AAAA 等到路由写完才判断；超过 `timeout` 还没结果，AAAA 被放行 | 解析一结束就判断，AAAA 马上得到空应答 |
| 后面只有 `ttl`、`accept` 之类 | 微秒级 | 解析结束后几微秒 sequence 走完，随即判断 | 早几微秒，观察不到差别 |
| cache 命中 | `accept` 当场结束 sequence | 当场判断 | 这条路径上没有解析行，放不了也不需要 |

加不加都不变的东西：A 查询的全部行为；参考 A 的副作用（照常写路由、照常填 cache）；判断的结果。变的只是什么时候得出结果，以及因此会不会撞上 `timeout`。

不走 `$ros` 的路径加不加都一样，不是因为插件区别对待了 `routeros`，它不认识 `routeros`。原因是那些路径上"答案确定"和"sequence 走完"是同一时刻。`$ros` 只是会在解析之后挡住应答的一种节点，换成别的会挡应答的插件，道理一样。统一在每个 forward 后都加，以后在后面接别的插件时不用再回头想。

### 放置规则和限制

- 紧跟在 forward 之后。不能放到 `$ros` 之后的公共 sequence 里来代替，那时路由已经等完了，等于没加。
- 判断依据是 `probe_done` 那一刻的应答。如果 forward 之后还有会删改应答记录的节点，`probe_done` 放到它们后面。`ttl` 只改 TTL 数值，不算。
- 用了 `fallback` 插件时，把 `fallback` 那一行当作 forward：`probe_done` 紧跟在它后面，不要放进 primary / secondary 的分支里。放在分支里时它上报的是那个分支的答案，即使最后采用的是另一个分支。
- forward 失败、没有应答时，`probe_done` 不上报，判断退回到途径 2。

### 开销

和 `prefer_ipv4` 在同一条 sequence 上对比（`go test -bench . ./plugin/executable/prefer_probe/`，AMD Ryzen 7 7840HS，每项 10 次取中位数，解析节点耗时为 0）：

| 路径 | `prefer_ipv4` | `prefer_probe` |
|---|---|---|
| A 查询 | 495 ns，12 次分配 | 497 ns，12 次分配 |
| AAAA，名字已被记住 | 410 ns，10 次分配 | 408 ns，10 次分配 |
| AAAA，名字还没被记住 | 4.70 µs，45 次分配 | 4.85 µs，47 次分配 |
| `probe_done` 经过一条普通查询 | — | 2.3 ns，0 次分配 |

- A 查询和已记住名字的 AAAA 两条路径做的事和 `prefer_ipv4` 相同，耗时相同。整个 mosdns 进程压测也是如此（名字都已在 cache 里，32 路并发，两种配置交替各启动 8 次取中位数）：A 查询 23.5 万 qps 对 `prefer_ipv4` 的 23.2 万，AAAA 两者都是 27.4 万。原始输出和脚本在 [reviews](./reviews/README.md) 里这次修复的归档中。
- 名字还没被记住时多出的两次分配，是把判断结果挂到参考查询上所需的。这个数字只是插件自己的 CPU 开销；这条路径上客户端等 AAAA 应答的时间在实机上从约 500 ms 降到约 6 ms（见上文实测）。

## RouterOS 侧准备

```routeros
/ip/service set api disabled=no            # 或 api-ssl
/user/group add name=mosdns policy=api,read,write
/user add name=mosdns group=mosdns password=******
/interface/ethernet/switch set 0 l3-hw-offloading=yes
/interface/ethernet/switch/port set [find] l3-hw-offloading=yes   # 按需选择端口
```

L3HW 要点：

- `/ip/route print` 的 `H` 标志只表示该路由**可以**被卸载；实际卸载情况看 `/interface/ethernet/switch/l3hw-settings/monitor`：`ipv4-hosts` 是硬件里的 `/32` 条目数（本插件的动态路由落在这里），`ipv4-shortest-hw-prefix` 非 0 表示硬件表满、短前缀走 CPU，`route-queue-size` 应恒为 0。
- gateway 必须是连通网段内的 IPv4 地址（不能是接口名），且该接口 / VLAN / bridge 成员端口的 `l3-hw-offloading` 为 yes。启动体检会按 `/ip/address` 找到每个 gateway 所在接口并检查，异常时打 warning。
- 驱动出错时 RouterOS 会自动关闭 `l3-hw-offloading` 并显示错误码；建议 `l3hw-settings set autorestart=yes`。
- 管理口（CRS504 的 `ether1`）挂在独立的小交换芯片上、不参与 L3HW，gateway 不要放在管理网段。

## 实测数据（CRS504-4XQ，RouterOS 7.23.8，直连管理口，ping 0.4 ms）

一条动态路由从 `$ros` 执行到按新下一跳转发要经过两段：

```
$ros 执行 ──① API add，RouterOS 提交配置──▶ 路由出现在 /ip/route ──② 驱动写入交换芯片──▶ 按新路由转发
            wait=true 时 DNS 应答等这一步        wait=true 时再等 hw_delay，盖住这一段
```

② 完成之前路由还不起作用：芯片里能匹配这个目的地址的仍是原有的路由（通常是默认路由），包在芯片里就按它转发了，不经过 CPU，RouterOS 表里那条新的 `/32` 用不上。RouterOS 没有按路由查询"已进芯片"的接口（`/ip/route` 的 `H` 在路由刚出现时就是真），所以 ② 只能按时间等，见 [hw_delay](#hw_delayadd-返回之后再等多久)。

| 阶段 | 结果（轮询分辨率 5 ms） |
|---|---|
| ① API `add` 往返，单连接顺序 | min 21 ms，p50 22 ms，max 24 ms（n=20） |
| ① 并发 `add` | RouterOS **串行提交**：1 路 37 条/s，4 路 50/s，16 路 55/s；并发只拉长单条延迟（16 路 p50 293 ms） |
| ② `/32` 从 `add` 返回到第一个包按新路由转发 | 中位数 20 ms，p99 65 ms，最大 84 ms（逐条发包探测，分辨率 1 ms，35095 条，每批 10–10000 条）；走 host 表，`route-index-delay-min` 设 1s 或 0s 结果相同 |
| ② 前缀路由（static CIDR）从 `add` 返回到硬件 | `route-index-delay-min=1s`（默认）：p50 1.03 s；`0s`：p50 30 ms（与 `/32` 相同）。完整参数矩阵见下 |
| `remove` 200 条 | 一条命令带 200 个 `.id`：4.6 s；路由器侧脚本 `remove [find comment=…]`：5.4 s。约 23 ms/条，没有更快的办法 |
| 重复添加同一 `dst-address` | RouterOS **静默接受**，不报错；去重完全由插件的路由池负责，启动对账会删除路由器上的重复项 |

### `l3hw-settings/advanced` 参数对延迟的影响（每组 n=6，分辨率 5 ms，测后复原）

| 配置 | `/24` add→硬件 p50 | `/32` add→硬件 p50 | API `add` 往返 |
|---|---|---|---|
| 默认（min 1s / max 10s / queue-high 256） | **1.03 s** | 35 ms | 21–26 ms |
| `route-index-delay-min=0s` | 30 ms | 30 ms | 不变 |
| 只设 `route-index-delay-max=0s` | 32 ms（RouterOS 会把 min 一并压到 0） | 35 ms | 不变 |
| min=0 max=0 | 34 ms | 37 ms | 不变 |
| 以上 + `route-queue-limit-high=0` | 28 ms | 27 ms | 不变 |
| 以上 + `route-queue-limit-high=1` | 33 ms | 29 ms | 不变 |
| 以上 + `shwp-reset-counter=0 partial-offload-chunk=16` | 28 ms | 29 ms | 不变 |

- `/32` 动态路由在任何配置下都是 25–40 ms，这些参数对它们没有影响。
- 前缀路由只需 `route-index-delay-min=0s` 一项即可从 1 s 降到 30 ms；`max` 单独设 0 等价于把 min 也设 0，min 为 0 后 max 不再有作用。
- `route-queue-limit-*`、`shwp-reset-counter`、`partial-offload-chunk` 管的是大表批处理与部分卸载，对单条延迟无可测影响；`neigh-*` 管 ARP 邻居保活，与路由写入无关。
- **没有任何参数能缩短 API `add` 往返（约 21 ms）**，这是 RouterOS 配置提交的固定成本，也是 `wait: true` 所等待的部分。

说明：p50 / p90 为百分位（中位数 / 90% 样本以内），不是条数。

一条 `/32` 从 `$ros` 执行到按新路由转发，多数约 40 ms（① 约 22 ms，② 约 20 ms），慢的超过 100 ms。`wait: true` 时客户端在 ① 结束再过 `hw_delay` 后拿到 DNS 应答。

### `hw_delay`：add 返回之后再等多久

`wait: true` 时，一个 IP 的 `add`（或改 gateway 的 `set`）返回后，带这个 IP 的应答再留 `hw_delay` 才放行。默认 `100ms`。

- 按 IP 计时，不叠加：每个 IP 从自己的 `add` 返回起算，应答等到它最后一个 IP 到点。`add` 仍是一条一条写（约 22 ms 一条），所以一个名字有 4 个新 IP 时是 4 × 22 ms + 100 ms，不是 4 × 122 ms。
- 这段时间里到达的、带同一个 IP 的其他查询一起等，不会从路由池直接应答。
- 写入失败的 IP 不等。池命中和 cache 命中不受影响。
- `wait: false` 不留应答，这个选项对它不起作用（写了会打一条 warning）。
- 写法是带单位的时长，如 `100ms`、`0.15s`；`0` 可以不带单位，表示不等（行为和没有这个选项的旧版本相同）。必须不小于 0、小于 5 秒（mosdns 给每条查询的时间，见 prefer_probe 一节），否则加载配置时报错。

为什么需要：`add` 返回时 ② 还没做完。应答这时放行，客户端立刻建连，SYN 按旧路由出去；几十毫秒后 `/32` 进芯片，同一条连接后面的包改走新下一跳，从另一个出口出去，对端不认，连接卡到客户端超时或被重置。实测（25 个真实站点，冷的路由池，A 一返回就连 443 做 TLS，下一跳和默认路由是两个出口）：一次打开一个主机，`hw_delay: 0` 时 96 条冷连接失败 45 条，`hw_delay: 100ms` 时 115 条失败 0 条。

#### 为什么默认是 100 ms

要盖住的是"还差"：从应答放行，到它最后一个 IP 真的按新路由转发，还差多少毫秒。把 `hw_delay` 设成 0 去量，量到的就是 `hw_delay` 需要的大小。在 CRS504-4XQ 上：

| 场景，`hw_delay: 0` | 放行时有 IP 还没生效的应答 | 还差：中位数 / p99 / 最大 |
|---|---|---|
| 一次解析一个新名字（打开一个新站点） | 3100 个里 3100 个 | 15 / 59 / **77 ms** |
| 25 个新名字同时解析，每次隔 3 秒（冷着打开一个页面） | 7000 个里 849 个 | 0.2 / 35 / **98 ms** |
| 同样的突发连着打，每次只隔 0.3 秒，持续 6 分钟 | 8750 个里 1208 个 | 0.2 / 34 / **147 ms** |

- 平均只有十几毫秒，但默认值要按最慢的那些定：放行早了的连接不是慢一点，而是断掉。
- 单个名字时，"还差"就是路由进芯片的时间。很多名字同时解析时，`add` 在 RouterOS 里排队，应答成批返回，多数路由那时已经在芯片里，所以放行早的只占一成多，但最慢的反而更慢。
- **100 ms 盖住前两行**，也就是平常会遇到的情况。对第二行几乎没有余量（98 ms）。用 100 ms 复测：一次一个名字 1900 个应答，0 个放行早了；隔 3 秒的突发 200 次（5000 个应答），0 次。
- **盖不住第三行**。新名字连续几分钟不停地成批涌入时，RouterOS 隔一阵会慢下来，这之前刚确认的几条路由晚进芯片：350 次突发里有 4 次、每次一两个应答超过 100 ms（104–147 ms）。默认值下，这种负载大约每 80 次突发有 1 次早放 5–47 ms。
- 再大就是让每个新 IP 都多等：单个新名字的解析从约 50 ms 变成约 150 ms（`200ms` 时约 250 ms）；25 个名字同时解析时，最后一个应答从约 0.9 s 变成约 1.0 s。

什么时候改：

- 调大到 `150ms`–`200ms`：想给突发留余量，或者经常有新名字长时间成批涌入（例如很多客户端同时冷启动）。`200ms` 实测 200 次连着打的突发里 0 次早放。连续写入 30000 条的测试里见过 1 条 212 ms，要连它也盖住用 `250ms`。
- 调小：只在自己量过、最大值明显更小的设备上。
- `0`：不等。只在不在意新 IP 的第一条连接时用。

上表是这一台交换机、这个 RouterOS 版本的数。换了型号或版本，`hw_delay` 要盖住的时间可能不一样，需要在自己的设备上量。怎么量、量的时候容易错在哪，见 [measuring-hw-delay.md](./reviews/f946944de231cc27ad027f0d80221ab73b30fc4d_to_3fc294163a9c2ef9b688f5098d74695bf12fe863/head-bb125e9659a8d5fa90ce71854a87dfa48ff2f683/measuring-hw-delay.md)。那份文档只讲思路，探测程序要按自己的网络来写；这次修复的完整记录和原始数据在同一个目录下。

### `wait` 对 DNS 延迟的影响（mosdns 实例实测，`hosts` 插件返回固定 IP，上游耗时为 0）

下表是 `hw_delay: 0` 时测的。默认配置下 `wait: true` 一列里"新 IP"的每个数字再加 100 ms。

| 场景 | `wait: true` | `wait: false` |
|---|---|---|
| 新 IP，顺序查询 ×20 | p50 35 ms，max 43 ms | 0 ms |
| 同 20 个再查一次（池命中，不调 API） | 0 ms | 0 ms |
| 新 IP，20 条并发（模拟打开一个网页） | min 151 ms，p50 278 ms，**max 346 ms** | 0 ms |
| 新 IP，60 条并发 | min 366 ms，p50 807 ms，**max 966 ms** | 1 ms |

并发时延迟**串行叠加**：RouterOS 每秒只提交约 55 条，第 k 条应答要等前 k−1 条提交完，所以 20 条并发的最后一条等了 346 ms。只有**首次出现、且未命中 cache 的 IP** 才会进入这条路径；池命中（同一 IP 再次解析）和 cache 命中都是 0 ms。

真实页面（`www.cloudflare.com` 等 10 个域名并发，上游 223.5.5.5 本身约 300 ms）：`wait: true` 首次 p50 620 ms / max 844 ms，`wait: false` 首次 p50 296 ms / max 967 ms（max 来自上游 CNAME 链，与插件无关）。第二次两者都约 300 ms。

是否可感知：首次打开一个全新站点时，`wait: true` 让各域名的 DNS 应答多等 20–350 ms（取决于同时有多少新 IP）再加 `hw_delay`，之后不再有；浏览器通常并行请求，整体多花的时间约等于最后一条的等待（几百毫秒），一般可感知但不明显。`wait: false` 则 DNS 零延迟，但第一个连接的首包在路由生效前（单条约 40 ms，慢的超过 100 ms，排队时更久）会按默认路由走，若默认路由和目标 gateway 不是同一个出口，这条连接会在中途换路径。

`wait: true` 等待的单位是 IP，不是查询。一条应答要等到它里面每个正在写入的 IP 都落定（`add` 返回，再过 `hw_delay`），不论这条 `/32` 是它自己发起的，还是另一条查询先发起的（另一个域名解析到同一个 IP，或 `prefer_ipv4` / `prefer_probe` 为同一个名字补发的参考 A）。否则先放出去的那条应答会让客户端按默认路由建连，随后 `/32` 生效，把还活着的连接换到新下一跳；TLS 握手较慢的远端站点会在中途断流，表现为首次打开卡到客户端超时。

- 代价：共用 IP 的域名首次解析也要排队，耗时等于该 IP 落定的时刻。
- 只依赖其中部分 IP 的应答在那几个 IP 落定时就返回，不等别的查询整批写完。
- 等待以 `wait_timeout + hw_delay` 为上限（默认 2.1 秒），到点照常应答。查询自己的期限到了（mosdns 给每条查询 5 秒），或者客户端断开了，也照常应答，不会变成 SERVFAIL。
- 到点放行的只是 DNS 应答，`add` 不受影响：它继续等路由器回复，回复到了路由照常生效。见下面"`timeout` 和 `wait_timeout`"一节。

`prefer_ipv4` 的参考查询会经过 `$ros`、被路由写入挡住，冷启动突发里排队超过它 500 ms 等待上限的名字，第一次查询的 AAAA 会被原样放行。配了 `routeros` 时用 `prefer_probe` 代替它，见 [prefer_probe：和 routeros 配套的 A/AAAA 首选](#prefer_probe和-routeros-配套的-aaaaa-首选)。

建议：

- 默认 `wait: true`，分流正确性优先。若更在意首次打开速度且能接受首个连接走默认路由，改 `wait: false`。
- 退出清理耗时 ≈ 23 ms × 路由数（1000 条约 23 s，10000 条约 4 min），期间每 5 秒有一行进度日志。用 systemd 管理时相应调大 `TimeoutStopSec`；池很大时考虑 `on_exit: keep` + `on_start: adopt`（接管不调 API，瞬间完成）。
- 动态路由全是 `/32`，`route-index-delay-*` 对它们无影响；仅当 `static` 里有很多 CIDR 且希望启动后立刻进硬件时，才考虑 `/interface/ethernet/switch/l3hw-settings/advanced set route-index-delay-min=0s`。
- RouterOS 的 `/ip/service set api disabled=yes` 不会断开已建立的 API 会话；插件靠 TCP 层错误感知断线，实测断线后 1 s 起指数退避重连，期间学到的 IP 标记 offline，重连后由对账统一补加。对账期间查询怎么处理见下面"对账期间的查询"一节。

### `timeout` 和 `wait_timeout`

两个选项回答两个不同的问题，互不影响，默认都是 2 秒：

| 选项 | 回答的问题 | 管什么 | 到点之后 |
|---|---|---|---|
| `timeout` | 路由器多久没反应算出了问题 | 拨号、登录的超时；有命令在等回复时，路由器**连续**这么久没有发回任何数据（批量的 list / remove 是 30 秒） | 拨号、登录：这次连接失败，退避后重试。命令：断开连接，1 秒起指数退避重连，重连后对账 |
| `wait_timeout` | DNS 客户端最多为路由等多久 | `wait: true` 时，应答等路由器确认路由的上限。确认之后还要再留 `hw_delay`，所以应答最多留 `wait_timeout + hw_delay` | 应答放行。`add` 不受影响，继续等路由器回复 |

怎么调：

- 想让 DNS 少等或多等：只动 `wait_timeout`。它必须大于 0，并且 `wait_timeout + hw_delay` 小于 5 秒（mosdns 给每条查询 5 秒，再长永远等不满），否则启动报错。`wait: false` 时它不起作用，写了会打一条 warning。
- 路由器或到路由器的网络慢：只动 `timeout`。它要比路由器执行一条 `add` / `set` 的时间长（实测约 22 ms，偶尔 130–170 ms）。

`timeout` 看的是整条连接，不是某一条命令。RouterOS 一条一条提交路由，约 22 ms 一条，同时发出的 N 条 `add` 里最后一条要等前面 N−1 条提交完才有回复。只要回复在陆续回来（哪怕回的是别的 `add`），连接就是活的，排在后面的命令一直等到轮到它，等多久都不算超时。

`remove` 是例外：它约 23 ms 删一条，整条命令做完才回复一次，这期间路由器不回任何东西，不能算它没反应。

- **拆成小命令**：一条 `remove` 最多带 64 条路由（约 1.5 秒）。池满后的淘汰、`POST /flush`、退出清理、对账删多余的路由都一样。大批量删除就是很多条这样的命令，路由器每隔一两秒回复一次；超过 64 条的删除每 5 秒打一行进度日志（`routeros removing routes`，`removed` / `total`）。合成大命令并不更快，每条路由的耗时是一样的。
- **允许的沉默时间按条数算**：条数 × `remove_timeout_per_route`（默认 `200ms`），不少于 `timeout`。64 条是 12.8 秒，是实测耗时的约 9 倍。路由器删得慢、淘汰时出现断线重连，就调大它。
- **在途期间别的命令也按它的时间算**：路由器正在删 64 条路由时发出的 `add`，是排在这条 `remove` 后面，不是路由器死了。代价是这期间路由器真死了的话，最多晚 12.8 秒才发现。
- 对账时列出全部路由的命令允许 30 秒（原有的固定值），同样适用于它在途期间的其他命令。

以默认配置、同时来了 150 个新 IP 为例：

| 时间 | 发生什么 |
|---|---|
| 0 s | 150 条 `add` 同时发给路由器，路由器按顺序一条一条提交 |
| 0–2.1 s | 排在前面的约 90 个 IP：路由器回复后再过 `hw_delay`，带它的应答放行，客户端连接时路由已经生效 |
| 2.1 s | 其余约 60 个 IP 的应答到了 `wait_timeout + hw_delay`，放行。这时它们的路由还没写完，客户端可能先按默认路由连上 |
| 2.1–3.3 s | 剩下的 `add` 按顺序得到回复，路由陆续生效。连接没有断：路由器一直在回复，和 `timeout` 无关 |

所以突发超过 `wait_timeout ÷ 22 ms`（默认约 90 条）时，排在后面的应答会在路由写完之前放行。想让更多应答等到路由，调大 `wait_timeout`。

连接在两种情况下被断开重连：

- **路由器没有动静**：有命令在等回复，而路由器连续 `timeout` 没有发回任何数据（卡死、断网）。有 `remove` 或列表命令在途时按上面说的时间算。
- **某条命令超过 `command_timeout` 没有回复**：即使路由器一直在回别的命令。这是兜底，防止一条永远不来的回复把 `POST /flush` 和退出永久卡住。默认 `10m`，按 22 ms 一条算够排约 27000 条；一次涌入的新 IP 比这还多时（超过默认 `max_routes` 的三分之二），排在最后的会撞上它，按断线处理：重连，对账把没写完的补上。
  - 调大（比如 `30m`）：更大的突发也不会撞上。代价是真有回复丢失时，`flush` 和退出要卡这么久。
  - 它不能小于 `timeout`，否则启动报错。调得接近 `timeout` 等于回到"排队就断线"。

从没有 `wait_timeout` 的旧版本升级：以前 `timeout` 同时也是应答的等待上限。配置里的 `timeout` 不是 2 秒、又没有写 `wait_timeout` 时，应答的等待上限会从原来的 `timeout` 变成 2 秒，启动时有一条 warning 提示。要保持原来的等待时间，加一行 `wait_timeout`，值和 `timeout` 相同（不能到 5 秒）。

### 对账期间的查询

断线重连之后要对账一次（列出路由器上的路由，把缺的补上、多的删掉）。对账期间不能写新路由，否则它拿到的不是一份一致的快照。对账一条一条补，按每条约 22 ms 推算（没有在设备上量），离线期间学到 500 个 IP 就是约 11 秒。

这段时间里：

- 池命中的查询不受影响，立即应答。应答里的地址都被 `static` 覆盖、或者都不写路由（见 `exclude`）时也一样，没有东西要写，不等。
- 带新 IP 的查询（`wait: true`）最多等 `wait_timeout + hw_delay`，和平时的上限相同：
  - 对账在这之前结束：接着写路由，等它落定再应答，和平时一样。
  - 对账还没结束：先应答，路由等对账结束后写入，不会丢。
- 对账自己补上或改过的路由，和查询写的路由一样要过 `hw_delay` 才算落定：这之前它不算池命中，对账也要等最后一条落定才结束。所以对账结束后放行的应答，路由都已经确认了至少 `hw_delay`。
- `wait: false` 本来就不等，路由同样在对账结束后写入。它的后台队列是 1024 条，对账很久、新 IP 又很多时可能排满，排满之后的会丢弃并打 warning，等下一次查询再写。

## 构建

```sh
go build -o mosdns .
```

Release 由 `routeros*` 前缀的 tag 触发（与上游 `v*` 分开）。

## 后续

- 第二版：`health_interval` 周期健康检查（monitor 告警 + count 对账）。
- 第三版：`idle_timeout` 按最近命中时间淘汰动态路由。
