# GitHub CI 审批修复闭环

本文描述如何在 LOOP 中实现“失败分析 → 人工确认 → 最多三轮修复 PR → Checks 验证 → 始终通知”。这里的能力均为通用平台配置，不绑定某个项目或仓库。

## 节点结构

```text
analyze → notify-fix-request → approve-fix → fix（Agent Loop）→ notify-final
   │              │                 │                         ↑
   └──────────────┴─────────────────┴──── always finalizer ───┘
```

- `approve-fix` 使用 `type=approval`，建议 `approvalTimeoutSeconds=300`、`approvalTimeoutAction=approve`、`onRejected=cancel`。拒绝走普通 Run 取消路径，不进入返工。
- `fix` 使用角色的 Agent Loop，`maxIterations=3` 表示**首轮加两次返修**。节点自身的 `maxAttempts` 保持 1，避免把执行器故障与 CI 失败混为一谈。
- `notify-final` 使用 `runPolicy=always`。它是收尾节点，必须有入边，且出边只能指向其他收尾节点。原失败状态不会被成功的通知覆盖。
- 不再使用普通 `edges.when=fail` 表达失败通知，也不使用 `maxReworks` 代替 Agent Loop。

## 修复基线与 PR Checks 门禁

修复节点必须先读取原始事件的 `branch`、`pr_number`、`commit`。原 PR 的 CI 失败必须基于该 PR 的 `headRefOid` 修复：可以从该 HEAD 创建修复分支，并将修复 PR 的目标设为原 PR 源分支；也可以在有明确权限时直接更新原 PR 分支。**禁止只检查默认分支就宣布原 PR 无需修复。** 若怀疑故障已消失，必须重新核对原 PR 当前 HEAD，而不是只比较 `origin/main`。

`scripts/wait-github-pr-checks.py` 优先读取 `fix-result.md` 中明确标记的 `PR 链接` 和完整 `head_sha`，通过 GitHub CLI 轮询该修复 PR 的 Checks。报告可以同时包含 `original_pr_url`，门禁不得误把原始失败 PR 当成修复 PR：

| 退出码 | 含义 | LOOP 行为 |
| --- | --- | --- |
| 0 | 所有检查通过，允许 neutral/skipped | 修复节点成功 |
| 1 | 至少一项检查明确失败 | `onFailure=loop`，进入下一轮修复 |
| 75 | API/超时/无 Checks 超时、head 不一致、取消或未知状态 | `onInconclusive=human`，不修改代码 |

配置示例：

```json
{
  "id": "pr-checks",
  "name": "修复 PR Checks 必须通过",
  "mode": "command",
  "stage": "after_execution",
  "required": true,
  "executionScope": "run",
  "onFailure": "loop",
  "inconclusiveExitCode": 75,
  "onInconclusive": "human",
  "commands": ["python3 -c 'import base64;exec(base64.b64decode(\"经过测试的完整脚本 Base64\"))'"]
}
```

门禁命令需要 `gh` 和 Python 3。保存到 LOOP 角色时使用 Base64 单命令封装，避免多行 heredoc 在 UI/API 保存或命令绑定过程中丢失 Python 缩进；上线前必须对原始脚本执行 `py_compile` 和模拟测试。门禁自身的异常也退出 75，不得触发代码返修。

若 `fix-result.md` 明确写出 `创建或更新状态: skipped`，或存在本次运行生成的 `.skip_merge` / `.skip_repair`，门禁输出 `LOOPFORGE_CHECK_OUTCOME=skipped` 并退出 0，不查询不存在的 PR。显式的 `success` / `failed` 状态优先于标记文件，避免上一轮遗留标记跳过本轮 Checks。真正的修复轮次开始时应清理旧标记。

默认每 30 秒查询一次、30 分钟超时，可用 `PR_CHECKS_INTERVAL_SECONDS` 和 `PR_CHECKS_TIMEOUT_SECONDS` 调整。刚推送的提交暂时没有 Checks 时继续等待，不能误判成功。

每轮修复必须继续更新同一个分支和 PR，并写入新的完整 `head_sha`。禁止创建 `fix/ci-auto-repair-fix-ci-auto-repair-*` 这类嵌套分支。`.github/workflows/loopforge-ci-cd.yml` 已过滤自动修复分支，修复 PR 的失败由当前 Run 监听，不再启动新的根修复 Run。

## 审批超时与取消

- 超时时间持久化为 `NodeRun.approvalDeadline`，由维护循环同时处理 running 和 waiting Run；并行 sibling 不会推迟审批超时。
- 自动批准写入 `gate.timeout_approved`，超时取消写入 `gate.timeout_cancelled`，不会伪装成人工批准。
- 人工取消使用现有 Cancel 收敛子 SOP、Runner 和并行节点，同时保留 decision 产物。
- 飞书卡片使用现有应用 Bot 长连接、账号绑定、项目权限校验及 Attempt/ReworkCount 防重放。`onRejected=cancel` 时显示“拒绝并终止”。

飞书群自定义 Webhook 适合普通通知，但不能接收按钮回调；审批卡片需要飞书应用机器人。官方说明：[卡片交互配置](https://open.feishu.cn/document/feishu-cards/configuring-card-interactions?lang=zh-CN)、[长连接接收回调](https://open.feishu.cn/document/event-subscription-guide/callback-subscription/step-1-choose-a-subscription-mode/configure-callback-request-address?lang=zh-CN)。

## 离线验证

```bash
go test ./internal/domain ./internal/botinteraction
go test ./internal/engine -run 'TestAgentLoop|TestFinalizer|TestApprovalTimeout|TestManualApprovalRejection|TestVerification'
python3 scripts/test-wait-github-pr-checks.py
node --test webtest/tests/flow-approval-policy.test.mjs
```

不要通过真实 PR、真实飞书消息或生产 Run 验证配置；先使用 mock Agent、脚本节点和本地模拟 GitHub CLI。
