# 事故修复归档：上游连接丢掉早到的应答，UDP 查询 1 秒后才靠重发返回，AAAA 被放行

这是一份实际问题的修复记录，不是代码审查。问题表现为：`prefer_probe`（或 `prefer_ipv4`）补发的参考 A 偶尔整 1.00 秒才返回，默认 500 ms 的等待已经到点，AAAA 应答被原样交给客户端。上一份记录把它列为未解决、原因不明。原因在 mosdns 上游代码的连接层，和 `prefer_probe`、`routeros` 都无关。

## 追溯信息

- 缺陷存在的范围：`f946944de231cc27ad027f0d80221ab73b30fc4d^..e17523868dcff10bfcab810800f21743ca946b3c`，即本仓库的全部历史。缺陷是从上游带来的：上游提交 `0f784a80f1b46f61e1a30c620eb5cf22047c6922`（2023-10-27，`transport: don't reuse resChan, fixed a race condition`）引入，上游 main 分支在 2026-12-05 仍然如此（`pkg/upstream/transport/conn_traditional.go` 与本仓库修复前逐字节相同）。
- 修复提交：`8f977c7599cda6b5f8c04cee3b12d6edbdbf715a` — `transport: keep a reply that arrives before exchange waits for it`
- 修复 diff SHA-256（`git diff e175238 8f977c7 | sha256sum`）：`1d4c7cb10186cc81e48d0d8a90b5c2e4c0497996c92873a25221773a8d33907c`
- 上一份记录：[`head-d6618c5`](../../f946944de231cc27ad027f0d80221ab73b30fc4d_to_bf523a3516108aefd851dd5d62ff32c0775eb934/head-d6618c568059b95937fd7c605d79751fd5ecb5be/review.md) 的 6.2 把本问题记为"未解决，原因未查明"。本记录关闭那一项。它的 6.3（上游解析器偶发 FORMERR）是另一件事，仍然没有处理。
- 调查笔记（仓库外）：`notes/prefer-probe-reference-a-resend.md`（问题）、`notes/prefer-probe-reference-a-resend-reply.md`（查明原因）
- 严重程度：**中；客户端有 IPv6 时为高**。和上一份记录的问题后果相同：放出去的 AAAA 让客户端走一条不受本仓库路由控制的路径，并按 sequence 里抬高后的 TTL 缓存。此外它不限于 AAAA：任何经 UDP 上游转发的查询都可能慢 1 秒，经 TCP/DoT pipeline 转发的查询可能得不到应答。
- 状态：**已修复**。不需要改配置。遗留见第 6 节。

机器可读的信息见同目录 `metadata.yaml`。复现脚本在 `repro/`，原始数据在 `evidence/`。

## 摘要

- **现象**：某条 UDP 上游查询的应答明明回来了，mosdns 却在整 1.00 秒后才把结果交出去。这条查询是参考 A 时，AAAA 等满 500 ms 后被放行。
- **原因**：`TraditionalDnsConn`（UDP、TCP、DoT 上游共用）的读循环用"无缓冲 channel 加非阻塞发送"把应答交给等待的查询。查询把包写出去之后还要执行几步才开始接收，应答在这之间被读循环处理就被丢掉。UDP 查询 1 秒后重发，第二个应答才交得到。
- **修复**：读循环把应答存进队列里这条查询的条目，再往一个容量为 1 的 channel 放一个通知。读循环不等查询，查询什么时候开始接收都拿得到。
- **结果**：强制出现"应答先到"的顺序时，修复前每条查询都丢第一个应答，修复后一条不丢；实机上同样条件下带记录放行的 AAAA 从每轮 6 个降到 0。上游在本机时（正常编译也会自然撞上），480 万条转发查询里耗时不小于 1 秒的从 4273 条降到 0。
- **性能**：两个版本做相同的事时，每条查询的分配次数和字节数不变，基准、吞吐、CPU 都没有可测的差别。
- **遗留**：上游的包真的丢了时仍要等 1 秒的重发（这是重发本来的用途）。验证过程中在实机上看到冷突发后建连偶发失败，修复前后的二进制都有，是 `wait: true` 一侧的另一个问题，没有处理（6.3）。

## 1. 现象与影响

### 1.1 最初看到的

上一份记录验证 `prefer_probe` 时，22 次冷启动突发（25 个名字同时首次解析 A 和 AAAA）里有 2 次出现：

| 名字 | 客户端的 A | 参考 A | AAAA |
|---|---|---|---|
| `bsupport.huawei.com` | 1.001 s | 1.002 s | 559.7 ms 后放行，没有 AAAA 记录 |
| `consumer-res.huawei.com` | 1.002 s | 1.003 s | 609.0 ms 后放行，没有 AAAA 记录 |
| `id1.cloud.huawei.com` | 380 ms（正常） | 1.002 s | 504.9 ms 后放行，**带 1 条 AAAA 记录** |

两次都在 `go build -race` 的二进制上（它共跑 3 次），正常编译 19 次里 0 次。原始数据在上一份记录的 `evidence/race-build-burst_dns-{1-resend,3-resend-leak}.txt`。

### 1.2 实际的影响面

缺陷在连接层，所以不只是 AAAA：

- **UDP 上游**：被丢应答的那条查询慢整 1 秒（丢两次是 2 秒）。它是参考 A 时，AAAA 被放行；它是普通查询时，客户端等 1 秒。
- **TCP、DoT 上游（开 pipeline 时）**：没有重发。被丢应答的那条查询等到 mosdns 的 5 秒期限，客户端收到 SERVFAIL 或自己先超时。
- **什么时候撞上**：应答回来得比"写包之后的那几步"快。上游越近、进程越慢越容易出现。
  - 上游在几毫秒之外（本仓库的实际部署）：需要查询的 goroutine 正好在那几步上被耽搁几毫秒。少见，冷启动的突发里出现过。
  - 上游在本机或同一台机器上：正常编译的二进制持续撞上。32 路并发转发到本机上游，每一千条里约 0.9 条慢 1 秒（3.5）。
- 影响到的每条查询只此一次，连接保持打开，不留痕迹，日志里没有任何报错。

## 2. Root cause

### 2.1 触发链

以一条 UDP 上游查询为例，修复前的代码：

| 步骤 | 查询的 goroutine（`exchange`） | 读循环的 goroutine（`readLoop`） |
|---|---|---|
| 1 | `addQueueC`：分配 qid，把一个**无缓冲** channel 登记到队列 | |
| 2 | `writeQuery`：把包写出去。UDP 的 `Write` 把数据报交给内核就返回 | |
| 3 | `SetReadDeadline`（条件满足时）、`time.NewTicker(time.Second)` | 应答到达，`readResp` 读到它 |
| 4 | （还没有执行到 `select`） | 按 qid 找到 channel，`select { case resChan <- r: default: pool.ReleaseBuf(r) }`。没有人在接收，走 `default`，**应答被释放** |
| 5 | 进入 `select`，等 `respChan`。没有东西会来 | |
| 6 | 1 秒后 `resend` 到期，把同一条查询再写一次 | |
| 7 | | 第二个应答到达。这时查询停在 `select` 上，发送成功 |
| 8 | 返回。总耗时 1.00x 秒 | |

TCP/DoT 走同一段代码，只是没有第 6 步，查询一直等到 ctx 结束。

### 2.2 代码位置

修复前的 `pkg/upstream/transport/conn_traditional.go`：

```go
func (dc *TraditionalDnsConn) addQueueC() (qid uint16, c chan *[]byte) {
	c = make(chan *[]byte)                    // 无缓冲
```

```go
		resChan := dc.getQueueC(rid)
		if resChan != nil {
			select {
			case resChan <- r: // resChan has buffer      <- 注释说有缓冲，实际没有
			default:
				pool.ReleaseBuf(r)
			}
```

```go
	err := dc.writeQuery(q, assignedQid)
	// ...
	if dc.waitingResp.CompareAndSwap(false, true) {
		dc.c.SetReadDeadline(time.Now().Add(waitingReplyTimeout))
	}
	var resend <-chan time.Time
	if !dc.isTcp {
		ticker := time.NewTicker(time.Second)
		resend = ticker.C
		defer ticker.Stop()
	}
wait:
	select {                                  // 到这里才开始接收
```

### 2.3 缺陷的来历

上游在 `0f784a8` 之前，这个 channel 取自一个 `sync.Pool`，池里的 channel 是 `make(chan *[]byte, 1)`，有缓冲。那个提交为了修"复用 channel 导致的竞态"把池去掉，改成每条查询 `make(chan *[]byte)`，缓冲在这一步丢了，发送处的注释没有改。同一个包里的 `reuse.go`、`conn_quic.go` 和 `doh`、`bootstrap` 都是容量为 1 的结果 channel，只有这里不是。

### 2.4 为什么只在 `-race` 二进制上见过

窗口是第 2 步到第 5 步之间。正常编译时这段是几十微秒；真实上游的应答多数在 1–5 ms，最快的不到 1 ms（`evidence/device/d3*-query-summary.log` 里 AAAA 查询的耗时），赶不进去，除非查询的 goroutine 恰好在这里被调度器、GC 或缺页耽搁。`-race` 的二进制执行慢 5–10 倍，冷启动的第一批查询又最慢，更容易被耽搁。这解释了"3 次里 2 次对 19 次里 0 次"。

它也解释了上一份记录里直连上游的探测为什么复现不了：探测脚本的应答留在内核的套接字缓冲区里，不存在"用户态已经读到又丢掉"这一步。竞态检测器也报不出来：channel 的收发本身是同步的，没有数据竞争。

### 2.5 为什么之前没有发现

- 是上游代码，本仓库的审查范围一直是 `routeros` 和 `prefer_probe`。
- 上游的测试用的假连接给每个应答加了 0–20 ms 的随机延迟（`dummyEchoNetConn`），应答永远比查询晚到。
- 没有 AAAA 首选逻辑时，它只表现为某条查询偶尔慢 1 秒，容易被当成网络抖动。`prefer_probe` 的 500 ms 超时把它变成了可见的错误结果。

### 2.6 排除掉的解释

上一份记录列了三种可能：mosdns 丢了应答、上游没回、路径上丢了。

- **上游没回、路径上丢了**：不成立。用假连接让应答必然在查询开始接收之前被处理（3.2），不经过任何网络，修复前每条查询都失败。实机上强制同样的顺序（3.4），真实上游、真实路径，修复前 150 条 A 有 146 条慢 1 秒，修复后 0 条；剩下那 4 条是上游应答比强制的 20 ms 还慢的两个名字，本来就不在窗口里。
- **`conn_lazy_dial.go` 里那处注释过的竞态**：不是它。那一处会让早期查询直接失败，不会变成"1 秒后 NOERROR"。
- **和 FORMERR 是同一件事**：不是。FORMERR 是上游解析器自己回的 rcode 1，约 5 ms 就到；这里最终拿到的是 NOERROR，慢在整 1 秒。mosdns 的代码里没有生成 FORMERR 的地方。

## 3. 复现

### 3.1 条件

只有一条：**读循环处理完应答时，查询还没有开始接收**。下面四种办法由确定到自然。前三种不需要交换机。

### 3.2 确定性复现：单元测试

`Test_dnsConn_replyBeforeExchangeWaits` 用一个假连接 `handoffConn`：写进去的东西原样作为应答读出来，而且 `Write` 要等读循环把应答读走、处理完、回来读下一个之后才返回。这样"应答先被处理"在每次交换里都发生，不依赖时序。

修复后的测试文件放到修复前的代码上（去掉 `Test_dnsConn_queue`，它调用的函数修复后才有）：

```bash
git worktree add /tmp/mosdns-before e175238 && cd /tmp/mosdns-before
git show 8f977c7:pkg/upstream/transport/conn_traditional_test.go > pkg/upstream/transport/conn_traditional_test.go
# 删掉其中的 Test_dnsConn_queue 整个函数，然后：
go test -count=1 -v -run 'Test_dnsConn_replyBeforeExchangeWaits|Test_dnsConn_udpFastReply' ./pkg/upstream/transport/
```

预期（`evidence/unit-before.txt`）：四个子测试 `udp`、`tcp`、`udp answered twice`、`tcp answered twice` 都在第 1 条查询上以 `context deadline exceeded` 失败，各 1.50 秒（测试给每条查询 1.5 秒）。

### 3.3 真实套接字：回环上的 UDP 回显

`Test_dnsConn_udpFastReply`：本机一个 UDP 回显服务，一条连接上 16 轮、每轮 64 条并发查询，数服务端收到的数据报。数据报比查询多，多出来的就是重发。

修复前（同一个文件）：

| 运行 | 查询 | 服务端收到 | 最慢的一条 |
|---|---|---|---|
| 正常编译（`unit-before.txt`） | 1024 | 1028 | 1.002 s |
| `-race`（`unit-before.txt`） | 1024 | 1028 | 1.001 s |
| 正常编译，更早的一次（`unit-before-earlier-run.txt`） | 1024 | 1041 | 2.001 s（同一条丢了两次） |

这是概率性的，一次跑不出来就多跑几次。

### 3.4 实机：强制顺序

环境同上一份记录（CRS504-4XQ，UDP 上游经交换机；`repro/config-excerpt.yaml`）。因为自然出现的概率低（3.6），用一个临时补丁 `repro/instrumentation-delay-after-write.patch`：环境变量 `TDC_INSTR_DELAY_AFTER_WRITE_A=20ms` 让每条 UDP 的 A 查询在写包之后、开始等待之前停 20 ms。AAAA 查询不停。补丁对修复前后的代码都能打上，不在提交里。

```bash
# 分别在 e175238 和 8f977c7 上打补丁、编译
git apply reviews/<本目录>/repro/instrumentation-delay-after-write.patch
go build -o /tmp/mosdns-before-instr .       # 或 -after-instr

# 一轮：冷启动，25 个名字同时发 A 和 AAAA，SIGINT 退出，打印结果
TDC_INSTR_DELAY_AFTER_WRITE_A=20ms \
  reviews/<本目录>/repro/device_round.sh <标签> /tmp/mosdns-before-instr <配置的绝对路径> burst_dns
```

实际跑的时候环境变量是由一个只做 `exec` 的包装脚本设置的，效果相同。`device_round.sh` 在 `e2e_cycle.sh` 之外再打印三个数：日志里耗时不小于 0.9 秒的 A 查询数、等了不少于 450 ms 的 AAAA 数、带记录放行的 AAAA 数。

预期：修复前几乎每条 A 都不小于 1.02 秒（20 ms 加 1 秒的重发），AAAA 在约 503 ms 放行，有 AAAA 记录的名字行尾标 `<-- AAAA passed`。这正是 1.1 的现象，只是每个名字都发生。

### 3.5 整个进程，上游在本机

`repro/load_forward.sh`：一个 mosdns 用 `hosts` 插件当上游，被测的 mosdns 把每条查询都转发给它（不走 cache），`repro/dnsload/` 从 32 个套接字发查询。上游在本机，应答极快，正常编译的二进制自然撞上。

```bash
(cd reviews/<本目录>/repro/dnsload && go build -o /tmp/dnsload .)
reviews/<本目录>/repro/load_forward.sh <修复前的二进制> <修复后的二进制> 8 300000
UPSTREAM_PROTO=tcp reviews/<本目录>/repro/load_forward.sh <修复前的二进制> <修复后的二进制> 8 300000
```

输出里 `ge1s` 是耗时不小于 1 秒的应答数，`timeouts` 是 2 秒内没等到应答的查询数。`repro/load_summary.py` 汇总。

### 3.6 修复前的实测

2026-12-05（UTC），Go 1.27.3，AMD Ryzen 7 7840HS（16 线程）。

**整个进程，上游在本机，每项 8 次进程启动 × 30 万条**（`evidence/load-forward-fast-upstream.txt`、`load-forward-tcp-pipeline.txt`）：

| 上游 | 查询 | 耗时 ≥ 1 秒 | 没有应答 | 吞吐中位数 |
|---|---|---|---|---|
| UDP | A，240 万条 | 2139 | 1 | 31702 qps |
| UDP | A 和 AAAA 各半，240 万条 | 2134 | 1 | 31996 qps |
| TCP pipeline | A，240 万条 | 0 | 1368 | 24078 qps |
| TCP pipeline | 各半，240 万条 | 0 | 1417 | 23660 qps |

TCP 那两行里被测进程的日志有对应的 `context deadline exceeded`（最后一次启动里 655 条）。

**实机，强制顺序，3 轮冷启动突发**（`evidence/device/d33`、`d35`、`d37`）：

| 轮 | 耗时 ≥ 0.9 秒的 A | AAAA 等满 500 ms | 带记录放行 | A 中位数 / 最大 | AAAA 中位数 / 最大 |
|---|---|---|---|---|---|
| d33 | 46 / 50 | 23 / 25 | 6 | 1455.6 / 1618.0 ms | 506.5 / 580.8 ms |
| d35 | 50 / 50 | 25 / 25 | 6 | 1529.2 / 1743.5 ms | 503.2 / 507.0 ms |
| d37 | 50 / 50 | 25 / 25 | 6 | 1639.5 / 1774.3 ms | 503.0 / 506.6 ms |

d33 里没有慢的 4 条 A 是 `qingyun.huawei.com` 和 `carrier.huawei.com` 各两条（181 ms、241 ms）：那一次上游对这两个名字的应答比 20 ms 慢，查询已经在等了。

**实机，不加补丁**：这一次没有自然复现。修复前的 `-race` 二进制跑了 16 轮冷启动突发（9 轮照常，3 轮用 `taskset -c 0` 压到一个 CPU，4 轮 `GOGC=1`），800 条 A 查询里没有一条不小于 0.9 秒；正常编译 9 轮也没有。所以实机上"自然出现"的证据只有上一份记录的那 2 次，本记录的实机前后对比以强制顺序的那一组为准。

## 4. 修复

### 4.1 设计

应答分两步交接，读循环哪一步都不等：

1. 读循环在 `queueMu` 下把应答存进队列里这条查询的条目（`queuedQuery.resp`）。条目不存在、或者已经有应答，就不存，由读循环释放。
2. 读循环往条目里的 `notify` 放一个值。`notify` 是 `make(chan struct{}, 1)`，一条查询只会被通知一次，所以这一步必然立即成功。

查询从 `notify` 收到值之后，在 `queueMu` 下把自己从队列里移除，同时拿走 `resp`。查询因为 ctx 结束、连接关闭、写失败而放弃时，同样移除自己，移除时拿到应答就释放。

### 4.2 必须成立的不变量

- **读循环不等任何查询。** 存应答是一次加锁的 map 读写；通知是一次必然成功的发送（代码里仍写成带 `default` 的 `select`，即使不变量被破坏也不会卡住读循环）。
- **一条查询最多拿一个应答。** `resp` 非空之后不再覆盖。重发的查询得到两个应答时，第二个由读循环释放。
- **应答的归属只有两种。** 查询移除自己之前，应答归队列；移除之后归查询。移除只做一次，只由这条查询自己做。所以一个应答要么被返回给调用者，要么被释放，不会两样都发生，也不会没人管。
- **收到通知时 `resp` 一定非空。** 通知只在存入成功之后发出，而移除条目的只有收通知的这条查询自己。
- **存入、取走、移除在同一把锁里。** 没有"查到 channel 之后、发送之前查询已经走了"这种中间状态。
- **每条查询的分配和修复前相同。** `chan struct{}` 的元素大小为 0，`make(chan struct{}, 1)` 和修复前的 `make(chan *[]byte)` 一样是一次不含指针的 96 字节分配；应答的指针存在 map 的值里，不另外分配。

### 4.3 代码改动

`pkg/upstream/transport/conn_traditional.go`

- 新类型 `queuedQuery{resp *[]byte; notify chan struct{}}`，队列从 `map[uint32]chan *[]byte` 改为 `map[uint32]queuedQuery`。类型上的注释写了交接的两步、归属规则和原来的缺陷。
- `addQueueC`：channel 改为 `make(chan struct{}, 1)`。
- `getQueueC` 换成 `setQueueResp(qid, r)`：加写锁，存应答，返回要通知的 channel；不存时返回 nil。
- `deleteQueueC` 现在返回被移除条目里的应答。
- `exchange`：`defer` 改成一个带标志的闭包，放弃时移除并释放；收到通知的分支自己移除并取走应答。两条路径各移除一次，加锁次数和修复前相同。
- `readLoop`：调用 `setQueueResp`，然后通知。

`pkg/upstream/transport/conn_traditional_test.go`：4 个测试、1 个基准，见 5.1。

`README.md`：删掉"已知问题（未解决）"一节；开头"不改动上游代码"那句加上这一处例外；`prefer_probe` 一节里原来指向那一节的句子改成只说仍然存在的情况（包真的丢了）。

### 4.4 行为变化

- 早到的应答不再被丢。UDP 查询不再因此等 1 秒，TCP/DoT pipeline 查询不再因此得不到应答。
- 读循环取 `queueMu` 从读锁变成写锁。它原本是唯一的常规读者（另一个读者 `queueLen` 只在测试里用），所以互斥关系没有变：修复前它和查询一侧的四次写锁也是互斥的。
- 查询放弃时如果应答已经到了，应答由查询释放回池里。修复前这种应答要么被读循环释放，要么根本交不到。
- 其余不变：1 秒的重发、qid 的分配、连接的空闲和无应答超时、`ReserveNewQuery` 的并发上限、对外的接口。

### 4.5 没有改的

- `prefer_probe`、`routeros`、`dual_selector` 的代码。默认 `timeout` 仍是 500 ms。
- 同一个包里的其他连接类型（`reuse.go`、`conn_quic.go`、`conn_lazy_dial.go`、`pipeline.go`）。它们用的是容量为 1 的 channel，没有这个缺陷。
- 上游那个不稳定的测试（6.4）。

### 4.6 没有选的做法

- **把 channel 改成 `make(chan *[]byte, 1)`**（上游原来的容量，调查笔记里建议的改法）。能修好缺陷，试过并量过（`repro/rejected-buffered-channel.patch`，`evidence/rejected-buffered-channel/`），有三个代价：
  - 每条查询多一次分配、8 字节。元素是指针时，Go 把 channel 的缓冲区单独分配，channel 本身也从"不含指针"变成 GC 要扫描的对象。
  - 单次交换的基准慢 1–2.5%（内存回环 910.2 → 933.0 ns，回环 UDP 8469.5 → 8564.0 ns）。
  - 整个进程转发到 2 ms 之外的上游时 CPU 高 1.7%（同一个二进制用环境变量切换容量：41.36 → 42.05、41.97 → 42.74 ms/千条），GC 周期多约 7%（2169、2151 → 2305、2321）。这个测试的堆很小，GC 很频繁，放大了差别；堆大的部署里差别会小。
  - 另外，读循环查到 channel 之后是在锁外发送的，查询在这之间走掉时，应答留在没人读的缓冲区里，只能等 GC。
- **在锁里发送，使上一条的最后一点不会发生**。发送给已经在等的接收者时会唤醒 goroutine，可能带一次 futex 系统调用。一个 UDP 上游的所有查询共用一条连接、一把锁，不应该把这种操作放进临界区。
- **用 `sync.Pool` 复用 channel 来省掉分配**。这正是上游在 `0f784a8` 里因为竞态去掉的做法：读循环手里还拿着旧 channel 时它被别的查询复用，应答会交给错的查询。
- **只在 `prefer_probe` 里补救**（调大默认 `timeout`、压短放行应答的 TTL 等，上一份记录 6.2 列的四条）。原因查明之后没有必要，而且它们救不了普通查询慢 1 秒和 TCP/DoT 丢查询。

## 5. 验证

除另外注明，都在 `8f977c7` 的源文件上做（`evidence/source-sha256.txt` 记录的两个文件的 SHA-256 和提交里的一致；验证在提交之前的工作区上完成），Go 1.27.3。

### 5.1 测试

`pkg/upstream/transport/conn_traditional_test.go` 新增：

- `Test_dnsConn_replyBeforeExchangeWaits`：本缺陷的回归测试（3.2）。四个子测试：UDP、TCP 分帧，各有"对端应答一次"和"对端应答两次"。每个子测试顺序做 100 次交换，断言：不报错、应答和查询一致、连接上的写入次数等于查询数（没有重发）、结束时队列为空。"应答两次"的子测试同时验证第二个应答不会卡住读循环；卡住时写入不返回，测试在 10 秒后判失败。
- `Test_dnsConn_udpFastReply`：真实回环套接字（3.3），断言服务端收到的数据报数等于查询数。
- `Test_dnsConn_udpUnclaimedReplies`：没人要的应答。服务端每条查询回两次；32 个 goroutine 各发 200 条，其中四分之一在发之前就取消了 ctx。断言：每个拿到的应答都和自己的查询一致（没有串给别的查询）、结束时队列为空、连接没有被关掉。
- `Test_dnsConn_queue`：直接测队列的规则。第一个应答被收下，并且查询没在等的时候也能通知；第二个应答、发给不存在的 qid 的应答、发给已移除的查询的应答都不收；移除时返回应答；没有应答的查询移除时返回 nil。
- `Benchmark_dnsConn_exchange`：一次交换，内存回环和回环 UDP，单个和并行。

修复后的结果在 `evidence/unit-after.txt`（正常编译和 `-race` 各一遍，全部通过，`Test_dnsConn_udpFastReply` 报 1024 条查询、1024 个数据报，最慢 0.4 ms 和 0.7 ms）。

### 5.2 变异测试

在修复后的文件上逐个引入缺陷，各跑一遍包里的测试（带 `-race`）。脚本 `repro/mutate.py`，输出 `evidence/mutation-run.txt`。

| 变异 | 引入的缺陷 | 抓到它的 |
|---|---|---|
| 1 | 通知 channel 没有缓冲（还原本缺陷） | `Test_dnsConn_queue`、`Test_dnsConn_replyBeforeExchangeWaits`、`Test_dnsConn_udpFastReply` |
| 2 | 放弃的查询留在队列里 | `Test_dnsConn_udpUnclaimedReplies` |
| 3 | 一条查询收下第二个应答 | `Test_dnsConn_queue` |
| 4 | 发给不在队列里的查询的应答也被收下 | `Test_dnsConn_queue`、`Test_dnsConn_udpUnclaimedReplies` |
| 5 | 移除查询时条目还留在队列里 | `Test_dnsConn_queue`、`Test_dnsConn_replyBeforeExchangeWaits`、`Test_dnsConn_udpUnclaimedReplies` |
| 6 | 移除查询时不返回它的应答 | `Test_dnsConn_exchange`（空指针 panic） |
| 7 | 读循环存了应答但不通知 | `Test_dnsConn_exchange`、`Test_dnsConn_replyBeforeExchangeWaits`、`Test_dnsConn_udpFastReply` |
| 8 | 读循环把已经交给查询的应答又释放一次 | 三个新测试，以及竞态检测器 |
| 9 | 应答只存进了条目的副本 | `Test_dnsConn_exchange`（空指针 panic） |

9 种全部被抓到。

### 5.3 竞态与静态检查

`evidence/go-test-and-vet.txt`、`evidence/unit-after-stress.txt`：

- `gofmt -l pkg/upstream/transport`：无输出。`go build ./... && go vet ./...`：通过。
- `go test -race -count=1 ./...`（全仓库）：通过。
- 新增的 4 个测试：`-race` 200 遍、正常编译 500 遍、`-race` 加 `GOMAXPROCS=1` 50 遍、`GOMAXPROCS=2` 50 遍、`-race` 加 `taskset -c 0` 30 遍，全部通过。
- 整个 `transport` 包：`-race` 20 遍、正常编译 20 遍通过；`GOMAXPROCS=1` 加 `-race` 10 遍、`taskset -c 0` 加 `-race` 5 遍通过。
- `go test -race -count=30 ./pkg/upstream/...`：30 遍里上游原有的 `Test_dnsConn_exchange/read_err` 失败 1 次。它和本修复无关，修复前后失败率相同，见 6.4。
- 交叉编译 linux/arm64、linux/mipsle、windows/amd64、darwin/arm64、freebsd/amd64：通过。
- Go 1.26.0（CI 用的版本线）：`go vet` 和 `go test -race -count=3 ./pkg/upstream/...` 通过。全仓库没有用 1.26 跑。
- `-race` 的二进制在转发路径上压测 3 轮（上游在本机、上游 2 ms、`GOMAXPROCS=2`），被测进程和上游都是修复后的 `-race` 二进制，每轮每个进程 70 万条以上：`DATA RACE` 0，panic 0（`evidence/load-forward-race-build.txt`）。

### 5.4 性能

两个版本只有在"应答比查询晚到"时才做相同的事，所以对比开销要选不触发缺陷的条件：只给一个 P（读循环抢不到查询前面），或者让上游慢 2 ms。

**单次交换的基准，`GOMAXPROCS=1`，两个版本交替各 10 次，中位数**（`evidence/bench-summary.txt`，原始输出 `bench-1p-{before,after}.txt`）：

| 基准 | 修复前 | 修复后 |
|---|---|---|
| 内存回环 | 935.2 ns，4 次分配，360 B | 937.4 ns，4 次分配，360 B |
| 内存回环，并行 | 931.0 ns，4 次分配，360 B | 939.5 ns，4 次分配，360 B |
| 回环 UDP | 8500.0 ns，6 次分配，412 B | 8503.5 ns，6 次分配，412 B |
| 回环 UDP，并行 | 8487.0 ns，6 次分配，412 B | 8450.5 ns，6 次分配，412 B |

各次运行的范围互相重叠（内存回环：933–944 对 934–952）。

16 个 P 时修复前的数字里混着 1 秒的停顿，不能用来比开销，只说明缺陷本身：内存回环 702370 ns 对 1098 ns，回环 UDP 15331236 ns 对 11214.5 ns（修复前 3 次、修复后 10 次的中位数，`bench-16p-*.txt`）。

**整个进程**（`evidence/load-forward-summary.txt`，原始输出 `load-forward-*.txt`；每条查询都转发，不走 cache，日志级别 warn；两个版本交替启动）：

| 条件 | | 修复前 | 修复后 |
|---|---|---|---|
| 上游 2 ms，128 路并发，12 次启动 × 40 万条 | A：吞吐 / p50 / p99 / CPU 每千条 | 47756 qps / 2597 µs / 4046 µs / 41.74 ms | 47870 qps / 2603 µs / 3993 µs / 41.13 ms |
| | 各半 | 47721 qps / 2593 µs / 4050 µs / 42.22 ms | 47852 qps / 2612 µs / 3987 µs / 41.67 ms |
| 被测进程 `GOMAXPROCS=1`，上游在本机，32 路，12 次启动 × 30 万条 | A | 76444 qps / 410 µs / 871 µs / 13.10 ms | 76578 qps / 411 µs / 863 µs / 13.07 ms |
| | 各半 | 75590 qps / 414 µs / 878 µs / 13.23 ms | 75639 qps / 416 µs / 868 µs / 13.23 ms |
| 上游在本机，32 路，8 次启动 × 30 万条（修复前触发缺陷） | A | 31702 qps，2139 条 ≥ 1 秒 | 163862 qps，0 条 |
| | 各半 | 31996 qps，2134 条 ≥ 1 秒 | 157891 qps，0 条 |

- 前两组里这三轮的吞吐、延迟、CPU 都没有回退。第一组修复后的 CPU 低 1.3–1.5%，没有查原因，不当作改进。
- 第三组是缺陷本身的代价，不是开销对比：修复前被停顿占住的客户端多，被测进程实际承受的并发更低，CPU 每千条的数字不可比。
- 这几轮前后内核的 UDP `RcvbufErrors` 没有变化（一直是 4248），输出文件里有记录。试跑时用过 512 路并发，那时内核在丢包，两个版本都出现 1 秒的应答，所以改用 128 路；那次试跑没有收进来。

### 5.5 实机

2026-12-05 17:20–17:38（UTC），和上一份记录同一台交换机、同一组名字、同一份配置，每轮都是重启进程后的冷池。全部 60 轮的汇总在 `evidence/device/summary.txt`，终端输出在 `rounds-console.txt`，每轮的 `burst_dns` / `burst_hosts` / `checks` 输出在同一目录，所有 A 查询的 `query summary` 耗时在 `a-query-summaries.txt`。

**强制顺序，修复前后各 3 轮交替**（补丁和命令见 3.4）：

| | 修复前（d33、d35、d37） | 修复后（d34、d36、d38） |
|---|---|---|
| 耗时 ≥ 0.9 秒的 A | 146 / 150 | 0 / 150 |
| AAAA 等满 500 ms | 23、25、25（每轮 25 个名字） | 0、0、0 |
| 带记录到达客户端的 AAAA | 6、6、6 | 0、0、0 |
| A 中位数 | 1455.6–1639.5 ms | 599.0–608.3 ms |
| AAAA 中位数 | 503.0–506.5 ms | 21.2–21.6 ms（20 ms 是补丁加的） |

**不加补丁，修复后**：29 轮冷启动突发（17 轮 `-race`，12 轮正常编译），日志里约 1780 条 A 查询（含同一进程里之后的热查询）没有一条不小于 0.9 秒。其中 21 轮是 `burst_dns`，没有 AAAA 等满超时，没有 AAAA 带记录放行。如 3.6 所说，修复前这一次也没有自然出现，所以这一组只说明没有回归。

**和修复前的二进制对照，正常编译，`burst_dns`**：

| | 修复前（d40、d42、d44） | 修复后（d39、d41、d43、d45、d46） |
|---|---|---|
| A 中位数 | 577.7–595.9 ms | 607.9–649.6 ms |
| A 最大 | 772.9–786.0 ms | 738.7–782.4 ms |
| AAAA 中位数 / 最大 | 1.6–2.6 / 2.9–5.6 ms | 1.7–2.4 / 2.9–6.2 ms |

A 的耗时是等路由写完的时间（上两份记录），中位数取决于这个名字的路由排在第几个，各次之间本来就在 547–659 ms 之间变动；最大值是全部路由写完的时刻，两边相同。

**功能**：

- 判定表（`d47-after-tls-3-checks.txt`、`d50-after-race-tls-2-checks.txt`）：有 A 的名字 AAAA 为 NOERROR、0 条；只有 AAAA 的名字 AAAA 带记录、第二次仍然带记录；不存在的名字 NXDOMAIN；MX 直通；TCP 查询和 UDP 结果相同。
- 同一进程的第二次突发（名字已记住、路由已在）：A 和 AAAA 中位数都在 1 ms 上下。
- goroutine 数：突发前 16，之后 18。
- `-race` 二进制的 17 轮和其余各轮的日志里 `DATA RACE` 0、panic 0。
- 并行建连（`burst_hosts`）的结果见 6.3。

**收尾状态**：每一轮之后都核对了路由器，默认路由仍是 `0.0.0.0/0 → 192.168.5.1`，comment `mosdns-tmp-analyze` 和 `mosdns-jyj` 的路由数都是 0（`rounds-console.txt` 每轮的 `router:` 行）。

## 6. 已知影响与遗留

### 6.1 修复带来的、预期之内的变化

- 不需要改配置，替换二进制即可。
- 本仓库现在改了一处上游代码。合并上游更新时 `pkg/upstream/transport/conn_traditional.go` 可能冲突。上游如果自己修了（多半是把容量改回 1），取哪一边都可以修好缺陷，区别只在 4.6 量过的开销。
- 上一份记录 6.2 里建议的配置 `prefer_probe ipv4 1500ms` 不再是为了绕开这个缺陷，只在想覆盖"包真的丢了"时才需要。

### 6.2 仍然存在的情况

上游的包真的丢了、或者上游真的没有回时，UDP 查询仍要等 1 秒后的重发，默认 `timeout` 下 AAAA 仍会放行。这是重发本来要处理的情况，没有改。

### 6.3 相邻问题，未处理：冷突发之后立刻建连，偶发 TLS 超时或连接被重置

验证时跑了并行建连（`burst_hosts`：A 一返回就连 443、做 TLS、读响应头，这里的 TLS 是客户端和网站之间的 HTTPS，不是 DNS）。冷启动的那一次突发里：

| | 冷突发次数 | 有失败的次数 | 失败的主机 |
|---|---|---|---|
| 修复前的二进制 | 6 | 2 | d55：`www.vmall.com` TLS 超时；d57：`consumer.huawei.com`、`qingyun.huawei.com` 连接被重置 |
| 修复后的二进制 | 8 | 2 | d49、d54：`metrics-drcn.dt.hicloud.com` TLS 超时 |
| 同一进程里之后的突发（路由已在），两种二进制合计 | 20 | 0 | |

- 两种二进制都有，比例相近，所以不是本修复引入的。本修复只改上游应答的交接，不改应答内容，也不改放行时刻。
- 失败的连接 DNS 都是等过路由的（576–763 ms），TCP 都先连上了（4–36 ms），随后 TLS 没有完成。其余连接的重传计数都是 0。
- 这和 `head-89c7823` 修掉的故障是同一类现象，但不是同一个原因：那次是 DNS 在 API `add` 返回之前就放行。这次看起来是 API `add` 返回之后、路由写进交换芯片之前的那一段（README 实测是 26–43 ms），**这是推断，没有证实**。
- 之前两份记录归档的 7 次冷突发并行建连（`89c7823` 之后的）没有出现过这种失败，这次 14 次里 4 次。按这次的比例，7 次都不出现的偶然概率约 9%，所以不能确定是这次才有的；差别的原因没有查。
- 另行备案在仓库外的 `notes/routeros-wait-hardware-window.md`，原始输出在 `evidence/device/d4[7-9]-*`、`d5*`、`d60-*` 的 `burst_hosts.txt`。

### 6.4 上游一个不稳定的测试

`Test_dnsConn_exchange/read_err` 用的假连接每次读都失败，读循环会立刻关闭连接；测试却断言 `ReserveNewQuery` 时连接还没关。谁先执行不确定。各跑 10000 次（`evidence/preexisting-flaky-test.txt`）：

| | 正常编译 | `-race` |
|---|---|---|
| 修复前 | 94 次失败 | 541 次失败 |
| 修复后 | 87 次失败 | 552 次失败 |

和本修复无关，没有改它。带 `-race` 跑这个包大约二十次里会失败一次。

### 6.5 验证没有覆盖到的

- DoT 上游只有分帧相同的单元测试（TCP 分帧），没有整进程的测试。DoH、DoQ 不走这段代码。
- 实机上没有不加补丁的自然复现（3.6）。
- 实机上没有对真实上游做压测，避免冲击它；转发路径的压测都在本机。
- 没有做小时级的长时间运行。
- Go 1.26 只跑了 `pkg/upstream/...`。
- 上一份记录 6.5 里列的各项仍然如故。

## 7. 附件

`repro/`

- `instrumentation-delay-after-write.patch`：3.4 的临时补丁，对 `e175238` 和 `8f977c7` 都能打上。
- `device_round.sh`、`e2e_cycle.sh`、`burst_dns.py`、`burst_hosts.py`、`waterfall.py`、`huawei_hosts.txt`、`config-excerpt.yaml`、`device_summary.py`：实机的一轮、它用到的脚本和名单、配置的相关部分、汇总表。`e2e_cycle.sh` 是上一份记录里那个脚本，只改了输出目录的取法。脚本里写死了 LAN 口的名字，换环境要改。核对路由器状态用的小工具依赖本机路径，没有收进来；`device_round.sh` 通过环境变量 `ROSCHECK` 调用它，不设就跳过。
- `load_forward.sh`、`load_summary.py`、`dnsload/`：3.5 和 5.4 的整进程测试。`dnsload` 比上一份记录里的多一个 `-ge` 选项。
- `mutate.py`：5.2。
- `bench_median.py`：把 `go test -bench` 的多次输出汇总成 5.4 的表。
- `rejected-buffered-channel.patch`：4.6 里量过、没有采用的改法，相对 `e175238`。

`evidence/`

- `unit-before.txt`、`unit-before-earlier-run.txt`：修复前的代码上跑回归测试。
- `unit-after.txt`、`unit-after-stress.txt`、`go-test-and-vet.txt`、`mutation-run.txt`、`source-sha256.txt`：5.1–5.3。
- `preexisting-flaky-test.txt`：6.4。
- `bench-1p-{before,after}.txt`、`bench-16p-{before,after}.txt`、`bench-summary.txt`：5.4 的基准。
- `load-forward-{fast-upstream,upstream-2ms,one-p}.txt`、`load-forward-summary.txt`、`load-forward-tcp-pipeline.txt`、`load-forward-race-build.txt`：3.6、5.3、5.4 的整进程测试。
- `rejected-buffered-channel/`：4.6 的四份数据。
- `device/`：5.5 和 6.3。`summary.txt` 一轮一行；`rounds-console.txt` 是各轮的终端输出；`dNN-*-burst_dns.txt`、`-burst_hosts.txt`、`-checks.txt` 是各步骤的输出；`d33`–`d38` 另有完整的 `query summary` 日志行；`a-query-summaries.txt` 是全部 60 轮里每条 A 查询的耗时。
