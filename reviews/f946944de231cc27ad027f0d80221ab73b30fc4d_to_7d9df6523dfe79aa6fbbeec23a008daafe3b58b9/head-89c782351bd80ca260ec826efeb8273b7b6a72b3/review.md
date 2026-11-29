# 事故修复归档：wait:true 对 "正在写入的 IP" 提前放行，活动连接被中途换路

这是一份实际故障的修复记录，不是代码审查。故障在真实页面上表现为首次打开卡到客户端超时（约 8 秒）。

## 追溯信息

- 缺陷存在的范围：`f946944de231cc27ad027f0d80221ab73b30fc4d^..7d9df6523dfe79aa6fbbeec23a008daafe3b58b9`。从插件第一版起就有，是原始 plan 步骤 6 定下的语义，不是后来引入的回归。
- 修复提交：`89c782351bd80ca260ec826efeb8273b7b6a72b3` — `routeros: hold wait-mode responses until every answer IP has settled`
- 修复 diff SHA-256（`git diff 7d9df65 89c7823 | sha256sum`）：`ec391246d0da657a327fb61bedf89174e8c780f79ed6c50860d2d4e57582def9`
- 调查笔记：`notes/routeros-wait-inflight.md`（仓库外，2026-11-23）
- 修复 plan：`routeros_inflight_join_35c785dd.plan.md`（仓库外）
- 严重程度：**高**。DNS 应答正确、路由最终也正确，但客户端的连接会断，且只在冷启动、多域名并发时出现，难以从日志里看出来。
- 状态：**已修复并在实机上验证**。有一项由本修复放大的副作用未关闭，见 "已知影响与遗留"。

机器可读的信息见同目录 `metadata.yaml`。复现脚本在 `repro/`，原始数据在 `evidence/`。

## 摘要

- **现象**：`wait: true` 下冷启动打开一个引用了几十个域名的页面，个别主机的 TLS 握手挂住，直到客户端套接字超时。
- **原因**：`wait: true` 只挡住 "自己发起了 add" 的那条查询。同一个 IP 上后到的查询看到路由正在写，就不产生动作、立刻应答。客户端拿着这条应答按默认路由建连，随后 `/32` 生效，把还活着的连接换到新下一跳，连接断掉。
- **修复**：等待的单位从 "查询" 改成 "IP"。池为每个正在写的 IP 登记一个完成通道，任何答案里含有该 IP 的查询都等它关闭，不论是谁在写。
- **结果**：同一台交换机、同一组 25 个域名的冷启动突发，墙钟从 8236 ms 降到 1453 ms，TLS 超时从 1 个降到 0，重传从 1 降到 0。

## 1. 现象与影响

测试页面 `https://consumer.huawei.com/cn/mobileservices/mobilecloud/` 引用了 25 个华为系域名、41 个不重复 IPv4。这些域名经 `$ros 192.168.6.1` 写 `/32`，而交换机的默认路由是 `0.0.0.0/0 → 192.168.5.1`，两者不是同一个出口。

冷启动（池里没有这些 IP）时 25 个主机并发解析并建连，2026-11-22 的结果：

| 主机 | DNS | 建连 | TLS | 重传 | 结果 |
|---|---:|---:|---|---:|---|
| metrics-dra.dt.hicloud.com | 1 ms | 70 ms | 超时 | 1 | TimeoutError |
| metrics2.data.hicloud.com | 1 ms | 235 ms | 超时 | 1 | TimeoutError |
| metrics5.data.hicloud.com | 1 ms | 231 ms | 超时 | | TimeoutError |

- 墙钟 8736 ms，由三个并行的 8 秒套接字超时决定。
- 同一轮里其余主机正常。同一进程里路由写完之后再连这三个主机，TLS 分别在 143、353、540 ms 完成，重传 0。
- 不经过 mosdns、全程不写 `/32` 时，这三个主机也都能完成 TLS。所以不是 "默认路由不可达"，也不是 "目标路由不可达"，而是连接建立之后路径变了。

影响面：

- 只出现在 `wait: true`（默认值）。`wait: false` 下每条查询本来就不等路由，问题更普遍，不在本记录范围。
- 只出现在该 IP 第一次被学到的那一小段时间里。池命中（`FastHit`）之后不再写路由，问题不再出现。
- 只有握手耗时跨过了 `/32` 生效时刻的连接会断。近处的服务器几毫秒握完，赶在换路之前；远处的服务器（这里 TLS 要 140–540 ms）正好撞上。所以现象是 "个别主机、偶尔、首次打开"，很像网络抖动。

## 2. Root cause

### 2.1 触发链

以 `94.74.88.100` 为例。`metrics-dra.dt.dbankcloud.com` 和 `metrics-dra.dt.hicloud.com` 都解析到它。日志时间为 UTC，原始行在 `evidence/2026-11-22-before-ros-cost.log`。

| 时刻 | 事件 |
|---|---|
| 18:37:55.644 前后 | 四条 A 查询先后到达 `$ros`：两个域名各有客户端的 A 和 `prefer_ipv4` 的参考 A |
| 同一毫秒 | 其中一条（dbankcloud）发现池里没有这个 IP，建条目、置为 `stateInflight`、发出 `AddRoute`，开始等待 |
| 同一毫秒 | 另外三条看到条目已是 `stateInflight`，不产生动作，分别在 2.4 µs、681 ns、3.2 µs 后返回 |
| +1 ms | 客户端收到 hicloud 的 A 应答，从 LAN 口发起 TCP |
| +70 ms | 三次握手完成。此时交换机上没有这条 `/32`，报文走默认路由 `192.168.5.1` |
| +70 ms 起 | TLS 握手进行中 |
| +388 ms | `AddRoute` 返回，`/32 → 192.168.6.1` 生效。这条 TCP 流的后续报文改走 `192.168.6.1` |
| 之后 | 换了出口，流断掉，TLS 再没有进展 |
| +8 s | 客户端套接字超时 |

握手是成功的。断的是已经建立的连接。

### 2.2 代码位置

以下是修复前（`7d9df65`）的代码。

`Learn` 里，同一个网关、条目已经在写，不加动作，也不留下任何可以等待的东西：

```go
// plugin/executable/routeros/pool.go
		case e.gw == gi:
			// Same gateway. Inflight: someone else is adding, nothing to do.
			// Offline (a previous add/set failed on transport, or learned while
			// disconnected): retry now if the API is back.
			e.ref.Store(true)
			if e.state == stateOffline && p.be.Connected() {
				e.state = stateInflight
				acts = append(acts, p.retryAction(e))
			}
		case e.state == stateInflight:
			// 网关不同但也在写：只打 warning
```

没有动作时 `beginLearn` 返回 `active=false`：

```go
// plugin/executable/routeros/pool.go
func (p *pool) beginLearn(ips []netip.Addr, gi uint8) (acts []action, removeIDs []uint32, active bool) {
	p.opMu.RLock()
	acts, removeIDs = p.Learn(ips, gi)
	if len(acts) == 0 && len(removeIDs) == 0 {
		p.opMu.RUnlock()
		return acts, removeIDs, false
	}
	return acts, removeIDs, true
}
```

`exec` 在进入等待之前就返回了，下面的 `select` 才是 `wait: true` 的阻塞，后到的查询到不了：

```go
// plugin/executable/routeros/routeros.go
	acts, removeIDs, active := r.pool.beginLearn(ips, gw)
	if !active {
		r.lifeMu.RUnlock()
		return nil
	}
	// ... 起 goroutine 跑 Apply，select 等 done 或 timeout
```

根本原因是等待被绑在了 "这条查询有没有发起动作" 上。而客户端需要的保证是 "拿到应答时，应答里的每个 IP 的路由都已经写完"，这和动作是谁发起的无关。

### 2.3 同一个 IP 上为什么会有两条查询

两个来源，都很常见：

1. **`prefer_ipv4`**。客户端同时发 A 和 AAAA。`prefer_ipv4` 收到 AAAA、还不知道这个名字有没有 A 时，会复制一条 Qtype=A 的参考查询，和客户端自己的 A 并行走完后面的 sequence。于是同一个名字就有两条 A 走进 `$ros`。
2. **多个域名共用 IP**。这次的 25 个域名里，`94.74.88.100` 被 2 个域名共用，另有 4 个 IP 被 5 个域名共用。

谁成为 owner 是竞争的结果。客户端自己的那条 A 没抢到 owner，就会被提前放行。

### 2.4 为什么写路由要这么久

`Apply` 对每个 IP 调一次 API，RouterOS 串行提交配置，约 21 ms 一条、55 条每秒。41 个 IP 并发排队，最后一条在约 0.8 秒后才写完。排队本身是固有成本，不是缺陷；缺陷是这段时间里有应答被放了出去。

### 2.5 为什么之前没有发现

- 这是原始 plan 写明的语义："pending 条目在回复到达前对其他同 IP 请求表现为'已有人在加，直接返回'"。两轮代码审查都是对照 plan 审的，实现和 plan 一致。
- 原有的单元测试 `TestInflightDedup` 断言的正是 "inflight 时第二次 Learn 不产生动作"，把这个行为当作正确的去重。
- 之前的实机测试用单个域名或近处的服务器。单个域名在握手很快时不会撞上换路（见 2.6）。

### 2.6 排除掉的解释

- **"提前放行就一定握手失败"**：不成立。`developer.huawei.com` 冷查询被提前放行后，建连 5.8 ms，重传 0，请求在路由写完前就结束了。要出问题，连接得活过写路由的那一段。
- **"默认路由到不了这些 IP"**：不成立。不经过 mosdns 时三个主机都能完成 TLS。
- **"8 秒是 DNS 排队"**：不成立。DNS 最慢的一条是 797 ms。8 秒是套接字超时。
- **改用 `wait: false`**：不是修复方向。它让每条查询都提前放行。

## 3. 复现

### 3.1 条件

缺一不可：

- `wait: true`。
- `$ros` 写入的网关不是路由器的默认路由，这样 `/32` 生效会改变已有连接的路径。
- 池是冷的：目标 IP 不在池里。同一进程第二次跑不会复现。
- 同一个 IP 上有两条查询同时到达 `$ros`：配置里有 `prefer_ipv4`，或者多个域名共用 IP。
- 目标服务器够远，握手耗时跨得过路由写入的时间。只有一个域名时路由约 21 ms 就写完，很难撞上；多个域名并发把写入拖到几百毫秒，才容易撞上。

### 3.2 环境

- 交换机：CRS504-4XQ，RouterOS 7.23.8（README 实测数据一节记录的型号，本次没有重新读取）。API `192.168.88.1:8728`，管理链路走独立网口。
- 默认路由 `0.0.0.0/0 → 192.168.5.1`；`$ros` 的网关 `192.168.6.1`。
- 测试机的测试流量绑定在 LAN 口上（`SO_BINDTODEVICE`），发往 `127.0.0.1:5353` 的 DNS 不绑。
- 路由 comment 用 `mosdns-tmp-analyze`，`on_exit: clean`，用 SIGINT 退出。
- 配置的相关部分见 `repro/config-excerpt.yaml`。完整配置依赖仓库外的域名列表，没有收进来。

### 3.3 步骤

```bash
# 1. 在修复前的提交上加临时日志并编译（只为看清是哪条查询被放行，不改行为）
git checkout 7d9df65
git apply reviews/<本目录>/repro/instrumentation-before-7d9df65.patch
go build -o /tmp/mosdns-before .

# 2. 确认路由器上测试 comment 的路由数为 0，然后冷启动
/tmp/mosdns-before start -c <配置> > /tmp/mosdns-before.log 2>&1 &
#    等日志出现 "all plugins are loaded"

# 3. 25 个主机并发：同时发 A 和 AAAA，A 一返回就从 LAN 口连 443、做 TLS、读响应头
python3 -u reviews/<本目录>/repro/burst_hosts.py

# 4. SIGINT 退出，确认默认路由没变、测试 comment 的路由数回到 0
```

`burst_hosts.py` 读同目录的 `huawei_hosts.txt`，用 `waterfall.py` 里的函数。`waterfall.py` 里写死了 LAN 口的名字（`DEV`）和 8 秒套接字超时，换环境要改。

2026-11-22 那次用的临时日志在 `exec` 的四个出口各打一行 `ros-cost`（`fast-hit`、`released-inflight`、`waited`、`wait-timeout`），补丁本身没有保留，产生的日志在 `evidence/2026-11-22-before-ros-cost.log`。`instrumentation-before-7d9df65.patch` 是 2026-11-29 对照用的，只在 `prefer_ipv4` 的超时分支打一行 `ref-timeout`。

### 3.4 预期看到的

- `burst_hosts.py` 的输出里 DNS 一列分成两截：0–2 ms（被提前放行）和几百毫秒（自己是 owner）。
- DNS 为 0–2 ms 且服务器较远的主机，TLS 一列出现超时，`ERR TimeoutError`，墙钟约 8 秒。
- 哪几个主机超时每次不同，取决于客户端的 A 有没有抢到 owner。

### 3.5 修复前的两次实测

| | 2026-11-22 | 2026-11-29 |
|---|---|---|
| 墙钟 | 8736 ms | 8236 ms |
| TLS 超时的主机 | metrics-dra.dt.hicloud.com、metrics2.data.hicloud.com、metrics5.data.hicloud.com | metrics-dra.dt.hicloud.com |
| `$ros` 调用 | 29 条提前放行，19 条等待 | 未打 `ros-cost` |
| 原始数据 | `evidence/2026-11-22-before-ros-cost.log` | `evidence/2026-11-29-before-burst.txt` |

2026-11-29 那次 `metrics2` 和 `metrics5` 的客户端查询正好抢到了 owner（DNS 608 ms 和 382 ms），所以没有超时；`metrics-dra.dt.hicloud.com` 的 DNS 是 1 ms，超时。这印证了 2.3 说的竞争。

## 4. 修复

### 4.1 设计

等待和通知的单位是 IP。这和交换机的实际行为一致：路由是按 IP 一条一条写入、一条一条生效的。

- 池里加 `flights map[uint32]chan struct{}`：每个由 `Learn` 发起、还没落定的 add/set 对应一个完成通道。
- `learn` 把 "这条答案要等的全部通道" 交给调用方：自己新发起的写，加上别的查询正在写的。
- `Apply` 在每条路由落定时关闭它的通道，不等整批结束。
- `exec` 在 `wait: true` 下等所有通道关闭，仍以 `timeout` 为上限。owner 和后到的查询走同一段代码。

### 4.2 必须成立的不变量

- **登记和状态在同一个临界区里变**。条目置为 `stateInflight` 和登记通道在同一次 `mu.Lock` 里；条目离开 `stateInflight` 和摘登记、关通道也在同一次 `mu.Lock` 里。所以一条查询在 `mu` 下看到 `stateInflight`，就一定能拿到一个之后必然被关闭的通道。
- **通知用 `close`**。关闭是通道上的永久状态。等待者不论是已经挂起、正在挂起还是还没开始等，都不会错过。
- **每个出口都落定**。add 成功、被 trap 拒绝、transport 失败转 offline、条目被 Flush 摘掉；set 的对应情况。set 发现路由被删、转去重新 add 时，通道交给那次 add，由它在真正落定时关闭。
- **等待不持锁**。等待的查询不持 `lifeMu`、`opMu`，不计入 `opsWG`。Flush 和 Close 只等 owner 的 `Apply`，而 `Apply` 会关掉所有通道。两个 owner 互等对方的 IP 也不会死锁，因为 `Apply` 在独立的 goroutine 里，不等任何通道。

### 4.3 代码改动

`plugin/executable/routeros/pool.go`

- `pool.flights`、`action.done`。
- `Learn` 拆出 `learn(ips, gi, waits *[]chan struct{})`。`waits` 用出参而不是第三个返回值，是因为多一个返回值让 `BenchmarkLearnSyncedHit` 稳定慢 0.55 ns；`Learn` 和 `wait: false` 传 nil。
- `startFlightLocked`：四处把条目置为 `stateInflight` 的地方统一走它，建通道、登记、记进 `action.done`。
- `joinFlightLocked`：条目已在写时把它的通道交出去，同网关和不同网关两种情况都交。没有登记通道的 inflight 条目（`Sync` 自己的写，生产上 `Learn` 碰不到）跳过，因为从 nil 通道接收会永远阻塞。
- `settleLocked`：摘登记、关通道。摘登记前比较通道是不是自己的，防止 Flush 之后同 IP 新建的条目被误摘。`close` 做成幂等，全程在 `mu` 下。
- `Apply`：add 和 set 两个分支在回写状态的临界区末尾调用 `settleLocked`。

`plugin/executable/routeros/routeros.go`

- `wait: true` 分支：有动作就起 `Apply` goroutine，有通道就等，一个定时器。去掉了原来整批的 `done` 通道。
- 倒序等待。`Apply` 按答案顺序写，最后一个 IP 通常最晚落定，先等它，醒来时其余通道一般都已关闭。顺序不影响正确性，只影响挂起次数。
- `wait: false` 分支只是多传一个 nil。

同一个提交里的其他改动：

- `README.md`：`wait` 一节说明等待的单位是 IP，以及和 `prefer_ipv4` 一起用时的影响。
- `plugin/executable/dual_selector/dual_selector.go`：在 `referenceWaitTimeout` 上加了 10 行注释，不改行为。

### 4.4 行为变化

- 后到的查询命中正在写的 IP 时，等到它落定才应答。这是本次修复。
- owner 在自己最后一个 IP 落定时应答，不再等整批 `Apply` 返回。两者只在触发 `max_routes` 淘汰时不同：以前要等批量 remove 返回，现在不等。被淘汰的是别的 IP 的路由，和这条应答无关。Flush 和 Close 仍然等整批。
- 只依赖别人那一批里部分 IP 的查询，在这几个 IP 落定时就应答，不等那一批写完。

### 4.5 没有改的

- `FastHit` 热路径：一行未动，`dynEntry` 没有加字段。
- `wait: false` 的行为。
- 等待超过 `timeout` 时照常应答。
- API 离线时学到的 IP 立即应答，重连对账时补写。

## 5. 验证

### 5.1 新增和修改的测试

`pool_test.go`

- `TestInflightDedup`（修改）：原来只断言 "不产生动作"，现在还断言后到的两次 `learn` 各拿到 owner 的通道，`Apply` 之后通道关闭、登记清空。
- `TestFlightSettledOnEveryExit`：11 个出口各一个子测试，每个都断言通道被关闭、登记清空、条目不再是 inflight。
- `TestFlightStaysOpenAcrossSetReadd`：set 转 re-add 期间通道保持打开、仍可被加入，re-add 落定后才关闭。
- `TestLateOrphanKeepsNewFlight`：Flush 之后同 IP 新建条目，晚到的旧 `Apply` 不影响新条目的通道。
- `TestLearnWaitsCoverOwnAndJoinedIPs`：混合答案同时拿到自己的和别人的通道；已同步的 IP 不等；同一答案里 IP 重复只发一次 add。
- `TestLearnSkipsInflightWithoutFlight`：不会交出 nil 通道。
- `TestFlightPerIPNotification`：后端逐条放行，第一个 IP 落定时只关它的通道。

`routeros_test.go`

- `TestWaitModeJoinsInflightAdd`：**本缺陷的回归测试**。owner 卡在 `AddRoute`，第二条同 IP 的查询 20 ms 内不得返回；放行后两者都返回，只有一次 add。
- `TestWaitModePartialOverlapReleasesEarly`：只要第一个 IP 的查询在它落定时返回，要两个 IP 的查询和 owner 继续等。
- `TestWaitModeOwnerDoesNotWaitForEvictionRemove`：owner 在 add 落定后返回，Close 仍等淘汰的 remove。
- `TestWaitModeJoinTimesOut`：后到的查询按 `timeout` 返回，不产生第二次 add。
- `TestAsyncModeDoesNotWaitForInflight`：`wait: false` 命中在写的 IP 仍立即返回。
- `TestFlushAndCloseWithOwnerAndJoinerBlocked`：owner 和等待者都阻塞时 Flush、Close 不死锁。
- `TestWaitModeRouteInPlaceWhenExecReturns`：16 个 goroutine 各 300 轮，答案互相重叠、顺序不同、抢同一批地址。每次 `Exec` 返回后立即断言它答案里的每个 IP 都已同步。这是修复要保证的性质本身。
- `TestWaitModeNoLostWakeupUnderFailuresAndFlush`：同样的竞争，同时让 add/set 随机以 trap、transport、not-found 失败，两个网关互相 replace，穿插 Flush，池上限调小触发淘汰。断言没有任何查询等到超时，结束后没有残留的登记。

### 5.2 变异测试

为了确认这些测试真的能抓住问题，在 `89c7823` 的 `pool.go` 上逐个人为引入缺陷，各跑 3 遍 `go test -race`。脚本是 `repro/mutate.py`。

| 变异 | 引入的缺陷 | 失败的测试 |
|---|---|---|
| A | 还原原始缺陷：看到 IP 在写时不交出通道 | `TestWaitModeJoinsInflightAdd` 等 10 个 |
| B | 通道在条目离开 inflight 之前的另一个临界区里关闭 | `TestWaitModeRouteInPlaceWhenExecReturns` |
| C | 被 Flush 摘掉的 add 不关通道 | `TestFlightSettledOnEveryExit`、`TestLateOrphanKeepsNewFlight` |
| D | set 转 re-add 时提前关通道 | `TestFlightStaysOpenAcrossSetReadd` |
| E | 被 Flush 摘掉的 set 不关通道 | `TestFlightSettledOnEveryExit` |

五种变异每一遍都被抓到，没有漏过的。变异 B 只有并发性质测试能抓到，说明它不是摆设。

### 5.3 竞态与静态检查

- `go test -race -count=50 ./plugin/executable/routeros/`：通过。
- `go test -race ./plugin/executable/dual_selector/ ./plugin/executable/sequence/...`：通过。
- `go vet ./plugin/executable/routeros/ ./plugin/executable/dual_selector/`：无输出。
- `go build ./...`：通过。
- 没有跑全仓库的 `go test -race ./...` 和 `go vet ./...`。

### 5.4 性能

`go test -run '^$' -bench 'BenchmarkFastHit|BenchmarkLearnSyncedHit' -benchmem -count=10 ./plugin/executable/routeros/`，AMD Ryzen 7 7840HS，各 10 次。原始输出在 `evidence/bench-before-7d9df65.txt` 和 `evidence/bench-after-89c7823.txt`。

| benchmark | 修复前中位数（范围） | 修复后中位数（范围） | allocs/op |
|---|---|---|---|
| `BenchmarkFastHit` | 5.383 ns（5.372–5.505） | 5.393 ns（5.374–5.478） | 0 → 0 |
| `BenchmarkLearnSyncedHit` | 6.489 ns（6.392–6.561） | 6.460 ns（6.388–6.502） | 0 → 0 |

两者都在测量波动内。miss 路径上每个新 IP 多一次通道分配和两次 map 操作，相对约 21 ms 的 API 往返可以忽略，没有单独测。

### 5.5 实机验证

2026-11-29，同一台交换机、同一份配置、同一组主机，先跑修复后，再跑修复前，都是冷池。修复后的二进制是 `89c7823` 的源码加 `repro/instrumentation-after-89c7823.patch`（临时日志，不改行为）。

| | 修复前 `7d9df65` | 修复后 `89c7823` |
|---|---|---|
| 墙钟 | 8236 ms | 1453 ms |
| TLS 超时 | 1 | 0 |
| 重传 | 1 | 0 |
| DNS 中位数 / 最大 | 382 / 735 ms | 614 / 781 ms |
| DNS 为 0–2 ms 的主机（被提前放行） | 9 | 0 |

原始输出：`evidence/2026-11-29-before-burst.txt`、`evidence/2026-11-29-after-burst.txt`。

修复后的墙钟 1453 ms 不是 DNS 排队造成的。最慢的主机是 `metrics5.data.hicloud.com`：DNS 398 ms，之后建连 259 ms、TLS 525 ms、等响应头 262 ms，是到远端服务器的 4 个往返。同一进程再跑一次（路由已在，DNS 0–2 ms），它仍要 266 + 537 + 270 = 1073 ms（`evidence/2026-11-29-after-warm-burst-tail.txt`）。

按 IP 对齐的检查（`repro/check_alignment.py evidence/2026-11-29-after-ros.log`）：

- 50 条 `$ros` 调用：19 条 `waited`（自己是 owner），31 条 `joined`（只等别人）。没有 `noop`，没有 `wait-timeout`。
- 41 个 IP 全部落定为 synced。
- 每条 `waited` / `joined` 的放行时刻都不早于它答案里每个 IP 的落定时刻：**0 条违反**。
- 共用 4 个 IP 的 5 个域名（`consumer.huawei.com` 等）这次的 owner 是 `consumer-img.huawei.com`，其余 9 条查询全部是 `joined`，和 owner 在同一毫秒放行。修复前的对照里，这组域名除 owner（`bsupport.huawei.com`，730 ms）外 DNS 都是 1 ms。

收尾状态，两次运行之后各核对一次：

- 默认路由仍是 `0.0.0.0/0 → 192.168.5.1`。
- comment `mosdns-tmp-analyze` 的路由数为 0，comment `mosdns-jyj` 的路由数为 0。
- 临时日志不在提交里：`89c7823` 的源码里没有 `ros-cost`、`ros-settle`、`ref-timeout`。

## 6. 已知影响与遗留

### 6.1 修复带来的、预期之内的变化

- **共用 IP 的域名首次解析变慢**。以前被提前放行的查询（DNS 约 1 ms）现在要等路由写完。这次 DNS 中位数从 382 ms 升到 614 ms。这是修复的本意：那 1 ms 的应答正是故障的来源。
- 只影响冷启动、该 IP 第一次被学到的时候。池命中和 cache 命中仍是 0–2 ms。

### 6.2 未关闭：`prefer_ipv4` 放行 AAAA 的情况变多

`prefer_ipv4` 等参考 A 最多 500 ms，超时就把 AAAA 应答原样放行。参考 A 要走完整条 sequence，包括在 `$ros` 里等路由。

| | 修复前 | 修复后 |
|---|---|---|
| 25 个名字里 AAAA 被超时放行的 | 2 | 19（其中 16 个的应答里有记录） |

- 修复前，参考 A 没抢到 owner 时微秒级返回，AAAA 被正常屏蔽；只有抢到 owner 且超过 500 ms 时才放行。
- 修复后，参考 A 一定等到路由落定。并发 owner 的 add 在 RouterOS 上交替提交，大多数名字的最后一个 IP 都落在 500 ms 之后。
- 后果取决于客户端有没有 IPv6。有的话，客户端约 500 ms 时拿到 AAAA 而 A 还没回来，会走 IPv6，绕开本插件写的路由。没有的话，只是这些名字的 AAAA 应答晚约 500 ms。测试机没有全局 IPv6 地址，这次的墙钟和 TLS 结果不受它影响。
- 只影响每个名字的第一次冷查询。
- 原始数据：`evidence/2026-11-29-before-ref-timeout.log`、`evidence/2026-11-29-after-ros.log` 里的 `ref-timeout` 行。

这是 `prefer_ipv4` 把 "有没有 A" 的判断绑在了 "sequence 走完" 上造成的，本修复只是让它每次都发生。由后续单独的修复处理，另行归档。

### 6.3 本次没有处理的

- 等待超过 `timeout`（默认 2 s）时应答照常放出，那一部分查询仍会遇到 "先连上、后换路"。`timeout` 目前同时是拨号超时、单条命令超时和等待上限。
- owner 的写入失败后，等它的查询直接应答，不重试。之后别的查询重试成功时，仍可能给活动连接换路。
- API 离线期间学到的 IP 立即应答，重连对账补写时同理。

### 6.4 验证没有覆盖到的

- 真实的 API 断线重连发生在有查询等待的时候。单元测试用假后端覆盖了 transport 失败和 Flush，没有在实机上断过线。
- 排队超过 `timeout` 的大突发。
- 触发 `max_routes` 淘汰的实机场景，只有单元测试。

## 7. 附件

`repro/`

- `burst_hosts.py`、`waterfall.py`、`huawei_hosts.txt`：冷启动突发脚本和主机名单。
- `config-excerpt.yaml`：所用配置里和本缺陷有关的部分。
- `instrumentation-before-7d9df65.patch`、`instrumentation-after-89c7823.patch`：两个版本上用的临时日志。
- `check_alignment.py`：按 IP 核对放行时刻和落定时刻。
- `mutate.py`：变异测试。

`evidence/`

- `2026-11-22-before-ros-cost.log`：首次复现时 `$ros` 各出口的日志，48 行。
- `2026-11-29-before-burst.txt`、`2026-11-29-before-ref-timeout.log`：修复前的对照。
- `2026-11-29-after-burst.txt`、`2026-11-29-after-warm-burst-tail.txt`、`2026-11-29-after-ros.log`：修复后。
- `bench-before-7d9df65.txt`、`bench-after-89c7823.txt`：benchmark 原始输出。
