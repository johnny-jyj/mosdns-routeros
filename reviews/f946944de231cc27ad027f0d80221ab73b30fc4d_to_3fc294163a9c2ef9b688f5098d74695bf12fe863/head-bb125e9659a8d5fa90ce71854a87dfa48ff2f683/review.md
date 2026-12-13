# 事故修复归档：wait:true 在路由进交换芯片之前放行应答，新 IP 的第一条连接中途被换路

这是一份实际问题的修复记录，不是代码审查。问题表现为：客户端拿到一个新名字的 A 记录后立刻建连，TCP 连得上，随后 TLS 超时或连接被重置；同一个地址稍后再连就正常。原因是 `wait: true` 在 RouterOS 的 API 确认路由时就放行应答，而交换芯片要再过几十毫秒才按这条路由转发。

## 追溯信息

- 缺陷存在的范围：`f946944de231cc27ad027f0d80221ab73b30fc4d^..3fc294163a9c2ef9b688f5098d74695bf12fe863`，即本仓库的全部历史。`wait: true` 从一开始等的就是 API 的应答。
- 修复提交：`bb125e9659a8d5fa90ce71854a87dfa48ff2f683` — `routeros: hold wait-mode responses until the switch chip has the route`
- 修复 diff SHA-256（`git diff 3fc2941 bb125e9 | sha256sum`）：`2c8e4734377803bd09ce7c57010db70d4734fc1b37e9c0a001a88a6b2e5c3c84`
- 上一份记录：[`head-8f977c7`](../../f946944de231cc27ad027f0d80221ab73b30fc4d_to_e17523868dcff10bfcab810800f21743ca946b3c/head-8f977c7599cda6b5f8c04cee3b12d6edbdbf715a/review.md) 的 6.3 把本问题记为"相邻问题，未处理，原因是推断"。本记录关闭那一项。
- 调查笔记（仓库外）：`notes/routeros-wait-hardware-window.md`（现象）、`notes/routeros-l3hw-window-findings.md`（原因）、`notes/routeros-chip-after-add.md`、`notes/routeros-chip-after-add-rerun.md`、`notes/routeros-chip-batches.md`（进芯片要多久）、`notes/routeros-hw-delay-fix.md`（本次修复）
- 严重程度：**高**。条件满足时，一次打开一个新站点的冷连接约一半失败。
- 状态：**已修复**。新选项 `hw_delay` 默认 `100ms`，不需要改配置。遗留见第 6 节。

机器可读的信息见同目录 `metadata.yaml`。怎么在别的设备上量 `hw_delay` 见 [`measuring-hw-delay.md`](./measuring-hw-delay.md)。复现脚本在 `repro/`，原始数据在 `evidence/`。

## 摘要

- **现象**：新 IP 的第一条连接 TCP 连得上，TLS 超时或被重置。路由已经在的时候不出现。
- **原因**：API `add` 返回时路由只是进了 RouterOS 的表。芯片还没有这条 `/32`，继续按默认路由在硬件里转发这个目的地址，包不经过 CPU。几十毫秒后 `/32` 进芯片，同一条连接后面的包改从另一个出口出去。
- **修复**：`add` / `set` 成功后，这个 IP 再保持"正在写"的状态 `hw_delay`（默认 100 ms），到点才算落定。应答、以及这段时间里到达的同 IP 查询，都等到那时。
- **结果**：真实站点一次打开一个冷主机，失败从 96 条里 45 条降到 115 条里 0 条。探测测试里，放行早了的应答从 3100 个里 3100 个降到 1900 个里 0 个。
- **性能**：命中路径的代码没有动，基准和整进程压测前后相同。新 IP 第一次解析多等 100 ms。
- **遗留**：新名字连续几分钟不停地成批涌入时，约每 80 次突发有 1 次、一两个应答仍然早放（6.2）。

## 1. 现象与影响

### 1.1 最初看到的

上一份记录验证别的修复时，冷启动后 25 个主机同时解析、A 一返回就连 443 做 TLS：14 次冷突发里 4 次各有 1–2 个主机 TCP 连上了但 TLS 没完成。当时只是备案，原因是推断。

### 1.2 实际的影响面

比当时看到的严重。那次只测了突发，而突发恰好把问题掩盖了大半（2.3）。

- **一次解析一个新名字**（打开一个新站点）：每一个应答都在路由生效之前放行。3100 个应答，3100 个早，中位数早 15 ms，最多早 77 ms。
- **真实站点，一次打开一个冷主机**：96 条冷连接失败 45 条。只有 1 个 IP 的主机几乎每次都失败，2 个 IP 的主机约一半，4 个 IP 的主机不失败（客户端连的是第一个 IP，它的 `add` 比放行早六七十毫秒）。
- **25 个新名字同时解析**：约 13% 的应答早放；350 次突发里 308 次至少有一个。真实站点的冷突发 26 轮里 7 轮有连接失败。
- **改 gateway 的 `set`**（`conflict: replace`）同样：150 个应答 150 个早，最多 65 ms。

失败的样子有三种，取决于换路落在握手的哪一步：TLS 超时；连接被重置；TLS 在客户端看来已经完成（TLS 1.3 客户端发出 Finished 就算完成），但请求发出去之后没有任何响应。

出现的条件：

- 交换机做 L3 硬件转发，默认路由本身在芯片里。
- 新路由的下一跳和默认路由不是同一个出口。
- 客户端拿到应答后几十毫秒内发起连接。浏览器就是这样。
- 这个 IP 没有路由（第一次解析，或者被淘汰、清空之后）。

路由已经在时不出现：路由已在的突发 16 轮、400 条连接，0 条失败。

## 2. Root cause

### 2.1 触发链

以一个只有 1 个 IP 的新名字为例，修复前：

| 时刻 | 插件 | 交换机 | 客户端 |
|---|---|---|---|
| 0 | `$ros` 发出 `/ip/route/add` | | |
| 约 22 ms | API 返回 `!done`。条目标成 `stateSynced`，flight 关闭，应答放行 | 路由在 RouterOS 的表里。芯片里匹配这个地址的仍是默认路由 | 收到 A |
| 约 23 ms | | 芯片按默认路由转发，包不上 CPU | 发 SYN，从默认路由的出口出去 |
| 约 30 ms | | | 收到 SYN-ACK，发 ClientHello |
| 约 40 ms（中位数；最晚到 100 ms） | | `/32` 进芯片 | |
| 之后 | | 同一条连接的包改从新下一跳出去 | 对端看到的是另一个源地址来的、没有握手过的包：不理或者回 RST |

### 2.2 代码位置

修复前的 `plugin/executable/routeros/pool.go`，`Apply` 里：

```go
			id, err := p.be.AddRoute(netip.PrefixFrom(ipFromU32(a.e.ip), 32), a.gw)
			// ...
				case err == nil:
					a.e.id, a.e.state = id, stateSynced     // API 一返回就算落定
			// ...
			p.settleLocked(a)                               // 关 flight，等它的查询全部放行
```

`routeros.go` 的 `exec` 等的就是这些 flight。代码本身没有写错，错的是"API 返回等于路由可用"这个前提。README 当时写的是路由出现在 `/ip/route` 之后"CPU 可转发"。

### 2.3 为什么突发里反而少见

很多 `add` 同时排队时，RouterOS 串行提交，应答是成批回来的：同一毫秒里放行好几个名字。一条路由的应答回来时，它往往已经提交了几十毫秒，芯片已经装上了。所以冷突发里放行早的只有约 13% 的应答，集中在每一批的最后几条。

一次只有一个 `add` 时没有这层掩护：`add` 一返回应答就放行，芯片还要约 20 ms。

### 2.4 为什么之前没有发现

- 一直用冷突发做实机验证。那是为 `89c7823`（后到的查询提前放行）设计的场景，对这个问题恰好不敏感。
- README 的实测一节量过"`add` 返回到出现在硬件 `ipv4-hosts`"是 26–43 ms，但认为这段时间 CPU 会转发，所以没有当成问题。
- 单元测试用的假后端没有"确认了但还没生效"这个状态。
- 国内 CDN 的握手只要十几毫秒，常常赶在换路之前做完；失败的多是往返较长的主机，看起来像偶发。

### 2.5 排除掉的解释

- **防火墙、连接跟踪、service-port**：不是。连接跟踪是关的；两个数据口都开着 L3HW 时转发不经过 CPU 上的防火墙。
- **RouterOS 有接口能查"已进芯片"**：没有。`/ip/route` 的 `H` 在路由刚出现时就是真；`l3hw-settings/monitor` 的 `ipv4-hosts` 是全局计数；按前缀的硬件表命令不存在。所以只能按时间等。
- **`l3hw-settings/advanced` 的参数**：`route-index-delay-min/max` 已经是 0，对 `/32` 也没有影响。
- **远端服务器或路径不通**：同样的主机在路由已在时都成功。
- **`8f977c7` 引入**：修复前后的二进制都有。

## 3. 复现

### 3.1 条件

1.2 的四条。实机环境同前几份记录：CRS504-4XQ，RouterOS 7.23.8，默认路由 `0.0.0.0/0 → 192.168.5.1`，测试路由的下一跳是 `192.168.6.1` 或 `192.168.8.1`，测试主机在交换机后面。

### 3.2 单元测试

新测试依赖修复后才有的字段，不能原样放到修复前的代码上。等价的做法是在修复后的代码里把 hold 去掉（`repro/mutate.py` 的第 1 种变异，"路由器确认后完全不等"）：

```bash
python3 reviews/<本目录>/repro/mutate.py . 
```

预期（`evidence/mutation-run.txt` 第 1 条）：`TestHWDelayHoldsFlightAfterAdd`、`TestWaitModeHoldsResponseForHWDelay`、`TestWaitModeRouteInPlaceWhenExecReturns` 等 8 个测试失败。

### 3.3 实机：探测应答放行时路由是否已经生效

`repro/chipcheck/`：一个进程里有假上游（只回 `198.18.0.0/15` 的地址）、查询客户端和探测器。应答一到，对其中每个 IP 每毫秒发一个 TTL=2 的 UDP 包，序号放在目的端口里；回 ICMP 的是 `192.168.8.1` 才算已经按新路由转发。思路见 `measuring-hw-delay.md`。

```bash
(cd reviews/<本目录>/repro/chipcheck && go build -o /tmp/hwdelay/chipcheck .)
# chip_round.sh <标签> <mosdns 二进制> <hw_delay|none> <chipcheck 的选项>
reviews/<本目录>/repro/chip_round.sh single-before <修复前的二进制> none -mode single -rounds 100
reviews/<本目录>/repro/chip_round.sh page-before   <修复前的二进制> none -mode page   -rounds 10
```

预期：`single` 模式每个应答都"released before every address was in the chip"；`page` 模式一成多。

这些程序和脚本是按这个测试网络写的（网卡 `enp1s0f1np1`、管理口 `192.168.88.1:8728`、两个网关的地址都写在里面），换环境要改。

### 3.4 实机：真实站点

`repro/real_round.sh`：真实配置（`wait: true`、`prefer_probe`），`huawei_hosts.txt` 的 25 个主机，每轮重启进程。`seq` 一次一个主机（`seq_hosts.py`），`burst` 25 个同时（`burst_hosts.py`）。A 一返回就连应答里第一个 IP 的 443，做 TLS，读响应头，套接字超时 8 秒。

```bash
reviews/<本目录>/repro/real_round.sh seq6-before-1 <修复前的二进制> none gw6 seq
```

预期：19 条左右的冷连接里 8–9 条 `TimeoutError` 或 `ConnectionResetError`，一轮耗时 50 秒以上。

### 3.5 修复前的实测

2026-12-13，Go 1.27.3。"还差"是从应答放行到它最后一个 IP 按新路由转发的时间。

探测（`evidence/chip-summary.txt`，逐个应答在 `evidence/device/answers.csv.gz`）：

| 场景 | 应答 | 放行早了的 | 还差：中位数 / p99 / 最大 |
|---|---|---|---|
| 一次一个新名字 | 3100 | 3100 | 15 / 59 / 77 ms |
| 25 个同时，每次隔 3 秒（280 次） | 7000 | 849 | 0.2 / 35 / 98 ms |
| 25 个同时，连着打（350 次） | 8750 | 1208 | 0.2 / 34 / 147 ms |
| `set` 改 gateway，一次一个 | 150 | 150 | 14 / 57 / 65 ms |

前三行各有一部分是修复前的二进制跑的（100 个应答、10 次突发），其余是修复后的二进制设 `hw_delay: 0`，结果相同。

真实站点（`evidence/real-summary.txt`）：

| 出口 | 场景 | 轮数 | 有失败的轮数 | 冷连接 | 失败 |
|---|---|---|---|---|---|
| 192.168.6.1 | 一次一个主机 | 5 | 5 | 96 | 45 |
| 192.168.6.1 | 25 个同时 | 26 | 7 | 650 | 7 |
| 192.168.8.1 | 一次一个主机 | 2 | 2 | 38 | 13 |
| 192.168.8.1 | 25 个同时 | 3 | 2 | 75 | 3 |

## 4. 修复

### 4.1 设计

路由器确认一条 `add` 或 `set` 之后，这个 IP 再保持"正在写"`hw_delay` 这么久：

1. 条目记下路由器给的 `id`，但状态留在 `stateInflight`，flight 不关、不注销。
2. 起一个 `time.AfterFunc(hwDelay)`。到点后在 `mu` 下把条目标成 `stateSynced`，关 flight。
3. `Apply` 把这些 flight 收集起来，在返回之前等它们都关掉。

"正在写"的条目原有的规矩全部沿用，不需要新的状态：`FastHit` 不命中；后来的查询加入同一个 flight 一起等；淘汰跳过它；对账不碰它。

### 4.2 必须成立的不变量

- **应答放行时，它每个 IP 的路由都已经被路由器确认了至少 `hw_delay`。** 包括加入别人 flight 的查询。
- **按 IP 计时。** 每个 IP 的定时器从它自己的写入返回时开始。一个应答有 4 个新 IP 时等 4 次 `add` 加 1 次 `hw_delay`，不是 4 次。先写完的 IP 先落定，只依赖它的查询不用等整批。
- **`Apply` 返回时没有 hold 还在进行。** 所以 `opMu` 和插件的 `opsWG` 仍然罩住所有会改这些条目的操作，Flush、Close、对账看到的状态和修复前一样。
- **失败的写入不等。** trap、传输错误、离线、被 Flush 丢掉的条目都立刻落定。
- **hold 期间条目已经带着 `id`。** 这段时间里的 Flush 或 Close 能按 `id` 把路由删掉。
- **到点的定时器只动自己的条目。** 条目已被 Flush 丢掉时只放行等待者，不复活它，不碰同一 IP 的新条目和新 flight。
- **每个 flight 只关一次。** 仍然只在 `settleLocked` 里、`mu` 下关。
- **`hw_delay` 为 0、或 `wait: false` 时，走的是修复前的路径**：不建定时器，返回时直接 `stateSynced`。

### 4.3 代码改动

`plugin/executable/routeros/pool.go`

- `pool.hwDelay`、`poolConfig.hwDelay`。
- `Apply` 拆成 `Apply`（调 `runActions`，删淘汰的路由，等 hold）和 `runActions`（原来的循环体）。`set` 发现路由被删、转成 `add` 时调的也是 `runActions`，hold 交给外层的 `Apply` 等。
- `landLocked`：写入成功时决定要不要 hold；不要时照旧标成 `stateSynced`。
- `holdFlight`：起定时器。注释写了为什么要等、等的时候条目处在什么状态。

`plugin/executable/routeros/routeros.go`

- `Args.HWDelay`（`hw_delay`）、`defaultHWDelay`（100 ms，注释里有依据）、`parseHWDelay`、`effectiveHWDelay`。
- `exec` 等待的上限从 `timeout` 改成 `timeout + hw_delay`。
- 启动日志多一个 `hw_delay` 字段；`wait: false` 而又写了 `hw_delay` 时打一条 warning。

`pool_test.go`、`routeros_test.go`：12 个新测试，3 个原有测试改成不带和带 `hw_delay` 各跑一遍，见 5.1。

`README.md`：配置块加 `hw_delay`；新增"`hw_delay`：add 返回之后再等多久"一节（行为、默认值的依据、什么时候改）；"实测数据"里"CPU 可转发"的说法改掉，② 的数据换成逐条探测的结果；`timeout` 的说明改成 `timeout + hw_delay`。

### 4.4 行为变化

- `wait: true` 时，新 IP 第一次解析多等 `hw_delay`（默认 100 ms）。池命中和 cache 命中不变。
- 路由器确认之后 `hw_delay` 之内到达的同 IP 查询，从"池命中、立刻应答"变成"加入等待"。
- 应答最多留 `timeout + hw_delay`。
- 关闭和 `POST /flush` 最多多等一个 `hw_delay`。
- `hw_delay: 0` 时行为和修复前相同。`wait: false` 不受影响。

### 4.5 没有改的

- `FastHit` 和 `learn`。命中路径的代码一行没动。
- 重连后对账补加的路由（`Sync`）不 hold，见 6.4。
- `prefer_probe`、上游代码、`go.mod`。

### 4.6 没有选的做法

- **在 `exec` 里等完 flight 之后再睡 `hw_delay`**。改动最小，但挡不住别的查询：路由器一确认，条目就是 `stateSynced`，这 100 ms 里来的同 IP 查询走 `FastHit` 立刻应答。这正是 `89c7823` 修掉的那一类洞。
- **`Apply` 每写完一条就睡 `hw_delay`**。一个应答有 4 个 IP 就多等 400 ms。变异测试第 7 种是这个写法，`TestHWDelayIsPerIP` 抓得到。
- **整批写完再统一等一次**。先写完的 IP 被后面的 `add` 拖住，只依赖它的查询白等。
- **插件自己探测芯片是否换路**。准确，但要发包、要知道拓扑和跳数、要求网关不限速 ICMP，装在每个用户的环境里不现实。
- **轮询 `l3hw-settings/monitor`**。只有全局计数，并发写入时对不上；轮询本身还会拖慢 `add`。
- **放行前用防火墙挡住这个目的地址**。和"只写路由"的设计不符。

### 4.7 默认值为什么是 100 ms

依据是 3.5 的表：平常的两种场景里"还差"的最大值是 77 ms（单个名字）和 98 ms（隔开的突发）。100 ms 盖住这两种，对突发几乎没有余量。

- 盖不住连着打的突发（最大 147 ms，350 次里 4 次超过 100 ms）。这是很多客户端同时冷启动那一类负载，不是日常。
- 再大就是让每个新 IP 都多等。单个新名字的解析：`0` 时约 50 ms，`100ms` 时约 150 ms，`200ms` 时约 250 ms。
- README 写了什么时候用 `150ms`–`250ms`。

验证过程中默认值先定过 200 ms（按连着打的突发定的），补测了隔开的突发之后改成 100 ms。`evidence/` 里标着 `after`、`default` 的轮次是那时跑的，等于 `hw_delay: 200ms`；标着 `d100` 的是最终提交的代码。见第 7 节的对照表。

## 5. 验证

除另外注明，都在 `bb125e9` 的源文件上做（验证在提交之前的工作区上完成，编译出的二进制和从提交编译的相同，SHA-256 `339b5561…`），Go 1.27.3，2026-12-13。

### 5.1 测试

新增（`plugin/executable/routeros/`）：

- `TestHWDelayHoldsFlightAfterAdd`：本缺陷的回归测试。路由器确认之后、`hw_delay` 之内：flight 不关，`FastHit` 不命中，条目是 inflight，新查询加入同一个 flight，`Apply` 不返回。到点后全部落定，条目带着路由器给的 `id`。
- `TestHWDelayIsPerIP`：两个 IP 的一批，第二个 `add` 还卡着时第一个 IP 已经到点放行；第二个从它自己返回起算。
- `TestHWDelayHoldsFlightAfterSet`：`set` 同样 hold。
- `TestHWDelayFlushInsideHold`、`TestHWDelayCloseInsideHold`：hold 期间直接对池 Flush / Close。路由按 `id` 删掉；到点时只放行等待者，不复活旧条目，不动同一 IP 的新条目。
- `TestWaitModeHoldsResponseForHWDelay`：`Exec` 一层的回归测试。应答在 `add` 返回后至少 `hw_delay` 才放行，这期间到达的同 IP 查询一起等，之后的池命中不等。
- `TestWaitModeTimeoutDoesNotCutHWDelay`、`TestWaitModeHWDelayStillTimesOut`：上限是 `timeout + hw_delay`；路由器不回时仍然有上限。
- `TestFlushAndCloseWaitForHWDelay`：插件的 Flush / Close 等到 hold 结束。
- `TestAsyncModeWorkerIsNotHeld`：`wait: false` 得到的延时是 0，200 条路由不会被拖成 20 秒。
- `TestParseHWDelay`、`TestHWDelayArgDecoding`：取值校验；YAML 里写裸的 `0` 能解析。

改动的原有测试：

- `TestFlightSettledOnEveryExit`（每种结束方式）各跑两遍，不带和带 `hw_delay`：成功的写入要等满，失败的不许等。
- `TestWaitModeRouteInPlaceWhenExecReturns`、`TestWaitModeNoLostWakeupUnderFailuresAndFlush`（并发压力）各跑两遍。带 `hw_delay` 的那遍多一条断言：`Exec` 返回时，它每个 IP 的 `add` 都已经返回了至少 `hw_delay`。

### 5.2 变异测试

`repro/mutate.py`，输出 `evidence/mutation-run.txt`。16 种全部被抓到：

| 变异 | 引入的缺陷 | 抓到它的 |
|---|---|---|
| 1 | 路由器确认后完全不等（还原本缺陷） | 8 个测试 |
| 2 | 确认时就标 synced，flight 还开着 | `TestHWDelayHoldsFlightAfterAdd` 等 4 个 |
| 3 | 到点不标 synced | 10 个测试 |
| 4 | `Apply` 不等 hold 就返回 | 6 个测试 |
| 5 | 上限仍是 `timeout` | `TestWaitModeTimeoutDoesNotCutHWDelay`、`TestWaitModeHWDelayStillTimesOut` |
| 6 | 失败的 `add` 也等 | `TestFlightSettledOnEveryExit` |
| 7 | hold 卡住整批，下一个 `add` 等它 | `TestHWDelayIsPerIP` |
| 8 | `set` 不等 | `TestFlightSettledOnEveryExit`、`TestHWDelayHoldsFlightAfterSet` |
| 9 | `set` 转 `add` 之后的 hold 不被 `Apply` 等 | `TestFlightSettledOnEveryExit` |
| 10 | hold 只有 `hw_delay` 的十分之一 | 8 个测试 |
| 11 | `wait: false` 也等 | `TestAsyncModeWorkerIsNotHeld` |
| 12、13 | 接受负值、接受 5 秒以上 | `TestParseHWDelay` |
| 14 | 不写 `hw_delay` 当成 0 | `TestParseHWDelay`、`TestHWDelayArgDecoding` |
| 15 | 到点时把 flight 关两次 | panic |
| 16 | hold 的条目不记 `id` | `TestHWDelayFlushInsideHold`、`TestHWDelayHoldsFlightAfterAdd` |

### 5.3 竞态与静态检查

`evidence/unit-stress.txt`（脚本 `repro/stress.sh`）：

- `gofmt -l`：无输出。`go vet ./...`：通过。`go test -race -count=1 ./...`（全仓库）：通过。
- `routeros` 包：`-race` 30 遍、正常编译 60 遍、`GOMAXPROCS=1` 和 `2` 加 `-race` 各 10 遍、`taskset -c 0` 加 `-race` 5 遍，全部通过。
- 交叉编译 linux/arm64、linux/mipsle、windows/amd64、darwin/arm64、freebsd/amd64：通过。
- `-race` 的二进制在实机上：突发中 Flush 两次并 SIGINT 退出、25 次突发、150 个单个名字，`DATA RACE` 0，panic 0（`evidence/device/life-d100-race-console.txt`、`page-d100-race.txt`、`single-d100-race.txt`）。

### 5.4 性能

**基准，两个测试二进制交替各 10 次，中位数**（`evidence/bench-summary.txt`）：

| 基准 | 修复前 | 修复后 |
|---|---|---|
| `FastHit` | 5.324 ns，0 次分配 | 5.338 ns，0 次分配 |
| `LearnSyncedHit` | 6.348 ns，0 次分配 | 6.318 ns，0 次分配 |

**整进程**（`evidence/load-summary.txt`，脚本 `repro/load_round.sh`）：每条查询转发到本机的假上游，再在 `$ros` 里池命中；32 路并发；两种二进制交替各启动 4 次，每次 3 轮 50 万条。

| | 修复前 | 修复后（默认 100 ms） |
|---|---|---|
| 吞吐中位数 | 160098 qps | 160029 qps |
| p50 / p99 | 166 / 608 µs | 165 / 607 µs |
| CPU 每千条 | 35.93 ms | 35.99 ms |

各次运行的范围互相重叠。

**未命中路径**多出来的是每个新 IP 一个定时器、一次到点时的加锁，以及设计上的 `hw_delay`。实机上新名字的 DNS 耗时正好多出 `hw_delay`，没有别的开销：

| | `hw_delay: 0` | `100ms` | `200ms` |
|---|---|---|---|
| 一次一个新名字，中位数 | 51 ms | 149 ms | 249 ms |
| 25 个同时、隔 3 秒，中位数 / 最大 | 592 / 971 ms | 693 / 1085 ms | 没测 |
| 25 个同时、连着打，中位数 / 最大 | 614 / 1060 ms | 727 / 1067 ms | 800 / 1222 ms |

`wait: false`：DNS 中位数 3.7–4.1 ms，路由在后台写完的时间也相同，修复前后没有差别。

### 5.5 实机

2026-12-13 11:39–14:33（UTC）。每一轮开始前和结束后都核对了路由器；状态不对就不启动。

**探测，放行早了的应答**（`evidence/chip-summary.txt`、`evidence/device/tool-*.txt`）：

| `hw_delay` | 一次一个新名字 | 25 个同时，隔 3 秒 | 25 个同时，连着打 |
|---|---|---|---|
| `0` | 3100 个里 3100 个 | 280 次突发里 231 次有 | 350 次里 308 次有 |
| `50ms` | 300 个里 2 个（还差最多 7 ms） | 没测 | 没测 |
| `100ms`（默认） | 1900 个里 0 个 | 200 次里 0 次 | 60 次里 1 次（两个应答各还差 12 ms） |
| `200ms` | 600 个里 0 个 | 没测 | 200 次里 0 次 |

`set` 改 gateway：`0` 时 150 个里 150 个早；`100ms` 和 `200ms` 各 150 个，0 个。

**真实站点，冷的路由池**（`evidence/real-summary.txt`）：

| 出口 | 场景 | 修复前 | `100ms`（默认） | `200ms` |
|---|---|---|---|---|
| 192.168.6.1 | 一次一个主机 | 5 轮都有失败，96 条里 45 条 | 6 轮，115 条里 0 条 | 7 轮，134 条里 0 条 |
| 192.168.6.1 | 25 个同时 | 26 轮里 7 轮有失败，650 条里 7 条 | 18 轮里 1 轮，449 条里 1 条（见 6.3） | 18 轮，450 条里 0 条 |
| 192.168.6.1 | 25 个同时，路由已在 | 8 轮，200 条里 0 条 | 没测 | 8 轮，200 条里 0 条 |
| 192.168.8.1 | 一次一个主机 | 2 轮都有失败，38 条里 13 条 | 没测 | 2 轮，38 条里 0 条 |
| 192.168.8.1 | 25 个同时 | 3 轮里 2 轮有失败，75 条里 3 条 | 没测 | 3 轮，75 条里 0 条 |

修复前一次一个主机跑一轮要 52–76 秒（每个失败顶满 8 秒超时），修复后约 18 秒。

**生命周期**（`repro/lifecycle_round.sh`，`evidence/device/life-d100-console.txt`、`life-d100-race-console.txt`）：突发进行中 `POST /flush` 两次，其中第一次时池里有 41 条在写或在 hold；返回都没有错误，之后池和路由器上都是 0 条。然后 SIGINT（普通编译那一遍当时有 38 条在写或在 hold），正常退出，清掉 41 条，路由器上 0 条。普通编译和 `-race` 编译各一遍。

**收尾状态**：默认路由仍是 `0.0.0.0/0 → 192.168.5.1`；comment `mosdns-tmp-analyze` 和 `mosdns-jyj` 的路由都是 0 条；`l3hw-settings` 和 advanced 没有动；`ipv4-shortest-hw-prefix=0`，`route-queue-size=0`。

## 6. 已知影响与遗留

### 6.1 修复带来的、预期之内的变化

- 不需要改配置，替换二进制即可，默认 `hw_delay: 100ms`。
- 新 IP 第一次解析多等 100 ms。
- `prefer_ipv4`（不是 `prefer_probe`）等参考 A 只等 500 ms；现在每个新名字的 A 多 100 ms，更容易超。配了 `routeros` 本来就该用 `prefer_probe`。

### 6.2 默认值盖不住的情况

- **连着打的突发**。新名字连续几分钟不停地成批涌入时，RouterOS 隔一阵会慢下来，这之前刚确认的几条路由晚进芯片。`hw_delay: 0` 时 350 次突发里 4 次有应答还差超过 100 ms（104–147 ms）；`100ms` 时 60 次里 1 次早放 12 ms，合起来约每 80 次 1 次。`200ms` 时 200 次里 0 次。RouterOS 里面在做什么没有查。
- **隔开的突发几乎没有余量**：280 次里最大 98 ms。
- **很大的表**。这次表最大到 12300 条。更早的串行测试里，30000 条的一批有 1 条 212 ms、5 条 107–119 ms（`notes/routeros-chip-after-add-rerun.md`）。
- `hw_delay` 按时间等，不读芯片。比它更慢的安装仍会漏。

### 6.3 真实站点里没有归到路由上的两条

- `100ms` 的冷突发 18 轮里有 1 条超时（`burst6-d100-9`，`bsupport.huawei.com`）：TCP 5 ms、TLS 17 ms 都完成了，请求发出后 8 秒没有响应头。判断是服务器慢，不是换路：同一轮里连到同一个 IP 的 `qingyun.huawei.com` 9 ms 就拿到了响应；和它同一组后端的 `consumer-res`、`consumer-img` 在这一轮和下一轮的首字节用了 0.9–4.6 秒后正常完成，而换了路的连接是完成不了的。这三个主机平时首字节就要 300 ms 以上。没有抓包，不能完全排除是一次超过 100 ms 的安装。
- `200ms` 的冷突发里有 1 条连接（`burst6-after-2`，`consumer-res.huawei.com`）TCP 6 ms 连上，TLS 用了 5026 ms 后正常完成。同一组后端，原因没有查到。
- 另有 1 次上游解析器对 `carrier.huawei.com` 回了 FORMERR（没有 A 记录，没有建连），是前几份记录里的那个上游问题。
- `192.168.8.1` 这个出口到 `metrics2`、`metrics5` 的连接常有 1–6 秒的慢握手，路由已在时也有，修复前后都有。

### 6.4 相邻的、没有处理的

- **重连后对账补加的路由不 hold**。API 离线期间学到的 IP 当时就已经应答了（没有路由可等）；重连时 `Sync` 把它们补上，这些 `add` 之后没有延时。对账期间到达的同 IP 查询会在对账结束时放行。和本缺陷不是一回事，没有改。
- **hold 期间的条目不参与淘汰**，和正在写的条目一样。`max_routes` 很小、又在 100 ms 内涌入超过上限的新 IP 时，多出来的会被丢掉并打 warning，下次查询再写。

### 6.5 验证没有覆盖到的

- 只有一台交换机、一个 RouterOS 版本。别的型号要盖住的时间可能不同，README 和 `measuring-hw-delay.md` 都写明了要自己量。
- 超过 12300 条路由的表上没有经过 mosdns 测。
- `192.168.8.1` 出口上没有跑 `100ms` 的真实站点；隔开的突发没有测 `200ms`。
- 没有做小时级的长时间运行。
- 没有用 CI 的 Go 1.26 工具链跑。
- 真实客户端（浏览器）没有实测，用的是"A 一返回就建连"的脚本，是最坏情况。

## 7. 附件

`measuring-hw-delay.md`：怎么在自己的设备上量 `hw_delay`，只讲思路。

`repro/`（都是按这个测试网络写的，网卡、地址、管理口写在里面）

- `chipcheck/`：探测工具，模式 `page`（25 个同时）、`single`、`set`、`serve`。绝大多数探测轮次是它跑的。
- `chipcheck-portable/`：它的一个改写版，网卡、地址、网关做成了参数，探测逻辑相同，输出格式不同。标签以 `tool-` 开头的 4 轮是它跑的（`tool_round.sh`）。
- `chip_round.sh`、`tool_round.sh`、`real_round.sh`、`lifecycle_round.sh`、`load_round.sh`：各种一轮。都会在开始前和结束后核对路由器，用的小工具依赖本机路径，没有收进来，通过环境变量 `ROSCHECK` 指定。交换机 API 的账号通过 `ROS_USER`、`ROS_PASS` 给。`real_round.sh` 用的完整配置带本机的域名表，没有收进来，通过 `CONFIG` 指定；相关部分和上一份记录的 `repro/config-excerpt.yaml` 相同。`load_round.sh` 用的 `dnsload` 在上一份记录的 `repro/dnsload/`。
- `seq_hosts.py`、`burst_hosts.py`、`burst_hosts_ip.py`、`waterfall.py`、`huawei_hosts.txt`：真实站点的脚本和名单。
- `analyze.py`、`real_summary.py`：汇总。`mutate.py`、`stress.sh`：5.2、5.3。
- `batches/`：7 批各自的顺序。

`evidence/`

- `chip-summary.txt`：`chipcheck` 各轮的分布。`real-summary.txt`：真实站点各类轮次的合计。
- `mutation-run.txt`、`unit-stress.txt`、`bench-before.txt`、`bench-after.txt`、`bench-summary.txt`、`load-rounds.txt`、`load-summary.txt`：5.2–5.4。
- `device/`：每一轮的输出。`answers.csv.gz` 是全部探测轮次里每个应答一行（35650 行）；`batch1.log`–`batch7.log` 是各批的控制台输出，含每轮前后的路由器状态；`life-*-console.txt` 是生命周期两轮的控制台输出。提交前最后补跑的几轮（`set-d100`、`nowait-d100`、`*-d100-race`、`load-*`）不在 batch 日志里，只有各自的输出文件。

`evidence/device/` 里标签的含义：

| 标签里的词 | 二进制 | `hw_delay` |
|---|---|---|
| `before` | 修复前，`3fc2941`，SHA-256 `56b8f636…` | 没有这个选项 |
| `d0`、`d50`、`d100`、`d200` | 修复后 | 显式写的值；`d100` 也用于"不写、默认 100 ms"的最终代码 |
| `after`、`default`、`default2` | 修复后，默认值还是 200 ms 时的代码，SHA-256 `c7419b65…` | 不写，即 200 ms |
| `tool-…-default`、`…-d100-race`、`seq6-d100`、`burst6-d100`、`load-d100`、`life-d100`、`set-d100`、`nowait-d100` | 最终提交的代码，SHA-256 `339b5561…`（`-race` 的是同一份代码加 `-race`） | 不写，即 100 ms |
| `single-d100-asdefault` | 修复后的一次早期编译，默认值当时是 100 ms | 不写，即 100 ms |
| `idle3s` | | 突发之间隔 3 秒；没有这个词的 `page` 轮次隔 0.3 秒 |
| `seq6` / `burst6`、`seq8` / `burst8` | | 真实站点，出口 `192.168.6.1` / `192.168.8.1` |
| `again` | | 同一进程里再跑一次突发，路由已在 |

三次编译之间，`pool.go` 里 hold 的逻辑相同，不同的只有默认值和 `Init` 里取值的写法。
