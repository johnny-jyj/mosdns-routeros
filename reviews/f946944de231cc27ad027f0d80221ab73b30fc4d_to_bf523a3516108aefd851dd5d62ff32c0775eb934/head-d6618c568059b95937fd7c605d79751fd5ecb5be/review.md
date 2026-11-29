# 事故修复归档：prefer_ipv4 的判断被 `$ros` 的等待拖过超时，AAAA 应答到达客户端

这是一份实际问题的修复记录，不是代码审查。问题表现为：配了 `routeros`（`wait: true`）之后，冷启动时大多数名字的 AAAA 应答没有被 `prefer_ipv4` 屏蔽；客户端有 IPv6 时会走 IPv6，绕开本仓库写入的路由。

## 追溯信息

- 缺陷存在的范围：`f946944de231cc27ad027f0d80221ab73b30fc4d^..bf523a3516108aefd851dd5d62ff32c0775eb934`。从 `routeros` 插件第一版起就有（`wait: true` 一直会让发起写入的那条查询等待）；`89c7823` 让每条参考查询都等待之后，从 "25 个名字里 2 个" 变成 "25 个里 19 个"。
- 修复提交：`d6618c568059b95937fd7c605d79751fd5ecb5be` — `prefer_probe: decide the A/AAAA preference when the DNS answer is final`
- 修复 diff SHA-256（`git diff bf523a3 d6618c5 | sha256sum`）：`3fbadbb9a06f12dd05f9bc807d2c6db7ba0d9fd69d1e6a574d405537cfb85e2e`
- 上一份记录：[`head-89c7823`](../../f946944de231cc27ad027f0d80221ab73b30fc4d_to_7d9df6523dfe79aa6fbbeec23a008daafe3b58b9/head-89c782351bd80ca260ec826efeb8273b7b6a72b3/review.md) 的 6.2 把本问题记为 "未关闭，另行修复"。本记录就是那次修复。
- 修复 plan：`prefer_probe_plugin.plan.md`（仓库外）
- 遗留问题的调查笔记：`notes/prefer-probe-reference-a-resend.md`（仓库外，2026-11-30）
- 严重程度：**中；客户端有 IPv6 时为高**。DNS 应答本身都是真实记录，没有连接会断；但本仓库的目的是 "DNS 分流即路由分流"，放出去的 AAAA 让客户端走了一条不受这些路由控制的路径，而且客户端会按 TTL 缓存它（测试配置里是 1–4 小时）。测试机没有全局 IPv6 地址，所以没有观察到实际走错路径的连接，后果是按机制推出的。
- 状态：**已修复并在实机上验证**。遗留一个未解决的问题（6.2）和一个相邻的上游现象（6.3）。

机器可读的信息见同目录 `metadata.yaml`。复现脚本在 `repro/`，原始数据在 `evidence/`。

## 摘要

- **现象**：冷启动后 25 个名字同时首次解析 A 和 AAAA，`prefer_ipv4` 下 19 个名字的 AAAA 等满 500 ms 后被原样放行，其中 4–5 个带 AAAA 记录。
- **原因**：`prefer_ipv4` 要等它补发的参考 A 把后面的 sequence 走完，才知道这个名字有没有 A。`$ros` 在 `wait: true` 下让参考 A 等到路由写完，这通常超过 `prefer_ipv4` 写死的 500 ms。"有没有 A" 这个判断被绑在了 "路由写完没有" 上，而它在上游应答回来的那一刻就已经确定了。
- **修复**：新增插件 `prefer_probe`，代替 `prefer_ipv4` / `prefer_ipv6`。配置里用 `probe_done` 标出 "DNS 答案到这里已经确定" 的位置，参考查询走到那里就上报结果，然后照常往下走。上游的 `dual_selector` 还原成上游原样。
- **结果**：同样的突发，AAAA 耗时中位数从 502 ms 降到 2–6 ms，带记录到达客户端的 AAAA 从 4–5 个降到 0。A 查询的耗时和并行建连的墙钟不变。
- **遗留**：参考 A 的第一个 UDP 包没有得到应答、靠 mosdns 1 秒后的重发才拿到结果时，默认 500 ms 的等待仍会超时放行。22 次冷启动突发里出现 2 次，都在 `-race` 编译的二进制上。原因未查明。

## 1. 现象与影响

测试页面引用了 25 个华为系域名、41 个不重复 IPv4（名单见 `repro/huawei_hosts.txt`）。这些域名经 `$ros` 写 `/32`。主 sequence 的第一项是 `prefer_ipv4`。

冷启动（池里没有这些 IP、cache 为空）时，对 25 个名字同时发 A 和 AAAA，`prefer_ipv4` 下 5 次冷启动的结果一致（`evidence/before-prefer_ipv4-burst_dns-{1..5}.txt`）：

| | 5 次冷启动的范围 |
|---|---|
| AAAA 耗时中位数 | 502.2–503.2 ms |
| AAAA 耗时最大 | 505.4–506.7 ms |
| AAAA 耗时不小于 450 ms 的名字（等满了 500 ms 的超时） | 每次 19 个 |
| 其中应答里带 AAAA 记录的 | 4–5 个 |
| A 耗时中位数 / 最大 | 579–609 ms / 771–794 ms |

每次带记录放行的都是这几个名字里的 4–5 个：`www.huawei.com`、`developer.huawei.com`、`cloud.huawei.com`、`appgallery.huawei.com`、`www.huaweicloud.com`。其余 14–15 个名字本身没有 AAAA 记录，放行的是空应答，只是晚了 500 ms。

影响面：

- 只出现在某个名字的第一次冷查询。参考 A 走完之后名字被记住，之后的 AAAA 被正常屏蔽。
- 但第一次的后果会留在客户端：放行的 AAAA 也经过 sequence 里的 `ttl 3600-14400`，客户端按 1–4 小时缓存。
- 客户端没有 IPv6 时，只是 AAAA 应答晚约 500 ms。客户端有 IPv6 时，它在约 500 ms 拿到 AAAA，而 A 还要再等十几到近 300 ms（5 次实测里是 16–279 ms），会走 IPv6。
- 不依赖页面是哪个，只要同时首次解析的名字多到让路由写入排队超过 500 ms 就会出现。

## 2. Root cause

### 2.1 触发链

以 `www.huawei.com` 为例，2026-11-29 16:36:36 UTC 的那次突发。客户端侧数据在 `evidence/before-prefer_ipv4-burst_dns-1.txt`，mosdns 的 `query summary` 日志行在 `evidence/before-prefer_ipv4-query-summary-1.log`。`uqid 42` 是客户端的 AAAA 查询，`uqid 50` 是客户端的 A 查询。

| 相对时刻 | 事件 |
|---|---|
| 0 | 客户端同时发出 A 和 AAAA |
| 0 | `prefer_ipv4` 收到 AAAA，名字未知，复制出两条子查询并行往后走：原始 AAAA，和 Qtype 改成 A 的参考查询 |
| 1.5 ms | 原始 AAAA 子查询走完（`uqid 42 qtype 28 elapsed 1.457ms`），应答里有 4 条 AAAA。`prefer_ipv4` 开始等参考 A，最多 500 ms |
| 几毫秒 | 参考 A 的上游应答也回来了，里面有 4 条 A。此刻 "这个名字有 A" 已经是事实，但 `prefer_ipv4` 还不知道。这一行没有直接的日志，是由 5.5 推出的：修复后同一个名字的判断在 4.8 ms 得出 |
| 之后 | 参考 A 走进 `$ros`，等这 4 个 IP 的 `/32` 写完 |
| 501.8 ms | 500 ms 到，`prefer_ipv4` 放弃等待，把带 4 条记录的 AAAA 应答交给客户端 |
| 779.5 ms | 路由写完，参考 A 走完（`uqid 42 qtype 1 elapsed 779.5ms`），名字被记住。客户端自己的 A 同一时刻返回（`uqid 50`，779.4 ms） |

### 2.2 代码位置

上游 `plugin/executable/dual_selector/dual_selector.go`（本仓库里它和上游完全一致）。参考查询的 goroutine 只在 `next.ExecNext` 返回之后才给出结果：

```go
	go func() {
		qCtx := qCtxPreferred
		ctx, cancel := context.WithDeadline(context.Background(), ddl)
		defer cancel()
		err := next.ExecNext(ctx, qCtx)      // 走完后面的整条 sequence，包括 $ros 的等待
		if err != nil {
			s.L().Warn("reference query routine err", qCtx.InfoField(), zap.Error(err))
			close(shouldPass)
			return
		}
		if r := qCtx.R(); r != nil && msgAnsHasRR(r, s.prefer) {
			// Target domain has preferred type.
			s.preferTypOkCache.Store(qName, true, time.Now().Add(cacheTlt))
			close(shouldBlock)
			return
		}
		close(shouldPass)
	}()
```

原始查询先回来时，等待的上限是写死的常量 `referenceWaitTimeout = time.Millisecond * 500`：

```go
	case err := <-doneChan: // The original query finished. Waiting for preferred type check.
		waitTimeoutTimer := pool.GetTimer(referenceWaitTimeout)
		defer pool.ReleaseTimer(waitTimeoutTimer)
		select {
		// ...
		case <-waitTimeoutTimer.C:
			// We have been waiting the reference query for too long.
			// Something may go wrong. We accept the original reply.
			*qCtx = *qCtxOrg
			return err
		}
```

`$ros` 一侧（`plugin/executable/routeros/routeros.go` 的 `exec`）在 `wait: true` 下持有应答，直到应答里每个 IP 的路由都落定，上限是 `routeros.timeout`。

根本原因是 `dual_selector` 把两件事当成了一件事：

- "参考查询的 DNS 答案确定了"：上游应答回来时就确定。
- "参考查询的 sequence 走完了"：还要加上解析之后所有节点的耗时。

在只有 forward、cache、ttl 的 sequence 里这两个时刻只差几微秒，所以上游的写法没有问题。一旦解析之后有一个会挡住应答的节点，两者就分开了，而 500 ms 的超时量的是后者。

### 2.3 为什么会超过 500 ms

RouterOS 串行提交配置，约 21 ms 一条路由。41 个 IP 并发排队时，最后一条约 0.8 秒才写完（README 的 `wait` 一节有实测）。25 个名字里只有排在最前面的几个能在 500 ms 内等到自己的路由。

`89c7823` 之前，参考 A 如果不是发起写入的那一条，会被立刻放行，所以只有少数参考 A 真的在等；那时是 25 个里 2 个。`89c7823` 修掉了 "正在写入的 IP 被提前放行" 之后，每条参考 A 都等到它的 IP 落定，于是变成 19 个。那次修复是对的，它只是让这个早已存在的耦合每次都发生。

### 2.4 为什么之前没有发现

- `dual_selector` 是上游代码，上游没有会在解析之后长时间挡住应答的插件，它的测试里也没有这种组合。
- 本仓库的 `routeros` 从设计起就假定 `prefer_ipv4` 能照常工作（配置注释里写的是 "只写 A 记录；AAAA 忽略。main_sequence 已有 prefer_ipv4"），没有测过两者一起用时 AAAA 的应答。
- 之前所有的实机脚本（`burst_hosts.py`）只看 A 的耗时和 TLS，不看 AAAA 应答里有没有记录。这个问题是在 `89c7823` 的验证里加了临时日志才数出来的，当时记为未关闭。
- 测试机没有全局 IPv6 地址，AAAA 放出去也不会改变它的连接，所以墙钟和 TLS 的结果看不出异常。

### 2.5 排除掉的解释

- **"AAAA 的上游解析慢"**：不成立。原始 AAAA 子查询 1.5 ms 就走完了，之后的 500 ms 全在等参考 A。
- **"参考 A 的上游解析慢"**：不成立。把 `prefer_ipv4` 换成不等路由的判断之后，同样的名字 AAAA 在 2–6 ms 得到结果（见 5.5），那就是参考 A 的解析耗时。
- **把 500 ms 调大**：不是修复方向。它是上游文件里的常量；调大之后每个名字的 AAAA 都要陪着等路由写完（0.3–1 秒），而且耦合还在，换一个更慢的节点又会超。
- **改用 `wait: false`**：不是修复方向。它会重新引入 `89c7823` 修掉的故障。
- **把 `prefer_ipv4` 挪到 `$ros` 后面**：做不到。它必须在 cache 前面，否则 cache 命中时 AAAA 直接返回。

## 3. 复现

### 3.1 条件

缺一不可：

- 主 sequence 用 `prefer_ipv4`（或 `prefer_ipv6`）。
- 解析之后有会挡住应答的节点。这里是 `$ros` 且 `wait: true`。
- 冷的池和冷的 cache：名字没有被 `prefer_ipv4` 记住，IP 不在路由池里。同一进程第二次跑不会复现。
- 同时首次解析的名字够多，路由写入排队超过 500 ms。单个名字时路由约 21 ms 写完，不会超时。
- 要看到带记录的 AAAA 到达客户端，名字本身得有 AAAA 记录。

### 3.2 环境

- 交换机：CRS504-4XQ，RouterOS 7.23.8（README 实测数据一节记录的型号，本次没有重新读取）。API `192.168.88.1:8728`，管理链路走独立网口。
- 默认路由 `0.0.0.0/0 → 192.168.5.1`；`$ros` 的网关 `192.168.6.1`。
- 上游解析器：走 `$ros` 的名字用 `udp://192.168.6.1`，其余用 `udp://192.168.5.1`。forward 的出口绑定在 LAN 口上。
- 路由 comment 用 `mosdns-tmp-analyze`，`on_exit: clean`，用 SIGINT 退出。
- 配置的相关部分见 `repro/config-excerpt.yaml`，其中标了 BEFORE / AFTER 的几行是两种配置的全部区别。完整配置依赖仓库外的域名列表，没有收进来。
- 没有往代码里加任何临时日志，所有观测来自客户端脚本和 mosdns 自带的 `query_summary` 日志。

### 3.3 步骤

```bash
# 1. 编译。复现缺陷用任何含 prefer_ipv4 的版本都可以，包括修复后的版本（prefer_ipv4 没有改）
go build -o /tmp/mosdns .

# 2. 确认路由器上测试 comment 的路由数为 0，然后用 BEFORE 配置冷启动
/tmp/mosdns start -c <BEFORE 配置> > /tmp/mosdns.log 2>&1 &
#    等日志出现 "all plugins are loaded"

# 3. 25 个名字同时发 A 和 AAAA，逐个打印 A 耗时、AAAA 耗时、AAAA 应答条数
python3 -u reviews/<本目录>/repro/burst_dns.py

# 4. SIGINT 退出，确认默认路由没变、测试 comment 的路由数回到 0
```

`repro/e2e_cycle.sh` 把第 2–4 步（除核对路由器外）包成一条命令，本记录里的各轮都是用它跑的：

```bash
reviews/<本目录>/repro/e2e_cycle.sh <标签> /tmp/mosdns <配置的绝对路径> burst_dns
```

`burst_dns.py` 读同目录的 `huawei_hosts.txt`，每条查询用独立的 UDP 套接字，只统计 ANSWER 段里的记录。

### 3.4 预期看到的

- `AAAA ms` 一列 19 个名字在 500–507 ms。其余 6 个是路由排在前面、参考 A 在 500 ms 内走完的名字，AAAA 和它的 A 差不多同时返回（5 次实测里是 62–421 ms）。
- 行尾标了 `<-- AAAA passed` 的是带记录放行的名字。
- 末尾的汇总行：`AAAA median 502 ms`，`AAAA passed (non-empty) 4 of 25` 或 `5 of 25`。

### 3.5 修复前的实测

2026-11-29（UTC），同一台交换机、同一组名字，每次都是重启进程后的冷池。

| 原始数据 | 时刻 | A 中位数 / 最大 | AAAA 中位数 / 最大 | 等满超时 | 带记录 |
|---|---|---|---|---|---|
| `before-prefer_ipv4-burst_dns-1.txt` | 16:36:36 | 595.4 / 793.4 ms | 502.2 / 506.0 ms | 19 | 5 |
| `before-prefer_ipv4-burst_dns-2.txt` | 17:47:50 | 598.0 / 771.3 ms | 502.2 / 505.4 ms | 19 | 5 |
| `before-prefer_ipv4-burst_dns-3.txt` | 17:49:00 | 608.7 / 778.0 ms | 503.2 / 505.8 ms | 19 | 5 |
| `before-prefer_ipv4-burst_dns-4.txt` | 17:49:47 | 579.0 / 794.0 ms | 502.5 / 505.7 ms | 19 | 4 |
| `before-prefer_ipv4-burst_dns-5.txt` | 19:06:22 | 587.7 / 788.0 ms | 502.5 / 506.7 ms | 19 | 4 |

上一份记录里用临时日志数到的也是 19 个。

## 4. 修复

### 4.1 设计

规则只有一条：**参考查询的答案一确定，就判断**。插件有两个途径得知答案确定了，哪个先到用哪个：

1. 参考查询走到了一个 `probe_done`。这是配置在告诉它 "解析到这里结束了"。
2. 参考查询的 sequence 走完了。走完了答案自然已经定了。

用法是 sequence 里的两个词，不需要新的插件块：

- `prefer_probe <ipv4|ipv6> [timeout]`：放在原来 `prefer_ipv4` / `prefer_ipv6` 的位置。
- `probe_done`：紧跟在每个 forward 之后。不带参数，不改应答，不截断 sequence；对不是参考查询的普通查询什么都不做。

一处 `probe_done` 都不放时只剩途径 2，行为就是 `prefer_ipv4`。

除了判断的时机，其余都刻意保持不变：参考查询和原始查询并行走同一段 sequence；参考查询一直走到底，所以路由照常写、cache 照常填；名字缓存仍是 64K 条、1 小时。

两个插件之间用 `query_context` 的键值存储传一个 "结果回执"（代码里叫 `verdict`）。`prefer_probe` 只把它挂在参考查询的副本上，`probe_done` 取得到就上报，取不到就返回。插件不认识 `routeros`，代码里没有按路径或按后面是什么插件来区分的逻辑。

没有选的做法：

- **单独配一条只做解析的 sequence 给参考查询用**：判断完全不经过主 sequence，但分流和 fallback 规则要抄一份。
- **由 `$ros` 在开始等待前通知**：不需要 `probe_done`，但两个插件会耦合，而且只解决 `routeros` 这一种会挡应答的节点。

### 4.2 必须成立的不变量

- **一个回执只有一次上报算数，而且上报不阻塞。** 回执可能被上报多次、从不是自己的 goroutine 上报：`fallback` 和 cache 的后台刷新都会复制 `qCtx`，副本带着同一个回执。上报是一次 CAS 加一次往容量为 1 的 channel 的发送；只有赢得 CAS 的那次会发送，所以 channel 里恰好一个值，发送永远不等读者。
- **回执只被读一次**，读的是 `Exec`。
- **"记住名字" 恰好做一次。** 肯定的结果由 `Exec` 的两个 goroutine 用 CAS 认领：主 goroutine 读到肯定结果时认领，参考查询的 goroutine 在 sequence 走完时认领。前者通常先到，名字在客户端得到应答时已经被记住；后者覆盖主 goroutine 没等到的情况（超时、客户端取消）。
- **`probe_done` 里不做重活。** 它跑在 sequence 深处、可能跑在别人的 goroutine 上，只做 CAS 和发送，不写名字缓存。
- **原始查询不带回执。** 它的副本在回执挂上去之前复制。
- **参考查询不被截断。** 无论主 goroutine 已经得出什么结论、是否已经返回，参考查询都走到 sequence 末尾。
- **`timeout` 没有隐藏上限。** 写多少等多少。永远等不满的值（不小于 mosdns 给查询的 5 秒）在加载配置时拒绝，而不是运行时悄悄截短。

### 4.3 代码改动

`plugin/executable/prefer_probe/prefer_probe.go`（新增）

- 两个 quick setup：`prefer_probe`（解析 `<ipv4|ipv6> [timeout]`，校验失败时 mosdns 不启动）和 `probe_done`（不接受参数）。
- `Selector.Exec` 按 `dual_selector` 的 `Exec` 逐段写成。包注释里 "Keeping this in step with dual_selector" 一节列出了全部 6 处不同，每处写了上游怎么做、这里怎么做、原因和影响；其余步骤在代码里标了 "as dual_selector"，上游修那些地方时可以原样同步。6 处不同是：
  1. 结果何时可知：上游只在 sequence 走完时；这里还包括走到 `probe_done` 时。这是插件的目的。
  2. 结果怎么送达：上游是两个 channel 各关一次；这里是 CAS 加一个带缓冲的 channel，因为上报可能重复、可能来自别的 goroutine。
  3. 谁写名字缓存：上游是参考 goroutine 在 sequence 走完时；这里是两个 goroutine 里先看到肯定结果的那个。
  4. 等多久：上游是写死的 500 ms；这里是参数，默认仍是 500 ms。
  5. `select` 的形状：情况和上游相同，但否定结果先到时在外层直接等原始应答（不需要定时器，结果一样），内层拆成独立函数 `awaitVerdict`，使 `Exec` 的栈帧更小。
  6. 原始查询的副本在挂回执之前复制，上游是之后。两种顺序下它都不带回执，先复制只是让这一点一目了然。
- `mosdnsQueryTimeout`：mosdns 给每条查询的 5 秒。它是 `pkg/server_handler/entry_handler.go` 里的私有常量 `defaultQueryTimeout`，所有 server 插件都用默认值，配置里改不了。插件里另写了一份，只用于加载时的校验。

`plugin/enabled_plugins.go`：加一行 import 注册新插件。

`plugin/executable/dual_selector/dual_selector.go`：删掉 `89c7823` 加在 `referenceWaitTimeout` 上的 10 行注释。删完之后这个目录和上游完全一致（`git diff 9cfb7ce -- plugin/executable/dual_selector` 为空）。那段注释说的事情写进了新插件的包注释和 README。

`README.md`：新增 "prefer_probe：和 routeros 配套的 A/AAAA 首选" 一节（写法、`timeout` 和 mosdns 的 5 秒的关系、配套配置、判定表、`probe_done` 加和不加的区别、放置规则、已知问题、开销）；`wait` 一节里原来引用 `dual_selector.go` 注释的那段改成指向新的一节。

### 4.4 行为变化

把配置里的 `prefer_ipv4` 换成 `prefer_probe ipv4`、每个 forward 后加 `probe_done` 之后：

- AAAA 的空应答在参考 A 走到 `probe_done` 时就发出，也就是上游往返的量级，不再跟着路由写入被挡住。
- 500 ms 的超时量的只是参考 A 的 DNS 解析这一段。
- 名字在判断出来的那一刻就被记住，而不是等参考 A 走完。在这之间到来的同名 AAAA 直接得到空应答。
- A 查询的全部行为不变，仍在 `$ros` 里等路由写完再应答。
- 参考 A 仍然触发写路由、仍然填 cache。

判定表（以 `prefer_probe ipv4` 为例，`ipv6` 对称）：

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

`timeout` 和 mosdns 的 5 秒：

- mosdns 给每条查询 5 秒，到点由服务端回 SERVFAIL。`timeout` 从原始应答回来时起算，所以写成 5 秒或更大永远等不满，加载时报错。
- 小于 5 秒的 `timeout` 在原始应答自己回来得很晚时也可能等不满，那时查询以 SERVFAIL 结束。`prefer_ipv4` 的 500 ms 遇到同样情况也是这个结果（见 5.7）。

### 4.5 没有改的

- `routeros` 插件的代码和测试。
- `prefer_ipv4` / `prefer_ipv6`：仍然可用，行为是上游的行为。不改配置的话，本缺陷照旧存在。
- 默认 `timeout` 仍是 500 ms。
- 任何现有的配置文件。

### 4.6 实现过程中做过又撤回的两处

记在这里，免得以后重新走一遍：

- **名字缓存 "一分钟内写过就不重写"**：为了省掉热路径上的一次写。只有同一个名字的 A 查询一分钟内到达多次才有收益，其余情况反而多一次查找，而且和上游行为不同。已撤回，写入和 `dual_selector` 相同。
- **运行时把等待截短到 "离查询截止还剩 200 ms"**：原 plan 的做法，为了 `timeout` 配得很大时仍能把原始应答发出去。它让配置值和实际行为对不上，而且不报任何提示。改成加载时拒绝。

## 5. 验证

### 5.1 测试

`plugin/executable/prefer_probe/prefer_probe_test.go`，23 个测试。测试用真实的 `sequence.ChainWalker` 串起一个可控延迟的假解析节点、`probe_done`、一个像 `$ros` 那样持有 A 应答的节点；有几个用按配置文本构建的真实 sequence、真实的 cache 插件和真实的 fallback 插件。

本缺陷的回归测试：

- `TestDecidesAtProbeDone`：链是 "解析 → `probe_done` → 挡 300 ms"。AAAA 必须在 150 ms 内得到空应答，且此时挡应答的节点还没有放行；之后参考查询仍然走完了那个节点。两种首选类型各一遍。
- `TestConfiguredSequences`：按用户写的配置文本构建主 sequence、cache、`goto` 到解析 sequence、`probe_done`、`goto` 到持有应答的 sequence、`ttl`。带 `probe_done` 时 AAAA 不等持有；同名的 A 照旧被持有；不带 `probe_done` 时 AAAA 等到持有结束。
- `TestTimeout`：带 `probe_done` 时，超时只需覆盖首选类型的解析，和之后持有多久无关。默认值和显式值各测。

和 `prefer_ipv4` 逐项对照的测试（两个插件跑同一条链，比较结果）：

- `TestWithoutProbeDoneBehavesLikePreferIPv4`：不放 `probe_done` 时，持有 0、250、800 ms 三种情况下屏蔽与否、应答时刻都一致。
- `TestCacheSeesTheSameQueriesAsWithPreferIPv4`：带真实 cache（含 lazy cache）的 9 步场景，每一步客户端拿到的应答和到达解析节点的查询数都一致，包括过期后的后台刷新。
- `TestQueryDeadlineEndsTheWaitAsWithPreferIPv4`：查询的截止时间先于超时到达时，两者都返回截止时间的错误。

判定表和各条路径：`TestDecisionTable`（判定表逐行，两种首选类型、带和不带 `probe_done`）、`TestNoPreferredTypePassesWithoutWaitingForTheTimeout`、`TestKnownNameSkipsTheSequence`（6 种学到名字的情况）、`TestPreferredTypeReplyRenewsItsName`、`TestClientGivesUp`（3 个阶段）、`TestAwaitVerdict`、`TestMultiQuestionQueryPassesThrough`、`TestProbeDoneLeavesOtherQueriesAlone`、`TestSubQueriesAreIsolated`、`TestProbeDoneAfterFallback`（真实 fallback 插件，primary 失败和 primary 慢两种）。

并发与资源：

- `TestVerdictTakesTheFirstReportOnly`、`TestVerdictIsClaimedOnce`：8 个 goroutine 同时上报或认领，各 200 轮。
- `TestConcurrentCopiesThroughProbeDone`：参考查询的 8 个副本同时经过 `probe_done`。
- `TestConcurrentQueriesGetConsistentAnswers`：16 路并发、60 个名字、真实 cache，每条查询的结果都必须符合判定表；第二轮在全部 cache 条目过期后换一个不记得任何名字的选择器再跑，使参考查询命中过期条目、触发后台刷新。
- `TestNoGoroutineIsLeft`：200 条查询混合正常、超时、解析失败、客户端取消，然后关闭 sequence，goroutine 数必须回到开始时的值。

配置与常量：`TestQuickSetupArgs`（合法和非法的参数，包括不小于 5 秒的 `timeout`）、`TestMosdnsQueryTimeoutIsWhatServersGiveAQuery`（用所有 server 插件共用的 `server_utils.NewHandler` 建一个处理器，断言它给查询的时间等于插件里的那份 5 秒；上游改了这个值，测试会失败）。

### 5.2 变异测试

在 `d6618c5` 的 `prefer_probe.go` 上逐个人为引入缺陷，各跑一遍测试。脚本是 `repro/mutate.py`，原始输出在 `evidence/mutation-run.txt`。

| 变异 | 引入的缺陷 | 抓到它的测试 |
|---|---|---|
| 1 | `probe_done` 什么都不上报（还原本缺陷） | `TestDecidesAtProbeDone` |
| 2 | 第二次上报不被忽略 | `TestKnownNameSkipsTheSequence` |
| 3 | 原始查询也带着回执 | `TestDecisionTable` |
| 4 | 接受永远等不满的 `timeout` | `TestQuickSetupArgs` |
| 5 | 超时算作 "有首选类型" | `TestWithoutProbeDoneBehavesLikePreferIPv4` |
| 6 | 参考 goroutine 不记名字 | `TestKnownNameSkipsTheSequence` |
| 7 | 主 goroutine 不记名字 | `TestKnownNameSkipsTheSequence` |
| 8 | 肯定结果可以被认领多次 | `TestVerdictIsClaimedOnce` |
| 9 | 名字只记 1 分钟 | `TestPreferredTypeReplyRenewsItsName` |
| 10 | 加载时校验用的上限不是服务端实际给的时间 | `TestQuickSetupArgs` |
| 11 | 首选类型的应答不让名字被记住 | `TestPreferredTypeReplyRenewsItsName` |
| 12 | 参考查询失败算作 "有" | `TestDecisionTable` |
| 13 | 两条子查询都没回来时不理会客户端取消 | `TestClientGivesUp` |
| 14 | 等结果时不理会客户端取消 | `TestQueryDeadlineEndsTheWaitAsWithPreferIPv4` |
| 15 | 等原始应答时不理会客户端取消 | `TestClientGivesUp` |
| 16 | 没有首选类型的名字也被屏蔽 | `TestNoPreferredTypePassesWithoutWaitingForTheTimeout` |
| 17 | 原始应答先回来之后忽略结果 | `TestDecisionTable` |
| 18 | 参考查询在 `probe_done` 处被截断 | `TestDecidesAtProbeDone` |
| 19 | 没有应答时 `probe_done` 也上报 | `TestProbeDoneLeavesOtherQueriesAlone` |
| 20 | 已记住的名字不被使用 | `TestKnownNameSkipsTheSequence` |
| 21 | 忽略 `timeout` 参数 | `TestQuickSetupArgs` |
| 22 | `ipv6` 被当成 `ipv4` | `TestQuickSetupArgs` |
| 23 | 等待被一个隐藏的上限截短 | `TestWithoutProbeDoneBehavesLikePreferIPv4` |

23 种全部被抓到。泄漏测试另外单独验证过：套用变异 2 时 `TestNoGoroutineIsLeft` 报出残留的 goroutine。

### 5.3 竞态与静态检查

在 `d6618c5` 上，Go 1.27.3。原始输出在 `evidence/go-test-and-vet.txt`。

- `go build ./... && go vet ./...`：通过。
- `go test -race -count=1 ./...`（全仓库）：通过。
- `go test -race -count=20 ./plugin/executable/prefer_probe/`：通过。
- `taskset -c 0 go test -race -count=3 ./plugin/executable/prefer_probe/`（只给一个 CPU）：通过。测试里有基于时间的断言，这一项是为了确认它们在慢机器上不会误报；另外在同一个 CPU 上再加一个忙循环抢占时也跑通过 3 遍（没有保存输出）。
- 交叉编译 linux/arm64、linux/mipsle、windows/amd64、darwin/arm64、freebsd/amd64：通过（没有保存输出）。
- 仓库的 CI 用 Go 1.26，本地没有用 1.26 跑过。

### 5.4 性能

**微基准。** `go test -run '^$' -bench . -benchmem -count=10 ./plugin/executable/prefer_probe/`，AMD Ryzen 7 7840HS。两个插件在同一进程里跑同一条链，解析节点耗时为 0。原始输出在 `evidence/bench-prefer_probe-vs-prefer_ipv4.txt`，下表是 10 次的中位数。

| 路径 | `prefer_ipv4` | `prefer_probe` |
|---|---|---|
| A 查询（`BenchmarkPreferredTypeQuery`） | 495.4 ns，12 allocs | 497.4 ns，12 allocs |
| 同上，16 核并行 | 298.6 ns | 299.4 ns |
| AAAA，名字已记住（`BenchmarkKnownNameQuery`） | 409.7 ns，10 allocs | 408.4 ns，10 allocs |
| AAAA，名字未知（`BenchmarkUnknownNameQuery`） | 4701.5 ns，45 allocs，3265 B | 4848.5 ns，47 allocs，3425 B |
| `probe_done` 经过一条普通查询 | — | 2.3 ns，0 allocs |

- 前三条路径做的事和 `prefer_ipv4` 相同，耗时相同。
- 名字未知的 AAAA 多 0.15 µs、2 次分配，是把回执挂到 `qCtx` 键值存储上的成本（首次写入要建 map）。这条路径在真实使用中还包含两次上游往返。

**整个 mosdns 进程。** 名字都已在 cache 里，32 路并发，每项 50 万条查询。两种配置交替各启动 8 个进程，取中位数。这一项用的配置不连交换机：主 sequence 到 cache 为止和真实配置相同，解析节点换成 `hosts` 插件，因为命中 cache 的查询到不了 `$ros`。脚本 `repro/load_matrix.sh`，工具 `repro/dnsload/`，原始输出 `evidence/load-matrix-log-info.txt`（日志级别 info，`query_summary` 每条都写日志）和 `evidence/load-matrix-log-warn.txt`。

| 日志级别 info | `prefer_ipv4` | `prefer_probe` |
|---|---|---|
| A 查询 | 232126 qps，21.98 ms CPU / 千条 | 234937 qps，20.68 ms |
| AAAA（已记住） | 273910 qps，10.93 ms | 273972 qps，10.91 ms |
| A 和 AAAA 各半 | 246322 qps，16.88 ms | 248904 qps，16.21 ms |

| 日志级别 warn | `prefer_ipv4` | `prefer_probe` |
|---|---|---|
| A 查询 | 254287 qps，15.88 ms | 258056 qps，14.66 ms |
| AAAA（已记住） | 274844 qps，10.92 ms | 274689 qps，10.93 ms |
| A 和 AAAA 各半 | 262370 qps，13.65 ms | 264280 qps，13.03 ms |

- 没有下降。AAAA 路径两者一致。
- A 路径 `prefer_probe` 的 CPU 低 6–8%。CPU profile 显示差别在 `runtime.copystack`（每条查询的 goroutine 的栈扩容）：`prefer_ipv4` 下占服务端 CPU 的 18.5%，`prefer_probe` 下 16.4%。原因是 `Exec` 的栈帧更小（4.3 的第 5 点）。这是实现的副作用，不是算法上的优势，换一条 sequence 不一定还在。profile 没有保存。
- 在连着交换机的真实配置上也各跑了一个进程（`evidence/load-on-device-prefer_probe.txt`、`load-on-device-prefer_ipv4.txt`）：`prefer_probe` A 21.6–21.7 万 qps、AAAA 27.1–27.3 万；`prefer_ipv4` A 19.5–19.7 万、AAAA 27.1–27.2 万。单个进程之间 A 路径有约 ±4% 的波动，所以结论以上面 8 个进程的统计为准。

### 5.5 实机：修复前后对比

2026-11-29（UTC），同一台交换机、同一组名字，每次都是重启进程后的冷池。两种配置用的是同一个二进制，只换配置文件（一共用过三个构建，见下面的说明；每个构建都两种配置各跑过）。

| | `prefer_ipv4`（5 次） | `prefer_probe` + `probe_done`（6 次） |
|---|---|---|
| AAAA 耗时中位数 | 502.2–503.2 ms | 1.8–6.1 ms |
| AAAA 耗时最大 | 505.4–506.7 ms | 4.9–85.7 ms |
| 等满超时的名字 | 每次 19 个 | 0 |
| 带记录到达客户端的 AAAA | 每次 4–5 个 | 0 |
| A 耗时中位数 | 579.0–608.7 ms | 547.1–658.5 ms |
| A 耗时最大 | 771.3–794.0 ms | 720.3–856.7 ms |

修复后各次的原始数据：

| 原始数据 | 时刻 | 二进制 | A 中位数 / 最大 | AAAA 中位数 / 最大 |
|---|---|---|---|---|
| `after-prefer_probe-burst_dns-1.txt` | 16:29:08 | 构建 A | 579.9 / 770.2 ms | 5.9 / 85.7 ms |
| `after-prefer_probe-burst_dns-2.txt` | 17:47:29 | 构建 B | 658.5 / 806.7 ms | 2.7 / 6.7 ms |
| `after-prefer_probe-burst_dns-3.txt` | 17:48:20 | 构建 B | 547.1 / 755.4 ms | 1.8 / 4.9 ms |
| `after-prefer_probe-burst_dns-4.txt` | 17:50:27 | 构建 B | 585.0 / 720.3 ms | 2.3 / 5.0 ms |
| `after-prefer_probe-burst_dns-5.txt` | 19:05:42 | `d6618c5` | 624.0 / 795.7 ms | 2.4 / 5.8 ms |
| `after-prefer_probe-burst_dns-6.txt` | 19:38:13 | `d6618c5` | 643.2 / 856.7 ms | 6.1 / 85.7 ms |

- "构建 A"、"构建 B" 是提交前的两个中间版本：A 带着后来撤回的 "一分钟内不重写" 规则和运行时截短，B 只带运行时截短（4.6）。这两处都不影响冷突发里的路径，所以它们的数据和 `d6618c5` 的可以放在一起看；前后对比的结论只用 `d6618c5` 的两次也成立。
- AAAA 最大值里的 85.7 ms 是上游解析那个名字（`carrier.huawei.com`）本身的耗时，它的参考 A 就是这么久才回来。
- 同一进程第二次跑（名字已记住、路由已在）：A 和 AAAA 都在 1–2 ms（`after-prefer_probe-burst_dns-warm.txt`）。

以 `www.huawei.com` 为例对照 2.1 的时间线（`after-prefer_probe-burst_dns-1.txt`、`after-prefer_probe-query-summary-1.log`）：客户端在 4.8 ms 收到空的 AAAA 应答；参考 A（`uqid 48 qtype 1`）仍然走到底，在 755.4 ms 路由写完时结束；客户端自己的 A 在 756.5 ms 返回，带 4 条记录。

并行建连（`burst_hosts.py`，A 一返回就连 443、做 TLS、读响应头）：

| | 墙钟 | TLS 超时 | 重传 |
|---|---|---|---|
| `prefer_ipv4`（`before-prefer_ipv4-burst_hosts.txt`） | 1524 ms | 0 | 0 |
| `prefer_probe`（`after-prefer_probe-burst_hosts-{1..4}.txt`） | 1430–1532 ms | 0 | 0 |

`89c7823` 修掉的 "活动连接被换路" 没有回来：A 查询仍然等路由写完。

其他变体：

- **不放 `probe_done`**（`after-prefer_probe-without-probe_done-burst_dns.txt`）：AAAA 中位数 501.9 ms，19 个等满超时，5 个带记录。和 `prefer_ipv4` 相同，符合设计。
- **`prefer_probe ipv4 1500ms`**（`after-prefer_probe-1500ms-burst_dns.txt`）：AAAA 中位数 2.7 ms，0 个放行。这一次没有碰上 6.2 的情况，所以它只说明带参数的配置在实机上正常工作。

### 5.6 实机：判定表、竞态、资源

- **判定表**（`after-prefer_probe-decision-table-checks.txt`，`d6618c5`）：用真实域名逐行验证，只统计 ANSWER 段。
  - 有 A 的名字（`consumer.huawei.com`、`ipv4.test-ipv6.com`、`ds.test-ipv6.com`、`v4.ipv6-test.com`）：AAAA 是 NOERROR、0 条；A 正常。
  - 只有 AAAA 的名字（`ipv6.test-ipv6.com`、`v6.ipv6-test.com`、`ipv6.master.test-ipv6.com`）：AAAA 带记录返回，第二次查询仍然带记录；A 是 0 条。
  - 不存在的名字：A 和 AAAA 都是 NXDOMAIN。MX 直通。TCP 查询结果和 UDP 相同。
- **竞态**：用 `go build -race` 编译的二进制跑了 3 轮冷启动，其中 2 轮各加 30 万条压测（`race-build-load.txt` 是 `d6618c5` 的那一轮）。日志里 `DATA RACE` 0 次，panic 0 次。
- **资源**：压测前后 goroutine 数 16 → 17 或 18（两种配置相同），退出前 RSS 约 28–30 MB（两种配置相同）。
- 竞态和资源这两项的数字来自 `e2e_cycle.sh` 每轮结束时打印的日志摘要，只在终端上看过，没有保存成文件。
- **收尾状态**：每一轮之后都核对了路由器，默认路由仍是 `0.0.0.0/0 → 192.168.5.1`，comment `mosdns-tmp-analyze` 的路由数为 0，comment `mosdns-jyj` 的路由数为 0。

### 5.7 实际二进制：配置校验和查询截止时间

不连交换机，脚本可以直接重跑。

- `repro/check_config_validation.sh`（`evidence/config-validation.txt`）：5 种合法写法能启动，包括 `4999ms`；10 种错误写法全部拒绝启动并说明原因，包括 `5s`、`10s`、`1h`。
- `repro/check_query_deadline.sh`（`evidence/query-deadline.txt`）：

| 配置 | 原始 AAAA 何时回来 | 应答 | 何时 |
|---|---|---|---|
| `prefer_probe ipv4 2900ms` | 第 2 秒 | NOERROR（原始应答） | 4.91 秒：等满了 2.9 秒，没有被截短 |
| `prefer_probe ipv4 4s` | 第 2 秒 | SERVFAIL | 5.02 秒：mosdns 结束了查询 |
| `prefer_ipv4` | 第 4.7 秒 | SERVFAIL | 5.02 秒：同样 |

### 5.8 验证过程中的一处更正

`e2e_cycle.sh` 的 `checks` 步骤最初统计的是 dig 输出里所有该类型的行，没有限定在 ANSWER 段。上游解析器在缓存未命中时会在 AUTHORITY 和 ADDITIONAL 段带上 NS 和它们的地址，于是有两轮里只有 1 条记录的应答被数成了 4 条、6 条。放行与屏蔽的结论没有受影响，但那几轮 `checks` 的输出没有收进本记录；5.6 用的是修正之后的那一轮。`burst_dns.py` 从一开始就只数 ANSWER 段。

## 6. 已知影响与遗留

### 6.1 修复带来的、预期之内的变化

- **需要改配置才生效。** `prefer_ipv4` 换成 `prefer_probe ipv4`，每个 forward 后加一行 `probe_done`。不改配置，行为和修复前一样。
- **客户端先收到空的 AAAA，再收到 A。** 以前两者差不多同时（或 AAAA 更晚）。A 仍然等路由。
- **`probe_done` 的位置决定判断依据。** 它后面如果有会删改应答记录的节点，判断可能和最终结果不一致；放在 `fallback` 的分支里时上报的是那个分支的答案。README 的 "放置规则和限制" 写了怎么放。

### 6.2 未解决：参考 A 靠重发才拿到应答时，AAAA 会被放行

**现象。** mosdns 的 UDP 上游连接在 1 秒内没有收到应答时会重发一次（`pkg/upstream/transport/conn_traditional.go`，上游代码）。参考 A 的第一个包没有被应答时，它的结果约 1.0 秒才回来；默认 500 ms 的 `timeout` 已经到点，AAAA 应答被原样放行。

22 次冷启动突发里出现 2 次，共 3 个名字：

| 原始数据 | 名字 | 客户端的 A | 参考 A | AAAA |
|---|---|---|---|---|
| `race-build-burst_dns-1-resend.txt` | `bsupport.huawei.com` | 1.001 s | 1.002 s | 559.7 ms 后放行，没有 AAAA 记录 |
| 同上 | `consumer-res.huawei.com` | 1.002 s | 1.003 s | 609.0 ms 后放行，没有 AAAA 记录 |
| `race-build-burst_dns-3-resend-leak.txt` | `id1.cloud.huawei.com` | 380 ms（正常） | 1.002 s | 504.9 ms 后放行，**带 1 条 AAAA 记录** |

- 第一次的日志行在 `race-build-burst_dns-1-resend-query-summary.log`。共用同一组 IP 的另外 3 个名字在 742 ms 路由写完时放行，这两个名字却在 1002 ms 才返回，所以慢的是解析而不是等路由；4 条 A 查询在同一毫秒、整 1.00 秒返回。
- 第二次的日志在归档前被删了，`race-build-burst_dns-3-resend-leak-query-summary.txt` 是当时从日志里提取出来的 4 行，不是原始日志。

**和二进制的关系。**

| 二进制 | 冷启动突发 | 出现重发 |
|---|---|---|
| `go build -race` | 3 | 2 |
| 正常编译 | 19 | 0 |

`-race` 二进制执行慢 5–10 倍。偶然出现这种分布的概率约 1.3%。这指向时序：原因很可能在 mosdns 自己的 UDP 传输代码里，是并发或时序上的问题，慢的时候才暴露，而不在 DNS 服务器或路径上。直接探测上游一直复现不了，也和这个方向一致：

| 探测 | 发法 | 结果 |
|---|---|---|
| `repro/upstream_dup_probe.py` | 每条查询一个套接字，每个名字 2 条 A 加 1 条 AAAA（对照组不带重复的 A） | 共 15750 条，没有一条无应答。其中记录了耗时的 6750 条最慢 88 ms（`upstream-direct-latency.txt`） |
| `repro/upstream_same_socket_probe.py` | 全部查询复用一个套接字，和 mosdns 的发法相同 | 共 5000 条，全部在 1 秒内应答（`upstream-direct-same-socket.txt` 是带重复 A 的 3000 条） |

**没有查明的。** 第一个包为什么没有被应答：是 mosdns 丢掉了已经到达的应答或没有把包发出去，还是上游没回，还是路径上丢了。上表只是线索，没有证实。

**后果。** 和本缺陷相同：客户端拿到 AAAA，并按 `ttl` 抬高后的 TTL 缓存。`prefer_ipv4` 在同样情况下也会放行，它固定等 500 ms。

**处理方向。** 如果确实是 mosdns UDP 传输里的并发问题，应该在那里直接修（给上游代码打补丁），而不是在 `prefer_probe` 里补救。本次没有做，也没有开始查。

在查清之前可以用的办法和只在 `prefer_probe.go` 里能做的补救（都没有做）：

- 配置：`prefer_probe ipv4 1500ms` 能覆盖一次重发。代价是参考 A 完全得不到应答时，AAAA 多等 1 秒才放行；连续两次没被应答时仍会放行。
- 把默认 `timeout` 改成 1500 ms。
- 因超时而放行的应答把 TTL 压短，使后果从几小时缩到几十秒。
- 让客户端自己那条 A 的应答也能作为 "有 A" 的依据（只接受肯定的，否定的仍只认参考 A）。第二次那种情况不会再漏，第一次那种（两条 A 都没被应答）没用。
- 超时后屏蔽而不是放行，做成可选项。

### 6.3 相邻的上游现象：偶发 FORMERR

同名的两条 A 查询同时到达上游解析器时，其中一条偶尔得到 FORMERR，约 5 ms 返回，另一条正常。客户端自己的 A 碰上时会拿不到地址。

- 实机一次：`bsupport.huawei.com` 的客户端 A 得到 rcode 1，4.2 ms（`after-prefer_probe-formerr-query-summary.log`、`after-prefer_probe-burst_hosts-formerr.txt` 里那一行 `ERR no-A`）。
- 不经过 mosdns 直接探测上游复现一次：`carrier.huawei.com`，1500 条里 1 条（`upstream-direct-formerr.txt`）。
- `prefer_ipv4` 的一次基线运行里也出现过一次（`carrier.huawei.com` 的 A，日志没有保存），所以它和 `prefer_probe` 无关：两个插件都会让客户端的 A 和参考 A 同时到达上游。

mosdns 自己的代码里没有生成 FORMERR 的地方。它和 6.2 是不是同一个原因不清楚。本次没有处理。

### 6.4 本次没有处理的

- 默认 `timeout` 没有改，仍是 500 ms。
- 现有的配置文件没有改。
- 每条 AAAA 都补发一条参考 A，不管客户端自己的 A 是不是正在查同一个名字。这是从 `dual_selector` 继承来的做法；要省掉它，需要每条 A 查询进出插件时登记，会给最热的路径加开销。
- 配置里有多个 `prefer_probe` 时各自独立，本次的代码里没有它们之间的任何共享状态。
- 上一份记录 6.3 列的三项（`routeros.timeout` 同时管三件事、写入失败后不重试、离线期间学到的 IP）仍然如故。

### 6.5 验证没有覆盖到的

- `prefer_probe ipv6` 只有单元测试，没有上实机。
- `fallback` 插件只有单元测试（用的是真实插件），没有上实机。
- 没有做小时级的长时间运行。
- 压测只打了命中 cache 的路径。没有对真实上游和交换机做 "名字未知" 路径的压测，避免冲击它们。
- 客户端有 IPv6 时实际走 IPv6 的后果没有实测，测试机没有全局 IPv6 地址。
- CI 用的 Go 1.26 没有在本地跑过。

## 7. 附件

`repro/`

- `burst_dns.py`、`huawei_hosts.txt`：冷启动 DNS 突发，同时发 A 和 AAAA，打印各自耗时和 AAAA 应答条数。
- `e2e_cycle.sh`：一轮冷启动、若干步骤、SIGINT 退出、日志摘要。`burst_hosts` 步骤要用上一份记录 `repro/` 里的 `burst_hosts.py` 和 `waterfall.py`。
- `config-excerpt.yaml`：所用配置里和本缺陷有关的部分，标出了修复前后的区别和两个变体。
- `check_config_validation.sh`、`check_query_deadline.sh`：5.7 的两项，不连交换机。
- `load_matrix.sh`、`dnsload/`：5.4 的整进程压测和压测工具（独立的 Go 模块，不参与仓库的构建）。
- `mutate.py`：变异测试。
- `upstream_dup_probe.py`、`upstream_same_socket_probe.py`：6.2、6.3 里直接探测上游用的脚本。脚本里写死了 LAN 口的名字和上游地址的默认值，换环境要改。

`evidence/`

- `before-prefer_ipv4-burst_dns-{1..5}.txt`、`before-prefer_ipv4-query-summary-1.log`、`before-prefer_ipv4-burst_hosts.txt`：修复前。
- `after-prefer_probe-burst_dns-{1..6}.txt`、`after-prefer_probe-burst_dns-warm.txt`、`after-prefer_probe-query-summary-1.log`、`after-prefer_probe-burst_hosts-{1..4}.txt`：修复后。
- `after-prefer_probe-without-probe_done-burst_dns.txt`、`after-prefer_probe-1500ms-burst_dns.txt`：两个变体。
- `after-prefer_probe-decision-table-checks.txt`：判定表。
- `race-build-burst_dns-{1-resend,2,3-resend-leak}.txt`、`race-build-burst_dns-1-resend-query-summary.log`、`race-build-burst_dns-3-resend-leak-query-summary.txt`、`race-build-load.txt`：`-race` 二进制的三轮，含 6.2 的两次。
- `after-prefer_probe-formerr-query-summary.log`、`after-prefer_probe-burst_hosts-formerr.txt`、`upstream-direct-formerr.txt`：6.3。
- `upstream-direct-latency.txt`、`upstream-direct-same-socket.txt`：6.2 的直接探测。
- `bench-prefer_probe-vs-prefer_ipv4.txt`、`load-matrix-log-info.txt`、`load-matrix-log-warn.txt`、`load-on-device-prefer_probe.txt`、`load-on-device-prefer_ipv4.txt`：性能。
- `config-validation.txt`、`query-deadline.txt`：5.7。
- `go-test-and-vet.txt`、`mutation-run.txt`：5.2、5.3。
