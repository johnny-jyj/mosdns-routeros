# 代码审查修复归档：routeros 的 5 个潜在 bug，以及修的过程中处理的 6 件相关的事

这是一份代码审查的修复记录。审查对象是 `c78f21c` 的 `plugin/executable/routeros/`，发现 5 个潜在 bug（`prefer_probe` 没有发现问题）。这里记录每个问题的原因、怎么修的、怎么验证的，包括实机上修复前后的对比。

## 追溯信息

- 审查范围：`f946944de231cc27ad027f0d80221ab73b30fc4d^..c78f21c91e3ecc588a1f17c77d18f531380561c8`
- 修复提交：`1299480d9081493526263f8408a7c89ac131ae52` — `routeros: fix the five defects found by the review of c78f21c`
- 修复 diff SHA-256（`git diff c78f21c 1299480 | sha256sum`）：`e6311018492896efa865e9fc7e3ac8a91d114189e32ada858529bfdf40971a2c`
- 审查笔记（仓库外）：`notes/routeros-prefer-probe-code-review.md`；修复笔记：`notes/routeros-code-review-fix.md`。本归档自包含，不依赖它们。
- 上一份记录：[`head-bb125e9`](../../f946944de231cc27ad027f0d80221ab73b30fc4d_to_3fc294163a9c2ef9b688f5098d74695bf12fe863/head-bb125e9659a8d5fa90ce71854a87dfa48ff2f683/review.md)。它 6.4 里"重连后对账补加的路由不 hold"那一项在这次一并关闭（6.3）。
- 结果：**5 个问题全部修复**；另外处理了 6 件相关的事（第 6 节）；没有处理的列在第 9 节。
- 实机：CRS504-4XQ，RouterOS 7.23.8，2026-12-13。测试前后路由器状态相同。

机器可读的信息见同目录 `metadata.yaml`。复现和验证用的脚本在 `repro/`，原始输出在 `evidence/`。

## 摘要

| # | 问题 | 触发条件 | 怎么修的 | 实机上修复前 → 修复后 |
|---|---|---|---|---|
| 1 | 新 IP 一次来得多，`add` 在路由器上排队超过 `timeout`，整条 API 连接被关掉重连 | `wait: true`，同时出现的新 IP 多于约 90 个 | 判断"连接死了"改成看路由器有没有动静，不再看单条命令等了多久 | 300 个新 IP：断线 2 次、`add route failed` 544 条 → 0 次、0 条 |
| 2 | 对账期间，带新 IP 的查询一直卡到对账结束 | `wait: true`，断线重连后的对账正在进行 | 查询最多等 `wait_timeout + hw_delay`；写路由交给后台，等对账结束再写 | 对账期间 30 条查询：全部超过 8 秒没有应答 → 2.1 秒应答，0 失败 |
| 3 | 连接被本端关掉时，还没回复的命令被当成"成功" | 任一命令出错或超时、或者关闭插件时，还有别的命令在途 | 没有收到 `!done` 的回复一律算失败 | 只做了单元验证 |
| 4 | 应答里任何 A 地址都写成 `/32` | 应答含 `0.0.0.0`、回环、组播、内网地址等 | 5 类地址永远不写；新选项 `exclude`，默认排除三个内网段 | 8 种这样的应答：修复后 0 条路由，应答不受影响（修复前的行为没有在实机上跑，见 4.3） |
| 5 | 对账补加失败后，条目上留着一个已经不存在的 `.id` | 路由在路由器上被删，并且对账补加它时传输失败 | 补加之前先把 `.id` 清掉 | 只做了单元验证 |

性能：命中路径的代码没有动。基准、整进程压测（约 16 万 qps）、单个新名字的解析耗时（123 ms）修复前后相同。

新增 4 个配置项（`wait_timeout`、`command_timeout`、`remove_timeout_per_route`、`exclude`），都有默认值。**有两处默认行为变了**，见第 7 节。

---

## 1. `add` 排队被当成超时，连接被关掉

### 1.1 原因

- `wait: true` 时每条未命中的查询各自调一次 `add`，N 个新 IP 就是 N 条 `add` 同时发到同一条 API 连接上。
- RouterOS 一条一条提交，实测约 17–28 ms 一条。第 k 条的回复要等前 k−1 条提交完。
- 修复前，每条命令从**自己发出**开始计时（`client.go` 的 `runTimeout`，`context.WithTimeout(timeout)`），到点就关掉整条连接。
- 所以排在约 `timeout ÷ 22 ms`（默认约 90 条）之后的 `add` 一定到点。它没有死，只是还没轮到。连接一关，所有在途的 `add` 一起失败，然后是 1 秒退避、重连、对账把失败的补上。
- `timeout` 当时还同时是 DNS 应答的等待上限。应答到点放行是预期的降级；命令到点关连接不是。

### 1.2 修复

位置：`client.go` 的 `runTimeout`、`cmdWatchdog`、`activityConn`。

规则：**有命令在等回复时，路由器连续 `timeout` 没发回任何数据，才认为连接死了。**

- 连接包了一层，每次从路由器读到数据就记一下时间（单调时钟）。
- 每条命令的到点时间 = max(自己发出的时间, 连接上最后一次读到数据的时间) + 允许的沉默时间。
- 定时器到点时如果这期间又读到过数据，就顺延；否则关连接。
- 路由器回的是不是这条命令的回复无所谓：它还在回别人，就说明它活着，这条只是在排队。
- 对端不读（写阻塞）的情况和原来一样被覆盖：读不到数据，到点关连接，写随之返回。

兜底：一条命令发出 `command_timeout`（新选项，默认 `10m`）还没有回复，不管连接上有没有动静都关掉重连。否则路由器一直回别的命令、唯独某一条的回复永远不来时，这条命令会一直等，`POST /flush` 和退出也跟着卡住。10 分钟按 22 ms 一条够排约 27000 条；同时在途的 `add` 理论上最多到 `max_routes`（默认 40000，约 15 分钟），所以一次涌入超过约 27000 个新 IP 时仍会撞上它，那时按断线处理。它不能小于 `timeout`。

### 1.3 验证

单元（假 RouterOS API 服务器，一条一条处理命令）：

- `TestCmdWatchdogRemaining`：规则本身，13 种情况查表。
- `TestCommandsQueuedPastTimeoutKeepConnection`、`TestWaitModeBurstQueuedPastTimeoutKeepsConnection`：80 条 `add` 排队约 800 ms，`timeout` 300 ms，连接保持、全部写入、没有失败日志；应答仍在等待上限放行。
- `TestCommandGivenUpTimeoutAfterLastData`：路由器回了三倍 `timeout` 的别的命令之后沉默，在最后一次数据之后 `timeout` 断开，不早不晚。
- `TestCommandGivenUpAtWaitLimit`：路由器一直回别的命令、唯独一条不回，到 `command_timeout` 断开。
- `TestSilentRouterMidBurstRecovers`：突发中途路由器不再回复（已执行的 `add` 回复丢失），断线、重连、对账之后每个地址恰好一条路由。

实机（`evidence/device/burst-before.txt`、`burst-new.txt`）：300 个新名字同时解析，各一个新地址，`timeout: 2s`。同一进程里做两次，中间 `flush`。

| | 修复前（`c78f21c`） | 修复后 |
|---|---|---|
| `routeros api connection lost` | 2 次（每次突发 1 次） | 0 |
| `add route failed` | 544 条 | 0 |
| 对账次数（含启动和 `flush` 各 1 次） | 4 | 2 |
| 300 条路由全部确认 | 5.80 s | 4.98 s |
| 应答耗时中位数 / 最大 | 2004 / 2069 ms | 2104 / 2120 ms |

- 修复前的应答在 2.0 秒放行，是因为连接被关、等待随之结束；修复后在 2.1 秒，是等待上限（2 秒 + `hw_delay`）。
- 修复前的 300 条最后也都在，但不是按设计写上的：连接被关之后，已经发给路由器的 `add` 仍然被路由器执行完了，1 秒后重连的对账只是把它们认领回来（日志里是 `router: 300, adopted: 300, added: 0`）。排队更长时，对账会在路由器还没执行完的时候列表，再把"缺的"补一遍，那些路由就会重复，要到下一次对账才删。修复后不断线，也就没有这条路。

---

## 2. 对账期间带新 IP 的查询被无上限卡住

### 2.1 原因

- 断线重连之后要对账（`pool.Sync`）：列出路由器上的路由，把缺的补上、多的删掉。对账期间不能写新路由，所以它全程拿着 `opMu` 的写锁。
- 带新 IP 的查询要先拿这把锁的读锁（`beginLearn`）。对账没结束，它就一直等。
- 这个等待发生在等待上限的计时器创建**之前**；`exec` 又不看查询的 context。对账多久它等多久。
- 对账约 22 ms 补一条，离线期间学到 300 个 IP 就是约 8 秒。mosdns 给每条查询 5 秒，但入口是同步调用，要等 `exec` 自己返回，所以这些查询在这期间没有任何应答。
- 等锁的查询手里还拿着 `lifeMu` 的读锁，`flush` 和退出也跟着排队。

### 2.2 修复

位置：`routeros.go` 的 `execMiss`，`pool.go` 的 `tryBeginLearn`。

思路：**应答不无限等，写路由在后台继续。**

1. 查询先试一下能不能拿到锁（`tryBeginLearn`，拿不到立刻返回）。
2. 拿到了：和以前完全一样。平时走的都是这条路。
3. 拿不到（对账正在进行，或者正在排队等锁）：起一个后台 goroutine 去等锁，等到之后由它写路由；查询自己开始 `wait_timeout + hw_delay` 的计时，同时看自己的 context。
4. 后台拿到锁之后，把"要等哪些 IP 落定"通过一个带缓冲的 channel 交给查询。查询还在等就接着等这些 IP 落定；已经到点走了就没人收，后台照常把路由写完。

另外，查询等路由落定的那一段也加上了 `ctx.Done()`。期限到了或者客户端断开时，返回的是应答而不是错误：应答已经在手里，让查询失败并不能让路由更快写好。

各自的超时：

| 谁在等 | 等多久 |
|---|---|
| 查询 | 最多 `wait_timeout + hw_delay`（默认 2.1 秒） |
| 后台的写入，等对账结束 | 没有自己的超时，对账多久它等多久 |
| 对账本身 | 它发的每条命令都受问题 1 的规则管；路由器死了，对账会失败退出 |

### 2.3 验证

单元：

- `TestTryBeginLearnDoesNotWaitForSync`：对账正在进行、以及对账正在排队等锁时，`tryBeginLearn` 都立刻返回且不改动池。
- `TestWaitModeAnswersWhileSyncRuns`：对账被卡住期间，池命中立即应答；新 IP 的查询在等待上限应答，这期间不持有 `lifeMu`，路由没有跨过对账写入；对账结束后路由写上。
- `TestWaitModeWaitsOutShortSync`：对账在上限内结束，查询接着等路由落定（含 `hw_delay`）再应答。
- `TestWaitModeHonoursQueryContext`：context 到期或已经结束，返回应答而不是错误，路由照写。
- `TestFlushAndCloseBehindSync`：对账期间有查询的写入排在后面时，`flush` 和退出等它们，之后不留路由。
- `TestWaitModeSyncBarrierUnderContention`：对账不停地跑，16 路并发写重叠的地址；没有重复路由，没有丢失的唤醒，`Exec` 返回时路由都在。

实机（`evidence/device/sync-before.txt`、`sync-new*.txt`、`sync-race.txt`）。在插件和路由器之间放一个本机 TCP 代理来断开连接：写 20 条路由，断开，离线期间解析 300 个新名字，恢复，重连后的对账要补 300 条（约 7–8 秒）；对账期间解析 30 个新名字和 1 个已在池里的名字。

| 对账期间 | 修复前 | 修复后（7 次，含 1 次 race 版本） |
|---|---|---|
| 30 个新名字的应答 | 全部超过 8 秒没有应答（测试客户端 8 秒超时） | 2100–2102 ms，0 失败 |
| 池里已有的名字 | 0.6 ms | 0.5–0.7 ms |
| 对账结束后 | 350 条路由 | 350 条路由，其中 30 条是对账结束后写的（下面说明里那 3 次少 3–30 条，少的正是没有到达 mosdns 的查询） |

说明：修复后的 7 次里有 3 次（`sync-new`、`sync-new3`、`sync-new4`），离线那一步的 300 个查询里有 3–30 个没有应答。原因是测试方法：300 个 UDP 查询在同一瞬间发出，偶尔撑满 mosdns 那一个 UDP 套接字的接收缓冲，被内核丢掉，根本没有到达 mosdns。`sync-new4` 记下了内核计数：丢 30 个包，正好 30 个查询没有应答。之后脚本把这一步改成 100 路并发。这些查询和被测的东西无关，那 3 次里"对账期间"的结果和其余 4 次相同。

---

## 3. 本端关连接时，在途命令返回"成功"

### 3.1 原因

`go-routeros` 的 `closeTags` 在**本端主动关连接**时，把所有还没回复的命令用 `nil` 错误结束，回复里只有已经收到的那一部分（`Done == nil`）。只有 `AddRoute` 检查了 `Done`，其余三个把它当成功：

- `SetRoute`：改 gateway 没有执行，条目却被标成已同步，之后 `FastHit` 直接命中。
- `RemoveRoutes`：一条没删，没有任何提示。
- `ListRoutes`：只收到一部分就当成完整列表去对账。

触发它的是任何一次本端关连接：某条命令超时或出错、关闭插件。问题 1 是最常见的触发方式，但不是唯一的。

### 3.2 修复

位置：`client.go` 的 `runTimeout`，一处判断。**没有错误但回复里没有 `!done`，返回 `errConnClosed`。** 所有命令都经过这里。没有改 `third_party/go-routeros`。

### 3.3 验证

- `TestLocalCloseFailsCommandsInFlight`：路由器上 10 条路由，`list` 发回 3 行后停住，`remove` 和 `set` 不回复，另一条命令出错使客户端关连接。三个调用都返回错误，`list` 不返回那 3 行。修复前三个都是成功。
- `TestCloseFailsCommandsInFlight`：关闭客户端时在途的 `set` 返回错误。
- `TestTrapKeepsConnection`：路由器拒绝一条命令（trap）时返回的是 trap，连接不关（`runTimeout` 改写后没有变的行为）。

没有做实机验证：需要在命令在途时让本端关连接并观察返回值，实机上造不出确定的时序。

---

## 4. 应答里的任何 A 地址都写成路由

### 4.1 原因

`exec` 把 Answer 段里的 A 记录原样交给路由池。应答的内容不由本机决定：拦截类上游返回 `0.0.0.0` 或 `127.0.0.1`，内外网分离解析的名字返回内网地址，恶意域名可以返回任意地址。内网地址写成经 gateway 的 `/32`，会把发往那台内网主机的流量从直连网段引到 gateway。

### 4.2 修复

位置：`routeros.go` 的 `execMiss`、`dynamicOnly`、`parseExclude`，`pool.go` 的 `routable`。

- **永远不写**（不需要配置，也关不掉）：`0.0.0.0`、`127.0.0.0/8`、`169.254.0.0/16`、`224.0.0.0/4`、`255.255.255.255`。和 gateway 的合法性检查用同一个函数。
- **按 `exclude` 不写**（新选项，IPv4 地址或网段的列表）：
  - 不写这个选项：`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`。gateway 和路由器自己的地址一般都在里面。
  - 写了：代替默认值，不是追加。
  - `exclude: []`：什么都不排除。
- 被挡住的地址只是不写路由：查询不失败，DNS 应答原样返回，同一条应答里别的地址照常写、照常等。warning 每 10 秒最多一条。
- `on_start: adopt` 接管残留路由时用同一条规则：这类 `/32` 不接管，直接删。
- 过滤放在"没有命中路由池"之后。被挡的地址永远进不了池，所以带它的应答一定不命中；命中的查询不经过这段代码。有地址被挡掉时用剩下的再查一次池。

### 4.3 验证

单元：`TestRoutable`、`TestExecWritesNoRouteForUnroutableAnswers`（保留地址、混合应答、默认排除、空列表、自定义列表、`wait: false`）、`TestAdoptSkipsUnroutable`、`TestParseExclude`（含配置加载器交过来的 `[]` 和缺省）。

实机（`evidence/device/exclude-new.txt`、`exclude-empty.txt`、`exclude-own.txt`），只跑了修复后的二进制：

| 应答 | 耗时 | 路由器上 |
|---|---|---|
| `0.0.0.0`、`127.0.0.1`、`169.254.1.1`、`224.0.0.251`、`255.255.255.255` | 0.2–0.7 ms | 没有路由 |
| `10.1.2.3`、`172.16.5.5`、`192.168.88.1`（默认排除） | 0.2–0.3 ms | 没有路由 |
| `0.0.0.0` 和 `198.18.19.136` 一起 | 168 ms | 只有 `198.18.19.136/32` |
| `198.18.19.137`、`198.19.0.7`、`198.18.19.138` | 122–124 ms | 各一条 |

- 应答都原样返回，日志里 `no route written for an answer address` 1 条。
- `exclude: []` 和自定义列表经过真实的配置加载：启动日志里 `exclude` 分别是 0 和 2。
- **修复前的二进制没有在实机上跑这一项**：那会把 `0.0.0.0/32`、路由器自己的地址之类真的写到交换机上。

---

## 5. 对账补加失败后条目留着过期的 `.id`

### 5.1 原因

对账发现池里某条路由在路由器上没有了，就把它放进补加的列表。`.id` 只在补加成功时才换成新的；补加遇到传输错误时，条目变成 offline，`.id` 还是那条已经不存在的路由的。之后重试会对这个 `.id` 发 `set`，淘汰、`flush`、退出会拿它去 `remove`。RouterOS 如果复用了这个 `.id`，就会改到别的路由。

### 5.2 修复

位置：`pool.go` 的 `syncLocked`，两处。

- 放进补加列表时把 `.id` 清零。
- 对账里还有一条类似的路径：先 `set`，路由器回"没有这一条"，再补加，补加又失败。这里原来也留着旧 `.id`，一并清零。

顺带修好：对账删路由之前会跳过"池里有条目正在用"的 `.id`（`filterOwnedIDs`）。旧 `.id` 留着时，如果那条路由是跑到了别的 routing table，它会被当成有主而删不掉。

### 5.3 验证

`TestSyncForgetsIDOfRouteGoneFromRouter`，三种情况：路由被删且补加失败；`set` 发现路由没了且补加失败；路由在别的 table 里且补加失败（那条路由仍然被删掉）。没有做实机验证。

---

## 6. 修的过程中一并处理的

### 6.1 `timeout` 拆成 `timeout` 和 `wait_timeout`

原来 `timeout` 一个值管三件事：拨号登录的超时、路由器多久没反应算断线、DNS 应答最多等多久。前两件是路由器的事，第三件是 DNS 客户端的事。想让 DNS 少等，就得把路由器的超时一起调小。

| 选项 | 管什么 | 默认 |
|---|---|---|
| `timeout` | 路由器：拨号、登录、沉默多久算断线 | `2s` |
| `wait_timeout`（新） | DNS 客户端：`wait: true` 的应答最多等路由器确认多久 | `2s` |

- 两个互不影响。`wait_timeout` 不写时是固定的 2 秒，不跟着 `timeout` 走。
- `wait_timeout` 必须大于 0；`wait: true` 时 `wait_timeout + hw_delay` 必须小于 5 秒，否则启动报错。`wait: false` 时写了它会打一条 warning。
- 解析和校验集中在 `routeros.go` 的 `parseTiming`。

验证：`TestParseTiming`、`TestInitWiresConfiguration`、`TestWaitTimeoutIsIndependentOfRouterTimeout`。实机（`split-short-router-timeout.txt`、`split-short-wait.txt`），80 个新 IP 的突发：

| 配置 | 应答 | 连接 | 路由 |
|---|---|---|---|
| `timeout: 500ms`，`wait_timeout: 3s` | 544–1428 ms，都等到了路由确认 | 没有断（`add` 排了约 1.3 秒，是 `timeout` 的 2.6 倍） | 80 条 |
| `timeout: 2s`，`wait_timeout: 300ms` | 402–403 ms，到点放行 | 没有断 | 80 条，应答放行后 1.3 秒写齐 |

### 6.2 慢的 `remove`

"看连接有没有动静"对很多条短命令排队有效。它对付不了一条本身就要很久、这期间路由器什么都不回的命令，`remove` 就是这样：约 25 ms 删一条，整条命令做完才回复一次。

实机上量了删 256 条路由，按不同的命令大小（`evidence/device/rmbench.txt`）：

| 一条命令删几条 | 命令数 | 总耗时 | 每条路由 | 单条命令耗时 |
|---|---|---|---|---|
| 256 | 1 | 6.46 s | 25.2 ms | 6457 ms |
| 64 | 4 | 6.56 s | 25.6 ms | 1497–1864 ms |
| 16 | 16 | 6.67 s | 26.1 ms | 340–702 ms |
| 1 | 256 | 7.41 s | 28.9 ms | 18–178 ms |

（同一项测试更早跑过一遍，没有存输出，每条路由 24.3–26.9 ms，结论相同。）合成大命令不更快，只是让路由器沉默得更久。所以：

- **拆成小命令**：一条 `remove` 最多带 64 条路由（`removeBatch`，原来是 500）。淘汰本来就不超过 64 条；`flush`、退出、对账的大批量删除现在是很多条 64 的命令。超过 64 条的删除每 5 秒打一行进度日志。
- **允许的沉默时间按条数算**：条数 × `remove_timeout_per_route`（新选项，默认 `200ms`），不少于 `timeout`。64 条是 12.8 秒，约为实测的 7–8 倍。路由器删得慢时可以调大它。
- **在途期间借给别的命令**：这样的命令没回复之前，同一条连接上所有命令都按它的时间算。`list` 的 30 秒同理。

原来 `list` 和 `remove` 共用"至少 30 秒"（`minBulkTimeout`，提交 `624eb2f`）。这个数没有实测依据，大概是因为 500 条的 `remove` 要十几秒。现在只有 `list` 还在用它。

验证：`TestRemoveRoutesInSmallCommands`、`TestCommandsBehindSlowRemoveKeepConnection`。实机（`evict64-before.txt`、`evict64-new.txt`、`evict64-race.txt`），`max_routes: 6400`，填满之后再来 640 个新 IP，16 路并发，触发 10 次每次 64 条的淘汰：

| | 修复前 | 修复后 |
|---|---|---|
| 淘汰期间的应答，中位数 / 最大 | 419 / 609 ms | 409 / 535 ms |
| 断线 | 0 | 0 |
| 淘汰的路由全部删完（race 版本上量的） | 没量 | 突发开始后 33.5 秒，路由器上正好 6400 条 |
| 退出时删 6400 条 | 168.6 s，没有日志 | 163.8 s，28 行进度日志 |
| `flush` 300 条（`burst-*.txt`） | 7.29 s | 7.33 s |

**这一项在实机上没有复现出修复前的故障。** 实机上 RouterOS 在执行一条 64 条的 `remove` 期间仍然在回复别的 `add`（淘汰期间应答最大约 0.6 秒），所以修复前也没有断线。会出问题的是连接上只有这一条 `remove` 的时候：64 条要 1.5–1.9 秒，离 2 秒的 `timeout` 很近；原来 500 条一批靠的是那个 30 秒。现在的做法不依赖路由器会不会穿插回复。

### 6.3 对账写的路由也等 `hw_delay`

原来对账自己 `add` 或 `set` 的路由，路由器一确认就算落定。对账一结束，等在后面的同 IP 查询立刻放行，而路由可能几毫秒前才写。查询写的路由要等 `hw_delay`，对账写的不等。这是上一份记录 6.4 留下的那一项。

现在（`pool.go` 的 `syncLocked`）：对账写的动态路由，确认之后同样保持"正在写" `hw_delay`，这期间不算池命中；对账等自己最后一条路由落定才结束。所以对账结束后放行的应答，路由都已经确认了至少 `hw_delay`。路由器上本来就在、不用改的路由不等。代价是对账只要写过动态路由，结束时间最多晚一个 `hw_delay`。

验证：`TestSyncHoldsItsRoutesForHWDelay`（补加、改 gateway、本来就在三种情况）。没有做实机验证（需要在对账刚结束的那一刻探测芯片）。

### 6.4 被 `static` 覆盖的地址

`static` 的网段记在另一张表里，不在动态路由池里，所以解析到这种地址的应答每次都不算池命中。未命中的路径会发现它被 `static` 覆盖、什么都不写，但要先拿两把锁，`wait: false` 下还占一个队列槽位，对账期间会白等到等待上限。

现在（`routeros.go` 的 `dynamicOnly`，`pool.go` 的 `coveredByStatic`）：未命中之后、加锁排队之前，先把被 `static` 覆盖的地址去掉。`static` 的表启动后不变，查它不需要锁。

验证：`TestStaticCoveredAnswerIsNotHeldBySync`。实机（`static-new.txt`）：解析到 `static` 网段里的地址 0.3–0.8 ms，没有动态路由。

### 6.5 一条 `remove` 里有一个 id 不存在

审查里这一条写的是"没有验证"。这次在实机上验证了（`evidence/device/rmbogus.txt`）：一条 `remove` 带三个 id，中间那个不存在，RouterOS 删掉第一个，报 `no such item (4)`，**第三个没有删**。也就是它按顺序删，遇到第一个不存在的就停。

后果：别人删了一条路由之后，带着它的那条 `remove` 命令里排在它后面的路由都留在路由器上（淘汰时是 warning 加上残留，要到下一次对账才清）。

修复（`client.go` 的 `removeChunk`）：`remove` 得到 `no such item` 时，改成一条一条删，已经不在的算成功。验证：`TestRemoveRoutesWithOneAlreadyGone`。

### 6.6 `Init` 的测试

原来 `Init` 没有测试，配置项有没有传到用它的地方只能靠读代码。`TestInitWiresConfiguration` 用假服务器走完整的 `Init`（连接、首次对账），逐项核对。

---

## 7. 配置与行为变化

| 选项 | 新增 | 默认 | 含义 |
|---|---|---|---|
| `timeout` | 否，含义变窄 | `2s` | 路由器：拨号、登录的超时；有命令在等回复时，路由器沉默多久算断线 |
| `command_timeout` | 是 | `10m` | 路由器：一条命令最多等多久回复，排队算在内。兜底。不能小于 `timeout` |
| `remove_timeout_per_route` | 是 | `200ms` | 路由器：`remove` 每删一条路由允许的时间。一条命令最多 64 条 |
| `wait_timeout` | 是 | `2s` | DNS 客户端：`wait: true` 的应答最多等路由器确认多久。加上 `hw_delay` 必须小于 5 秒 |
| `hw_delay` | 否 | `100ms` | 没变。现在对账写的路由也按它等 |
| `exclude` | 是 | 三个内网段 | 应答落在这些网段里不写路由。`[]` 表示都不排除 |

**默认行为变了的两处**（不改配置就会遇到）：

- **应答里的内网地址不再写路由。** 路由器上已有的内网地址 `/32` 会在启动时删掉。要保持原来的行为，写 `exclude: []`。
- **`timeout` 不再决定应答等多久。** 配置里 `timeout` 不是 `2s`、又没有写 `wait_timeout` 的，应答的等待上限从原来的 `timeout` 变成 2 秒，启动时有一条 warning。要保持原来的等待时间，加一行 `wait_timeout`。

其他：

- 应答到点放行的 warning，文字从 `...within timeout...` 改成 `routeros did not confirm route within wait_timeout; answering anyway`，字段名从 `timeout` 改成 `wait_timeout`。
- 新的 warning：`no route written for an answer address`；`routeros reconciliation still running after wait_timeout; answering before the route is written`。
- 新的 info：`routeros removing routes`（大批量删除的进度）。
- 启动日志 `routeros plugin ready` 多了 `timeout`、`command_timeout`、`remove_timeout_per_route`、`wait_timeout`、`exclude`。
- 退出和 `flush` 会等在途的 `add` 都有结果。修复前，排队超过 2 秒的 `add` 被打断，随后因为断线，退出时把路由留在了路由器上。
- 对账只要写过动态路由，结束时间最多晚 `hw_delay`。

`README.md`：配置块、校验规则、新增"`exclude`：不写路由的地址"、新增"`timeout` 和 `wait_timeout`"、新增"对账期间的查询"、"与 cache 配合"里"cache 命中不丢路由"那句补上了成立的条件。

没有改的：`FastHit` 和它之前的代码；`prefer_probe`；`third_party/go-routeros`；`go.mod`；`wait: false` 的路径（除了它也经过地址过滤）。

---

## 8. 验证

除另外注明，都在修复提交的源文件上做，Go 1.27.3，2026-12-13。验证在提交之前的工作区上完成：实机用的二进制（SHA-256 `22997b88…`）是最后一次改动非测试源文件之后编译的，之后到提交没有再改。二进制里嵌着版本库信息，所以从提交重新编译出来的 SHA-256 不同（`93209868…`）。

### 8.1 测试

新增 28 个测试、2 个基准，都在 `plugin/executable/routeros/`。各节已经列出。测试用的假 RouterOS API 服务器（`client_test.go` 的 `apiServer`）一条一条处理命令，`add`、`remove` 可以设耗时，`remove` 按实机的行为在第一个不存在的 id 处停下。

### 8.2 变异测试

`repro/mutate.py`，输出 `evidence/mutation-run.txt`。把每个缺陷放回去，或者换成一种看起来合理但错的修法，通过 build overlay 编进去跑测试，不动工作区。47 种，全部被测试抓到：

| 针对 | 种数 | 例子 |
|---|---|---|
| 问题 1 | 6 | 每条命令从自己发出起算（还原缺陷）；命令发出之前收到的数据也算；只要收到过数据就永不放弃；没有 `command_timeout`；放弃时不关连接；不记录读到数据的时间 |
| 问题 2 | 8 | 查询自己等对账（还原缺陷）；等对账没有上限；遇到对账就应答并丢掉路由；对账之后不等路由；路由跨过对账写入；等待不看 context（两处）；context 结束时让查询失败 |
| 问题 3 | 1 | 没有 `!done` 的回复算成功（还原缺陷） |
| 问题 4 | 9 | 任何地址都写路由（还原缺陷）；忽略 `exclude`；回环、组播、广播各自放行；有被挡地址时整条应答不写；让查询失败；warning 不限频；启动时接管这类残留 |
| 问题 5 | 2 | 补加失败留着旧 `.id`（还原缺陷）；`set` 发现路由没了之后留着旧 `.id` |
| 6.1 两个超时 | 7 | `wait_timeout` 不写时跟着 `timeout`；应答按 `timeout` 等；接受等于 5 秒的上限；不提示升级；`command_timeout` 小于 `timeout` 也接受；`command_timeout` 不起作用 |
| 6.2 `remove` | 5 | 慢命令不把时间借给别人；借出去不收回；不按条数算；不用 `remove_timeout_per_route`；不拆成小命令 |
| 6.3 对账的路由 | 3 | 对账补加的、对账改的路由立刻算池命中；对账不等路由落定就结束 |
| 6.4、默认值 | 4 | `static` 覆盖的应答等对账；默认什么都不排除；空列表当成默认；默认值里少一个网段 |
| 6.5 | 2 | 有一条已经不在时，同一条命令里其余的留在路由器上；单独一条已经不在算错误 |。

### 8.3 重复、竞态、静态检查

`repro/stress.sh`，输出 `evidence/unit-stress.txt`：

- `gofmt -l`（两个插件目录）：无输出。`go vet ./...`：通过。`go test -race -count=1 ./...`（全仓库）：通过。
- `routeros` 包：`-race` 30 遍、`GOMAXPROCS=1` 和 `2` 加 `-race` 各 5 遍、`taskset -c 0` 加 `-race` 3 遍、正常编译 30 遍，全部通过。
- 交叉编译 linux/arm64、linux/mipsle、linux/arm、windows/amd64、darwin/arm64、freebsd/amd64：通过（`evidence/cross-compile.txt`，在修复提交上做的）。

过程中出现过两次失败，都是新写的测试自己的毛病，改的是测试：`TestWaitModeHonoursQueryContext` 的计时起点取在了创建 context 之后（量出 49.9 ms，少于 50 ms）；`TestSyncHoldsItsRoutesForHWDelay` 用轮询得到的时刻当作路由器确认的时刻（量出 148.7 ms，少于 150 ms）。上面是改完之后的结果。

### 8.4 性能

**基准**（`repro/bench.sh`，`evidence/bench-summary.txt`）：修复前（`c78f21c`）和修复后的测试二进制交替各跑 10 次，取中位数。

| 基准 | 修复前 | 修复后 |
|---|---|---|
| `FastHit` | 5.45 ns，0 次分配 | 5.46 ns，0 次分配 |
| `LearnSyncedHit` | 6.45 ns，0 次分配 | 6.46 ns，0 次分配 |
| `Exec`，池命中，1 个 IP | 28.50 ns，1 次分配 | 27.66 ns，1 次分配 |
| `Exec`，池命中，4 个 IP | 115.85 ns，3 次分配 | 115.60 ns，3 次分配 |
| `Exec`，未命中（内存假后端） | 2885 ns，20 次分配 | 2899 ns，20 次分配 |
| 客户端一条 `add`（本机回环，立即回复） | 30.5 µs，194 次分配 | 29.8 µs，190 次分配 |
| 同上，16 条并发 | 13.03 µs，195 次分配 | 13.04 µs，191 次分配 |

各项的差都在各自 10 次运行的范围之内。命中路径（`FastHit` 和它之前的代码）没有加任何东西；未命中的代码都在单独的 `execMiss` 里，不撑大命中路径的栈帧（第一版直接写在 `exec` 里时，1 个 IP 的命中慢了约 1.6 ns）。

**整进程**（上一份记录的 `load_round.sh`，`evidence/device/load-*.txt`）：每条查询转发到本机的假上游，再在 `$ros` 里池命中；32 路并发；两种二进制交替各启动 3 次，每次 3 轮 30 万条。

| | 修复前 | 修复后 |
|---|---|---|
| 吞吐（9 轮的范围） | 159157–160591 qps | 158789–161104 qps |
| CPU 每千条 | 35.53–36.13 ms | 35.83–36.20 ms |

**新名字的解析耗时**（实机，`seq-before.txt`、`seq-new.txt`）：一次一个新名字，60 个，中位数 123 ms、p90 126 ms，修复前后相同。第二遍（池命中）0–1 ms。

### 8.5 实机

2026-12-13 18:40–20:15（UTC）。CRS504-4XQ，RouterOS 7.23.8。约束和前几份记录相同：管理只用 API；路由的 comment 只用 `mosdns-tmp-analyze`，下一跳 `192.168.8.1`，目的地址只在 `198.18.0.0/15`；mosdns 用 SIGINT 退出；每一轮开始前和结束后核对路由器，状态不对就不启动。

各节之外的：

- **`hw_delay` 没有被碰坏**（上一份记录的 `chip_round.sh` 和 `chipcheck`，`evidence/device/chip-*.txt`）：一次一个新名字 150 个应答、25 个同时隔 3 秒 40 次突发（1000 个应答）、改 gateway 60 个应答，放行时路由还没进芯片的都是 0。
- **真实站点**（上一份记录的 `real_round.sh`，`real-*.txt`）：一次一个主机 22 条冷连接 0 失败；25 个同时 0 失败；路由已在时 0 失败。
- **race 版本**（`*-race.txt`）：300 个新 IP 的突发加 `flush`、断线重连对账、6400 条路由的淘汰和退出，`DATA RACE` 0，panic 0。突发那一轮里有 18 和 17 个查询被内核丢掉（race 版本慢，300 个同时到的查询撑满了套接字缓冲；计数和没有应答的查询数相同），所以那一轮只到了 282 和 283 条路由，脚本里"300 条全部确认"那一行的时间没有意义。
- **收尾状态**：默认路由仍是 `0.0.0.0/0 → 192.168.5.1`；comment `mosdns-tmp-analyze` 和 `mosdns-jyj` 的路由都是 0 条；`ipv4-hosts=16`（测试前 16），`ipv4-routes-total=36`，`ipv4-shortest-hw-prefix=0`，`route-queue-size=0`。

### 8.6 审查的复现

审查带的复现测试（`repro/review/zz_review_repro_test.go.txt`）是"观察到 bug 才通过"。

- 在 `c78f21c` 上：8 个都通过，即 6 个 bug 的复现都成立（`evidence/review-repro-before.txt`，审查时的输出）。
- 在修复后的代码上：6 个复现都不再成立，2 个对照照常通过（`evidence/review-repro-after.txt`）。150 个新 IP 的突发：连接数 2 → 1，`add route failed` 63 → 0，全部写完 4.43 s → 3.47 s；对账期间的新 IP 查询 1.501 s → 51 ms；context 到期后 1.001 s → 51 ms；`list` / `remove` / `set` 从"成功"变成错误；`0.0.0.0` 不再写路由；失败的补加之后 `.id` 是 0。

---

## 9. 已知影响与遗留

### 9.1 没有验证到的

- 问题 3、问题 5、6.3 只有单元验证。
- 6.2 在实机上没有复现出修复前的故障（见那一节）。
- `remove` 每条 200 ms 的预算、"合成大命令不更快"，是在一台设备、最多 6400 条路由的表上量的。
- "路由器一直回别的命令、唯独一条不回"只在假服务器上造出来过。
- 连接被关掉时已经发给路由器的 `add`，实机上看到是继续执行的（1.3）。连接真的断了（不是排队）而路由器上还有没执行完的 `add` 时，对账可能在它们执行完之前列表，补出重复的路由，要到下一次对账才删。这条路径修复前后相同，只是不再由排队触发。

### 9.2 搁置的

- `wait: false`：对账很久时后台队列（1024 条）可能排满，排满后的路由丢弃。这个模式很少用。
- `wait: true` 下，对账期间每条带新 IP 的查询留一个后台 goroutine 等对账结束，数量没有上限（等于这段时间里带新 IP 的查询数）。
- **`list` 允许的沉默时间还是写死的 30 秒，这次有意不改。**
  - 它是什么：对账时发给交换机的 `/ip/route/print ?comment=<本插件的 comment>`（`client.go` 的 `ListRoutes`），列出交换机上带本插件 comment 的路由。启动、每次重连、`flush` 之后、退出清理的最后一次清扫各发一次。不是 HTTP 接口 `GET /routes`，那个只读路由池，不给交换机发命令。
  - 30 秒是什么：这条命令在途期间交换机最多可以这么久不回任何数据，超过就按断线处理（`bulkTimeout`，原来代码里的 `minBulkTimeout`，提交 `624eb2f`）。
  - 为什么不改：不知道设成多少合理。它取决于路由多的时候交换机开始回数据之前要多久，这次的测试量不到这个数（表最大 6400 条，`list` 没有出过问题，也没有单独计时）。没有依据就换一个数或者做成配置项，只是把一个猜的数换成另一个。
  - 什么时候处理：第二阶段加健康检查（README "后续"里的 `health_interval`）的时候。那时会周期性地对账和计数，`list` 要多久、要不要做成参数，应该在那里一起量、一起定。

### 9.3 审查"其他观察"里没有处理的

- `prefer_probe ipv4` 下每个冷名字的 AAAA 都会触发 `AAAA answers ignored` warning，没有降成 debug。
- `startupDiag` 被 `flush` 跳过之后不补做。
- 两个实例用相同的 tag 管同一台路由器会互删路由。
- 一条慢于 `timeout` 的只读命令（体检、`/stats` 的 monitor）单独在途时仍会关掉连接。

已经处理的："批量超时 30 秒余量偏薄"和"monitor 撞上长 `remove` 会断线"（6.2）；"一批 `remove` 里有不存在的 id"（6.5）；"被 `static` 覆盖的 IP 每次走慢路径"（6.4，仍不算池命中，但不再加锁和排队）；"`timeout` 没有校验、`timeout + hw_delay` 可以超过 5 秒"（6.1）。

---

## 10. 附件

`repro/`

- `review/`：审查带的复现。`zz_review_repro_test.go.txt` 和 `run.sh`（通过 build overlay 编进 `routeros` 包，在 `c78f21c` 的检出上跑）；`zz_review_repro_after_test.go.txt` 和 `run_after.sh` 是同一份测试只改了一个字段名（`RouterOS.timeout` 改名成了 `waitTimeout`），用来在修复后的代码上跑。脚本里默认的仓库路径是写的时候的本机路径，可以用第一个参数指定。
- `mutate.py`、`stress.sh`、`bench.sh`（及 `zz_bench_*_test.go.txt`）：8.2–8.4。
- 这里的 Go 测试源文件都以 `.go.txt` 结尾：它们只通过 build overlay 编进 `routeros` 包，不在原地编译；用 `.go` 的话会被当成仓库里的包，`go vet ./...` 会失败。
- `dev_round.sh`、`devcheck/`：实机的一轮和它用的工具（假上游、API 前面的 TCP 代理、查询、`remove` 计时）。按这个测试网络写的，地址写在里面；交换机的账号通过 `ROS_USER`、`ROS_PASS` 给；核对路由器状态的小工具没有收进来，通过 `ROSCHECK` 指定。芯片探测、真实站点、整进程压测用的是上一份记录 `repro/` 里的脚本。

`evidence/`

- `review-repro-before.txt`、`review-repro-after.txt`：8.6。
- `mutation-run.txt`、`unit-stress.txt`、`bench-before.txt`、`bench-after.txt`、`bench-summary.txt`：8.2–8.4。
- `cross-compile.txt`：8.3。
- `device/`：实机每一轮的输出（`*.txt`）和 mosdns 的日志（`*-mosdns.log`；真实站点和压测两类的日志没有收）。`rmbench.txt`、`rmbogus.txt` 是直接在 API 上做的两项。标签里 `before` 是 `c78f21c`（SHA-256 `339b5561…`），`new` 是修复后，`race` 是修复后加 `-race`。
