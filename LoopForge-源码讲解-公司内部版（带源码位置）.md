# LoopForge 源码讲解

---

## 一、LoopForge 主要是什么

LoopForge 就是一个**让团队用 AI 写代码的平台**。但它不是 chatbot 那种聊一句算一句的，它想解决的是：**AI 写代码能不能稳定、可重复、可追溯。**

我们内部用它主要有两种方式：

- **聊天模式**：你在网页上跟 Main Bot 说“帮我改个 bug”，它开一个 Docker 沙箱，把代码拉下来，让 AI 去改，最后输出 PR。
- **SOP 模式**：把“改 bug”这件事固化成一个标准流程，第一步分析、第二步改代码、第三步写测试、第四步人工审批。以后谁要改类似 bug，都按这个流程跑。

围绕三个问题展开：源码怎么分层、数据流怎么走、关键机制怎么设计的。 

---

## 二、代码整体长什么样

### 2.1 五层结构

LoopForge 的代码可以分成五层，从上到下是这样的：

```mermaid
flowchart TD
    subgraph 交互层
        A[web 前端]
        B[HTTP API]
        C[MCP server]
        D[gate MCP]
    end
    subgraph 编排层
        E[engine<br/>调度 + 状态机 + lease + 审批]
    end
    subgraph 执行层
        F[runtime<br/>沙箱]
        G[runner<br/>执行机]
    end
    subgraph 工具层
        H[managedcli<br/>CLI 适配]
        I[mcpclient<br/>外部工具]
    end
    subgraph 持久层
        J[repo<br/>MySQL]
        K[migrations]
    end
    A --> B
    B --> E
    C --> E
    D --> E
    E --> F
    E --> G
    F --> H
    F --> I
    G --> H
    G --> I
    E --> J
    J --> K
```

这个分层的好处是：每一层都只依赖下面一层。你想换前端，不影响 engine；想新增一个 AI CLI，不影响 SOP 调度；想换个数据库，理论上只要把 repo 层换了就行。

### 2.2 为什么进程要拆成好几个

你们看 `cmd/` 目录下有这么多入口：

- `cmd/agentflow`：主进程，跑 API 和 SOP worker
- `cmd/agentflow-runner`：执行机，跑在用户机器或 CVM 上
- `cmd/agentflow-mcp`：对外暴露 MCP 能力
- `cmd/agentflow-gate-mcp`：专门处理审批结果
- `cmd/loopforge-account`：账号服务

主进程的入口在 `cmd/agentflow/main.go:55`，这里会解析 role（`api`/`worker`/`all`），然后创建 `repo.Store` 和 `engine.Engine`。runner 的入口在 `cmd/agentflow-runner/main.go:27`，它启动一个 daemon 连接控制平面。

为什么搞这么复杂？

**第一个原因：执行不能和 API 抢资源。**

SOP 一个节点可能跑半小时，期间要拉 Docker 镜像、装 npm 包、跑测试。如果和 API 一个进程，前台网页就卡死了。所以在 `cmd/agentflow/main.go:180` 附近，会根据 role 决定这个进程要不要执行 SOP。

**第二个原因：凭证不想上传到服务器。**

很多 AI CLI 需要登录，比如 CodeBuddy、Claude Code。我们让 `agentflow-runner` 跑在用户的笔记本上，登录态存在本地，控制平面只下发任务描述。这样用户的 token 不用交给我们服务器。

**第三个原因：MCP 是协议入口，独立出来好维护。**

后面会讲 MCP，简单说就是一种让 AI 调用外部工具的标准。把 MCP server 单独一个进程，可以独立升级、独立扩容。`cmd/agentflow-mcp/main.go:12` 就一句话，调用 `mcpserver.ServeRemoteStdio`。

---

## 三、几个最核心的抽象

### 3.1 Run：一次执行的容器

Run 是 LoopForge 里最核心的概念，在 `internal/domain/run.go:10`。它可以是：

- 一次 SOP 的执行
- 一个聊天工作区
- 一次被持久化的、可追溯的上下文

一个 Run 里包含：

- 跑的是哪个 SOP / workspace 定义（`WorkflowSnapshot`）
- 输入是什么（`Input`）
- 哪个项目、谁负责的（`ExecutionContext`）
- 所有节点执行到什么状态了（`Nodes map[string]*NodeRun`）
- 事件、日志、产物、token 消耗

`internal/domain/run.go:46` 定义了 `RunKindWorkspace`，用来区分聊天工作区和 SOP。`run.go:118` 的 `HasActiveNode()` 用来判断 run 里还有没有正在跑的节点。

**关键设计：Chat 和 SOP 在底层是同一种东西。**

聊天模式也会创建一个 Run，只是类型叫 workspace。SOP 执行也是 Run。这样 Requirement（需求）可以同时关联这两种工作方式，成本统计、交付统计都统一了。

### 3.2 Node：执行的最小单元

SOP 里有四种节点，定义在 `internal/domain/workflow.go:53` 的 `WorkflowNode` 里：

- **agent 节点**：调用 AI 角色干活
- **script 节点**：跑一段 shell 或 python
- **approval 节点**：停下来等人审批
- **sop 节点**：嵌套另一个 SOP

每个节点运行时对应一个 `NodeRun`，定义在 `internal/domain/run.go:146`。`NodeRun` 里记录了状态（`pending` / `running` / `succeeded` / `failed` / `waiting_approval` / `cancelled`）、尝试次数、开始结束时间、产物、错误信息。

节点之间的关系是 DAG，不是线性脚本。比如下面这个 SOP：

```mermaid
flowchart LR
    A[设计] --> B[写代码]
    A --> C[写测试]
    B --> D[代码审查]
    C --> D
    D --> E[人工审批]
    E --> F[合并MR]
```

写代码和写测试都依赖设计完成，它们可以并行跑。源码里每次调度都会算当前哪些节点“就绪”了，然后一起启动。这个逻辑在 `internal/engine/node_execute.go:16` 的 `execute()` 函数里。

### 3.3 Agent / Skill / Executor：角色、技能、执行器

这三个东西是拆开的，定义在 `internal/domain/agent.go`：

- **Agent（角色）**：`AgentDefinition`，在 `agent.go:98`。定义“你是谁、你干什么、你遵循什么规则”。
- **Skill**：挂在 `AgentDefinition.Skills` 里，是可复用的能力。
- **Executor（执行器）**：`ExecutorDefinition`，在 `agent.go:186`。真正跑 AI CLI 的东西。

支持的 CLI 列表在 `internal/managedcli/providers.go:25` 的 `providerSpecs` 里，包括 codex、claude-code、codebuddy、cursor、opencode、kimi、dsh、pi、agy 等。

为什么要拆？

**举个例子：** 我们有一个“代码审查者”的 Agent，它本来绑定 CodeBuddy。后来我们发现 Claude Code 做 review 效果更好，那只需要把 Executor 从 CodeBuddy 换成 Claude Code，Agent 和 Skill 都不用动。

再比如“运行测试”这个 Skill，review Agent 可以用，开发 Agent 也可以用，不需要每个 Agent 都写一遍。

### 3.4 Sandbox：隔离的工作区

Sandbox 在源码里是一个很简单的接口，定义在 `internal/runtime/runtime.go:215`：

```go
type Sandbox interface {
    ID() string
    Workspace() string
    Exec(ctx context.Context, command CommandSpec, sink EventSink) (string, error)
    Close(ctx context.Context) error
}
```

它就是：一个工作区，能执行命令，能关闭。底层可以是 Docker、本地进程、seatbelt、bwrap，上层不关心。

创建和复用 sandbox 的逻辑在 `internal/runtime/sandbox_manager.go:21` 的 `NewManagerWithLimit` 和 `:54` 的 `AcquireRun`。Manager 用一个带缓冲的 channel 控制并发数，避免同时跑太多 sandbox 把机器压垮。

对于一次 SOP run，多个节点通常复用同一个 sandbox 和同一个 workspace。这样后面的节点直接在前面的节点改过的代码上继续工作，不用每次都重新 clone 仓库。

Docker sandbox 的实现里有 `execGate sync.RWMutex`，在 `internal/runtime/sandbox_docker.go:109` 的 `Exec()` 里。它的作用是：当某个命令因为 Docker cwd 问题需要重建容器时，写锁会等待当前正在执行的命令完成，避免在命令执行过程中 `docker rm` 容器。这个细节说明源码对并发安全考虑得很细。

---

## 四、Chat 流程完整走一遍

现在我们来走一条完整的数据流。假设用户在网页上发了一句话：“帮我修一下登录接口的 bug”。

### 4.1 时序图

![](/home/hy/snap/marktext/9/.config/marktext/images/2026-12-11-14-26-36-image.png)

### 4.2 关键步骤讲解

**第一步：请求进来**

前端调用 `POST /api/assistant/chat`，路由注册在 `internal/httpapi/server.go:323`，处理函数是 `internal/httpapi/assistant.go:100` 的 `assistantHandlers.chat()`。

这里会做：

- 登录校验
- 消息格式校验（最后一条必须是 user，内容不能为空）
- 项目存在性校验
- 会话权限校验

**第二步：确定执行目标**

系统要决定：

- 用哪个 AI CLI
- 用哪个模型
- 在本地跑还是发到远程 runner
- 是否需要用 runner 本地登录态

这些选择会固定在会话上，同一个会话不能中途换执行机。相关逻辑在 `assistant.go:100` 后面一段。

**第三步：创建 Generation**

一次 AI 回复叫一个 Generation。系统会创建一个运行记录，然后启动 `internal/httpapi/assistant_generation.go:312` 的 `executeGeneration()`。

这里有两个很重要的后台 goroutine：

1. **workspace lease 续租**：如果这次聊天绑定了一个 workspace，每 500ms 续租一次。如果续租失败，说明 workspace 被别的会话抢走了，当前生成必须停。相关代码在 `assistant_generation.go:312` 开头。
2. **generation watcher**：每 500ms 检查用户有没有点取消、有没有发新消息、有没有被替换。相关代码也在 `assistant_generation.go:312` 附近。

所以 Chat 不是普通 HTTP 请求，它是一个**有生命周期、有并发控制、可被中断的长流程**。

**第四步：调用 AI**

`executeGeneration()` 最终会通过一个内部 gin router 调用 chat handler 的业务逻辑：

- 加载会话历史
- 加载项目上下文、issue、相关 SOP
- 构造 system prompt 和 user prompt
- 如果有 workspace，把当前代码状态加进去
- 通过 `conversationExecutor` 执行

**第五步：执行命令**

`conversationExecutor` 在 `internal/httpapi/assistant_process.go:51`，根据执行模式走两条路：

- **Platform 模式**：在控制平面本地调用 `runtime.ConversationProcessPool.Handle`，创建/复用 sandbox，执行 CLI。
- **Runner 模式**：通过 `runnerControls` 把请求转发到远程 runner，runner 在本地执行 CLI。

真正执行 CLI 的是 `internal/runtime/runner.go:24` 的 `ExecutorRunner.Run()`。

### 4.3 一个容易忽略的点：workspace lease

这里要重点说一下 workspace lease。因为同一个 workspace 可能被多方同时访问：

- 用户在网页聊天
- SOP 某个节点在跑
- 用户通过 IDE 直连 workspace

如果没有 lease，就会写冲突。我们的做法是：

- 每次 generation 开始前申请 workspace token，有效期内独占
- generation 结束后释放
- 写文件前校验 `expectedSha256`，如果被人改过就报错

这个机制在 `engine.RenewConversationWorkspaceUse()` 和 `engine.EndConversationWorkspaceUseAsync()` 里实现，具体可以翻 `internal/engine/conversation_workspace.go`。

---

## 五、SOP 流程完整走一遍

现在讲 SOP。假设用户在前端选了一个“后端 bug 修复 SOP”，点了运行。

### 5.1 时序图

![](/home/hy/snap/marktext/9/.config/marktext/images/2026-12-11-14-28-07-image.png)

### 5.2 启动阶段

`POST /api/runs` 进来后，路由在 `internal/httpapi/server.go` 注册，处理函数是 `internal/httpapi/runs.go:71` 的 `runsHandlers.runs()`。

它会做一堆校验：

- 用户有没有项目写权限
- SOP 是不是这个项目的，或者是不是共享模板
- 如果是通用模板，有没有绑定仓库
- 责任人是谁

校验通过后调用 `internal/engine/run_start.go:37` 的 `engine.Start()`，最终走到 `run_start.go:61` 的 `StartWithRepositoriesContext()`。

这个函数干的事：

1. 加载 SOP 定义
2. 如果是通用模板但没指定项目，直接报错
3. 解析 sandbox profile 和资源
4. 生成 Run ID
5. 给仓库分配工作分支
6. 决定是本地执行还是 runner 执行
7. 创建 Run 记录
8. 如果当前进程负责执行，给这个 Run 打上 lease

### 5.3 主调度循环

真正的调度在 `internal/engine/node_execute.go:16` 的 `engine.execute()` 里。这个函数是一个大循环，核心逻辑：

```
while run 还没结束:
    算一下当前哪些节点就绪了
    把这些节点并发启动
    等某个节点完成或被唤醒
    检查用户有没有点取消/暂停
    如果所有节点都跑完了，判断是成功、失败还是等审批
```

这里有一个很重要的设计：**节点不是按顺序一个个跑的，而是每次动态算“谁的前置条件满足了”，然后一起跑。**

比如这个图：

```mermaid
flowchart LR
    A[设计] --> B[写代码]
    A --> C[写测试]
    B --> D[审查]
    C --> D
```

设计完成后，写代码和写测试会同时启动。源码里用 `readyNodes(wf, r)` 算，用 goroutine 并发执行，用 `sync.WaitGroup` 和 channel 协调。

### 5.4 节点执行

`internal/engine/node_execute.go:316` 的 `executeNode()` 根据节点类型走不同分支：

**agent 节点：**

1. 加载 Agent 定义
2. 解析用哪个 Executor（`node_execute.go:239` 的 `resolveNodeExecutor()`）
3. 检查 sandbox 要求
4. 绑定 sandbox
5. 拼 prompt
6. **在 prompt 末尾强制追加 `submit_gate_result` 指令**
7. 调用 `internal/runtime/runner.go:24` 的 `ExecutorRunner.Run()`
8. 读取 gate result，决定下一步

**script 节点：** 就是执行一段脚本，看退出码。

**approval 节点：** 状态置为 `waiting_approval`，run 状态置为 `waiting`，等人审批。

**sop 节点：** 启动子 Run，递归执行另一个 SOP。实现在 `internal/engine/sop_node.go:18`。

### 5.5 为什么一定要调用 submit_gate_result

这是 LoopForge 很重要的一个设计。AI 不能只靠输出文本说“我完成了”，它必须调用工具 `submit_gate_result`，提交四种结果之一：

- **pass**：完成了，继续下游
- **rework**：有问题，要打回上游某个节点
- **fail**：本节点失败，流程终止或按配置处理
- **human**：需要人确认

为什么强制工具调用？

因为大模型输出是自由的。如果让它自己说完成，它可能在没完成时就说完成，也可能完成后还继续啰嗦。工具调用把“判断结果”和“调度控制”分开了：AI 只负责判断，engine 负责根据结果调度。

这个设计在 `internal/engine/gate_submit.go:1` 实现。`readGateResult()` 读取 JSON 结果，`applyGateResult()` 决定下一步怎么走。

---

## 六、几个关键机制

### 6.1 Lease 机制：系统容错的根基

SOP 一个节点可能跑几小时，我们不能用数据库事务挂这么久。LoopForge 用的是 lease 机制。

每个正在执行的 Run 都有：

- `OwnerInstanceID`：哪个 worker 在跑
- `LeaseUntil`：lease 什么时候过期
- `Generation`：第几代执行者，防止旧 worker 误操作

执行循环每 `leaseTTL/3` 时间续租一次，代码在 `internal/engine/run_recovery.go:83` 的 `renewRunLease()`。如果续租失败，当前 worker 退出执行；如果 lease 过期，其他 worker 的恢复逻辑会认领这个 Run。

```mermaid
sequenceDiagram
    participant W1 as Worker A
    participant DB as MySQL
    participant W2 as Worker B

    W1 ->> DB: 获取 Run lease
    loop 每 10 秒
        W1 ->> DB: renew lease
    end
    Note over W1,DB: Worker A 崩溃
    DB -->> W2: lease 过期
    W2 ->> DB: 认领 Run
    W2 ->> W2: 恢复执行
```

系统启动时的恢复逻辑在 `internal/engine/run_recovery.go:107` 的 `ResumeInterruptedRuns()`。

Lease 解决了几类故障：

- worker 崩溃
- worker 被重启
- 网络分区
- 手动迁移

### 6.2 Sandbox 生命周期

Sandbox 不是一次性的，它的生命周期和 Run 绑定：

```mermaid
flowchart LR
    A[Run 启动] --> B[创建/复用 Sandbox]
    B --> C[多个节点复用 workspace]
    C --> D[Run 结束]
    D --> E[保留 workspace 一段时间]
    E --> F[清理删除]
```

为什么保留一段时间？因为用户可能要进去看、要 retry、要调试。但容器要删掉，因为容器里可能装满了缓存和安装的东西，状态不确定。

`internal/runtime/sandbox_manager.go:108` 的 `DestroyRun()` 彻底删除 workspace 和容器；`DiscardRunContainer()` 只删容器保留 workspace，用于 retry 时复用 checkout。

Docker sandbox 的清理还有个细节：它不是看内存里的状态，而是直接按容器名 `docker rm -f`。因为 worker 可能重启，内存状态是新的，但 Docker daemon 里还留着旧容器。按名字清理能避免泄漏。这个逻辑在 `internal/runtime/sandbox_docker.go:48`。

### 6.3 Runner 模式

Runner 是执行机的抽象。它的价值有三点：

1. **凭证不外流**：用户 CLI 登录态存在自己 runner 上
2. **弹性扩展**：可以有一堆 runner 组成 pool，任务排队认领
3. **异构环境**：不同 runner 可以装不同 CLI、不同模型

`cmd/agentflow-runner/main.go:27` 启动一个 daemon，`internal/runner/daemon.go:151` 的 `Run()` 是主循环，`internal/runner/daemon.go:509` 的 `claimTaskUncoordinated()` 负责认领任务，`:542` 的 `executeTask()` 执行任务。

Cloud runner pool 的逻辑在 `internal/engine/cloud_pool.go`。

### 6.4 审批门

审批门是一等公民，不是附加功能。

```mermaid
flowchart LR
    A[节点执行完成] --> B{需要审批?}
    B -->|是| C[状态置 waiting_approval]
    C --> D[用户点击 approve/reject]
    D --> E[engine 恢复调度]
    B -->|否| F[继续下游]
```

用户点击 approve 后，调用 `internal/httpapi/runs.go:175` 的 `runsHandlers.run()`，最终走到 `internal/engine/run_ops.go:140` 的 `engine.Approve()`。Reject 在 `run_ops.go:271`。

审批结果会持久化，可追溯。Reject 时可以指定打回到哪个上游节点。

### 6.5 恢复与重试

系统启动时会跑 `internal/engine/run_recovery.go:107` 的 `ResumeInterruptedRuns()`，扫描所有 live 状态的 Run，尝试认领并恢复。

恢复时，正在执行的节点会被重置为 pending，但保留 `ResumeSessionID`，这样 AI CLI 可以续接之前的会话。这个逻辑在 `internal/engine/lifecycle.go`。

还有一个很细的点：**cancel 后重试要恢复兄弟节点。** 如果两个并行分支一起被取消，只恢复其中一个，另一个永远停在 cancelled，run 就 settle 不了。所以 `internal/engine/run_ops.go:437` 的 `retryContext()` 会扫描所有 cancelled 的兄弟节点一起 revive。

---

## 七、一些设计取舍

### 7.1 为什么保留 agentflow 这个模块名

你们看源码里 import 路径都是 `agentflow/internal/...`，不是 `loopforge/internal/...`。因为我们这个项目是从 upstream agentflow fork 出来的。

保留原模块名是为了减少同步上游时的 merge conflict。如果全改成 loopforge，每次同步上游所有 import 路径都会冲突。环境变量也是 `AGENTFLOW_*`，一个道理。

### 7.2 为什么用 JSON 字段存 Run 和 Node

Run、NodeRun、AgentDefinition、WorkflowDefinition 都直接序列化成 JSON 存数据库。好处是：

- 领域模型可以灵活演进，不用每次加字段都改表
- 一次查询带出完整 Run 状态，避免大量 join
- 适合“一个 Run 就是一个复杂文档”的语义

坏处是对 JSON 做条件查询麻烦。我们的做法是用 MySQL JSON 函数，代码在 `internal/repo/repo.go` 开头可以看到 `sqlJSONText` 和 `sqlPayloadJSONText`。测试时用 sqlite 兼容。

### 7.3 控制平面和执行平面分离

这个前面讲过，但值得再强调。控制平面管状态、调度、审批、统计；执行平面管 sandbox、CLI、git。这种分离是系统能稳定运行、能支持 runner 模式、能保证凭证安全的基础。

---



---

## 九、总结

LoopForge 的源码可以总结成三句话：

1. **分层清晰**：交互、编排、执行、工具、持久五层，每层职责单一。
2. **状态驱动**：用 Run + Node + lease 组成状态机，而不是长事务，支撑了长时间执行和容错。
3. **可插拔**：Sandbox、Executor、Tracker、Runner 都是接口，新增能力不需要动核心调度。

它的核心设计哲学是：**不是让 AI 替代人，而是让 AI 在一个可控、可重复、可审计的框架下帮人干活。**

---

## 附录：分享时可以同步打开的文件

如果想现场翻代码，建议按顺序打开：

1. `cmd/agentflow/main.go:55` — 主进程启动
2. `cmd/agentflow-runner/main.go:27` — runner 启动
3. `internal/domain/run.go:10` — Run 定义
4. `internal/domain/run.go:146` — NodeRun 定义
5. `internal/domain/agent.go:98` — AgentDefinition
6. `internal/domain/agent.go:186` — ExecutorDefinition
7. `internal/domain/workflow.go:53` — WorkflowNode
8. `internal/domain/workflow.go:137` — WorkflowEdge
9. `internal/engine/engine.go:28` — Engine 结构
10. `internal/engine/engine.go:92` — Engine.New
11. `internal/engine/run_start.go:37` — engine.Start
12. `internal/engine/run_start.go:61` — StartWithRepositoriesContext
13. `internal/engine/node_execute.go:16` — engine.execute 主循环
14. `internal/engine/node_execute.go:316` — executeNode
15. `internal/engine/run_recovery.go:14` — ownsRun
16. `internal/engine/run_recovery.go:83` — renewRunLease
17. `internal/engine/run_recovery.go:107` — ResumeInterruptedRuns
18. `internal/engine/run_ops.go:140` — Approve
19. `internal/engine/run_ops.go:271` — Reject
20. `internal/engine/run_ops.go:437` — retryContext
21. `internal/engine/gate_submit.go:1` — gate result 处理
22. `internal/runtime/runtime.go:215` — Sandbox 接口
23. `internal/runtime/sandbox_manager.go:21` — NewManagerWithLimit
24. `internal/runtime/sandbox_manager.go:54` — AcquireRun
25. `internal/runtime/sandbox_docker.go:22` — dockerSandbox
26. `internal/runtime/sandbox_docker.go:48` — Close
27. `internal/runtime/sandbox_docker.go:109` — Exec
28. `internal/runtime/runner.go:17` — ExecutorRunner
29. `internal/runtime/runner.go:24` — Run
30. `internal/runner/daemon.go:65` — Config
31. `internal/runner/daemon.go:102` — New
32. `internal/runner/daemon.go:151` — Run
33. `internal/runner/daemon.go:509` — claimTaskUncoordinated
34. `internal/runner/daemon.go:542` — executeTask
35. `internal/httpapi/server.go:117` — NewWithNotificationsAndBackground
36. `internal/httpapi/server.go:323` — /api/assistant/chat 路由
37. `internal/httpapi/assistant.go:100` — chat handler
38. `internal/httpapi/assistant_generation.go:312` — executeGeneration
39. `internal/httpapi/assistant_process.go:51` — conversationExecutor
40. `internal/httpapi/runs.go:71` — runs handler
41. `internal/httpapi/runs.go:156` — StartWithRepositoriesContext 调用
42. `internal/httpapi/runs.go:175` — run control APIs
43. `internal/tracker/service.go:20` — Service 结构
44. `internal/tracker/service.go:86` — NewService
45. `internal/tracker/merge_mr.go:28` — EnsureAndMergeBranchMR
46. `internal/tracker/merge_mr.go:140` — FindBranchMR
47. `internal/repo/repo.go:1` — repo 包说明
48. `internal/repo/repo.go:85` — 各 domain repo 定义
49. `internal/repo/repo.go:133` — Store 组合
50. `internal/managedcli/providers.go:25` — providerSpecs
