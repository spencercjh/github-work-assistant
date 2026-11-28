# 周期同步与逐提交验证

仓库维护者可以用一条规则把上游分支上的改动分批移植到目标版本分支。每期固定上游截止提交。执行者逐项移植和验证，目标仓库用 GitHub 规则集要求独立审批和指定应用发布的检查。规则按目标仓库和分支区分，同一上游可以维护多个目标版本。

## 配置规则

在 `forks` 中添加规则，并为目标仓库配置 `local-edit`、`fork_sync_mode: adapted-batches`、测试命令及所需 GitHub 委托。使用目标仓库的完整本地克隆。执行者至少需要源和目标的读取权限，助手只根据已有委托核验同步分支和 PR 的写操作。[维护规则和写权限](FORK-MAINTENANCE.md#配置维护规则)

以下配置使用通用仓库和分支名。将提交 SHA、时间锚点、命令、检查名称和 GitHub App ID 替换成维护者批准的值。

```json
{
  "id": "product-next",
  "upstream": {"repo": "upstream/project", "branch": "master"},
  "target": {"repo": "example/product", "branch": "sync-next"},
  "local_repository": "/srv/ghraft/repos/product",
  "start_after": "0123456789012345678901234567890123456789",
  "schedule": {
    "anchor_utc": "2026-12-03T02:00:00Z",
    "interval_days": 7,
    "max_first_parent_items_per_pr": 1
  },
  "validation": {
    "mode": "per_commit",
    "profile": "product-regression",
    "timeout_minutes": 60,
    "test_commands": [["/opt/validation/check-product"]],
    "required_target_check": "upstream-sync",
    "check_app_id": 123456
  }
}
```

- `start_after` 是上游第一父链上的排除边界。首次核验完成前，`last_success_upstream_sha` 为空。分支关系、起点和验证模式属于规则身份，调整这些字段时使用新规则 ID。
- `anchor_utc` 使用整秒 UTC 时间。周期为 1 至 365 天，例如每周 7 天、每 15 天一次。每个 PR 可选 1 至 50 个第一父链条目。配置 `queue.max_open_prs` 后，已通过逐提交验证并等待人工的 Ready PR 可以与后续 PR 同时打开。维护规则仍一次验证一个批次。[待审队列](FORK-QUEUE.md)
- `test_commands` 可针对规则覆盖仓库测试命令。维护者从可信环境提供回归入口，覆盖目标分支需要保留的行为。超时覆盖整次验证，默认 15 分钟，最大 120 分钟。候选代码在独立工作树运行，运行环境应隔离服务凭据。
- 初次试点可省略 `schedule`，从已配置的起点手工运行 `start-sync-batch`。已有手工批次时，先完成该批次，再由例行采集开启到期窗口。尚未手工开批时，启用周期后由例行采集选取首批。目标分支和规则集由仓库维护者建立。

## 配置 GitHub 合入检查

为目标分支启用 GitHub 规则集，要求通过 PR 合入、至少一次审批、提交变化后撤销旧审批、最后一次推送由其他人审批，以及分支须与最新目标同步。设置 `required_target_check` 为必需检查，并指定 `check_app_id` 对应的 GitHub App。维护者还需核对规则集的绕过名单和分支保护，保持目标历史连续。助手在推送和开 PR 前读取目标分支的实际生效规则。[GitHub 规则集设置](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets)

必需检查由目标仓库信任的 GitHub App 发布。App 持有独立的检查写权限，由仓库维护者运行在候选代码权限之外。接入时让 App 从可信的验证结果读取 `target_check`，核对当前 PR 的仓库、源分支、目标分支、head、实时目标 SHA 和预计合入树。按维护者的策略验证每项来源、跳过审批和回归证据。随后在候选 head 上发布名称匹配的 Check Run，将 `target_check.external_id` 原样填入 `external_id`。该值绑定仓库、分支、head、目标、文件树、指引版本和来源清单摘要。PR 正文提供审阅材料，检查发布端从受信验证端取得证据。[GitHub Check Runs 接口](https://docs.github.com/en/rest/checks/runs)

使用该 App 发布的统一检查作为分支门槛。必需的子作业缺失、跳过、失败或已过期时，统一检查应返回失败。GitHub 的通用必需检查会接受 `skipped` 和 `neutral`，助手在合入预检和合入登记时只接受指定 App 最近一次完成且 `conclusion=success` 的精确匹配结果。[GitHub 必需检查语义](https://docs.github.com/en/pull-requests/how-tos/merge-and-close-pull-requests/troubleshooting-required-status-checks)

沿用仓库现有 CI 时，设置 `validation.native_ci: true`，并填写该 CI 的检查名称和 App ID。GitHub 按规则集验证评审和 CI，助手另行保存逐提交证明。此模式要求对应 App 最近一次检查在当前测试 head 上完成且成功，GitHub 检查本身只证明 CI 结果。队列重建或切换 PR 目标后，需在当前 head 和目标上重新触发 CI。

## 开批和移植

1. 到期后，例行采集按规则记录计划时点、起点、上游截止 SHA、本期批量和调度策略摘要。当期未完成时，后续采集继续使用原截止 SHA。停机错过多期时，恢复后的下一期使用最近一个计划时点和恢复时观察到的上游头。
2. 使用当前事件准备工作树。按 `fork.batch_sources` 和 `mapping_file` 的顺序填写来源。合并提交引入的侧枝提交先按依赖顺序移植，最后核对合并本身引入的冲突解决和额外差异。重复进入主线的侧枝提交只记一次。
3. 每个 `ported` 条目对应一个适配提交，填写完整 SHA 的 `Upstream-Commit` trailer。运行 `test-worktree`。验证按适配提交逐个创建临时工作树并执行回归，记录父提交、文件树和日志摘要。任何中间树失败都会使整次验证失败。
4. 用通过的证明执行 `check-github-action`。创建 PR 时使用完整的 `pr_body_file` 来源段落。合入后用 `record-work-result --outcome merged` 确认已合入的父提交、文件树和可信检查，并推进连续位置。下一批从该位置继续。[准备工作树和合入后的登记](FORK-MAINTENANCE.md#分批适配有较多定制的仓库)

对于 `already-present` 或 `not-applicable`，在清单中写明依据。程序会提示待审批的目标 SHA 和 `mapping_sha256`。独立维护者复核后，在可信配置的 `validation.skip_approvals` 中写入 `target`、`mapping_sha256` 和 `review`。清单中任一条目的依据、状态或适配 SHA 改变时，需要新的审批。若全批均为已审批的跳过项，测试当前目标树后使用 `record-work-result --outcome accounted`。该操作需要尚无同步远端分支或 PR，并原子保存报告与连续位置。

## 恢复中断

- 上游改写导致已固定的提交离开第一父链时，采集停止并在 `status` 的 `fork_errors` 显示原因。维护者先核对范围，再决定恢复上游历史或建立新规则。
- 验证失败时，修正适配并重跑。目标已推进时，基于新目标重试同一源范围。串行规则对已撤销的批次使用 `restart-sync`，队列规则使用 `rebuild-sync-batch`。重建后的 PR 需重新跑 CI 和接受评审。[重建队列批次](FORK-QUEUE.md#前序变化和重建)
- 周期、批量和锚点配置用于后续窗口。更改或移除 `schedule` 后，当前批次可继续使用原有验证证明。移除 `schedule` 会暂停周期选批。已完成窗口可以转为手工开批，仍有待核验来源的窗口在重新启用后继续。完成轮次的归档保留验证记录、证据摘要和提交标识。PR 正文和讨论按普通快照及事件的留存策略处理。
