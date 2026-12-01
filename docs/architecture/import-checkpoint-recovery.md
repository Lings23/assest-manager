# 批量导入断点续跑

正式导入首次执行时，Worker 把整份 CSV 的规范化数据登记到 `task_report.import_rows`。此后的重试直接分页读取这张表里的待提交行。任务库用 `committed_at` 记录已确认的行，资产服务用 `(task_id, row_key)` 保证同一行重放时只创建一份资产和版本。

## 检查点如何写入和读取

1. **登记整份文件。** 用户确认预检通过后，正式导入才入队。Worker 拿到租约后检查 `import_rows_registered`。首次登记时读取并校验 CSV，用 `COPY` 写入临时表，再按 `(task_id, row_number)` 合并到任务行表并保留已有的 `committed_at`。每行保存 `row_number`、`row_key` 和规范化后的 JSONB `payload`。整份数据、总行数和登记完成标记在同一个事务提交。登记事务失败时，下一次执行重新读取 CSV。登记成功后，后续执行可以直接从任务行表恢复。
2. **按行号分页发送。** 查询条件为 `task_id = $1 AND row_number > $2 AND committed_at IS NULL`，按 `row_number` 排序，通过 `(task_id, row_number)` 主键翻页。每页最多读 500 行，再根据资产服务返回的行数和 JSON 请求体大小上限切分 HTTP 批次。每次发送都沿用已保存的 `<task_id>:<row_number>` 和 `payload`。
3. **收到成功响应后打标。** Worker 只更新该批实际发送且 `committed_at` 仍为空的行，并用本次更新行数增量更新 `import_committed_rows` 和进度。两项更新在一个事务提交。任务结束前对账实际打标行数，等于登记总行数才写入 `succeeded` 和 Inbox，事务提交后 ACK 消息。

[任务行登记、分页和打标](../../platform/internal/taskcenter/store_execution.go#L273) · [Worker 导入循环](../../platform/internal/taskcenter/worker.go#L530) · [资产请求分批](../../platform/internal/taskcenter/import_batch.go#L36)

部署时由 `task-report-service --migrate-only` 应用任务库迁移。`004` 增加总行数和已提交行数，`005` 增加登记完成标记，并根据已经完整登记的任务行为存量未完成任务补建检查点。单独的布尔标记也能区分尚未登记的任务和登记成功的零行文件。[进度迁移](../../platform/internal/taskcenter/migrations/004_import_progress.sql) · [检查点迁移](../../platform/internal/taskcenter/migrations/005_import_checkpoint.sql)

## Worker 强杀到接管

Worker 默认持有 **60 秒**租约，每 **20 秒**续租。各 Worker 的恢复循环每 **5 秒**扫描过期租约。有重试额度时，恢复事务清除旧执行权、增加 `dispatch_version`，并写入延迟重试 Outbox。`attempt` 在新 Worker 成功认领时增加。续租、打标和完成都要求当前执行 token、Worker ID、派发代次匹配，且租约按数据库时间仍有效。[租约配置](../../compose.yaml#L189) · [认领与恢复](../../platform/internal/taskcenter/store_execution.go#L19) · [恢复循环](../../platform/internal/taskcenter/recovery.go#L11)

```mermaid
sequenceDiagram
    participant MQ as RabbitMQ
    participant A as Worker A
    participant T as 任务库
    participant S as 资产服务
    participant B as Worker B
    participant P as Publisher

    MQ->>A: 投递正式导入通知
    A->>T: 原子认领，取得执行 token 和租约
    A->>T: 首次解析 CSV，登记任务行和完成标记
    A->>S: 发送前一批，携带原 row_key 和 payload
    S->>S: 同事务提交幂等键、资产和版本
    S-->>A: 返回成功
    A->>T: 写入前一批的 committed_at
    A->>S: 发送下一批
    S->>S: 下一批已写入资产库
    Note over A,S: 响应尚未返回，Worker A 被 SIGKILL
    Note over T,B: 下一批 committed_at 仍为空，等待旧租约到期
    B->>T: 扫描并恢复过期执行，递增代次并写入重试 Outbox
    P->>T: 认领到期的重试 Outbox
    P->>MQ: 发布新代次通知
    MQ->>B: 投递重试通知
    B->>T: 领取新租约，分页读取 committed_at 为空的行
    B->>S: 按原 row_key 和 payload 重放下一批
    S->>S: 唯一键冲突，跳过已有资产和版本
    S-->>B: 返回成功，重放行计入 skipped
    B->>T: 为重放的行补写 committed_at
    B->>S: 继续发送从未落库的行
    S-->>B: 新资产和版本提交成功
    B->>T: 打标并对账，提交 succeeded 和 Inbox
    B->>MQ: ACK 新代次通知
```

强杀会让旧通知留在未 ACK 状态，RabbitMQ 可以重投。旧租约尚有效时，重复通知不会取得执行权。租约到期后，重投也能触发恢复，实际执行仍由新代次通知驱动。[Worker 消费和代次检查](../../platform/internal/taskcenter/worker.go#L240)

| 接管时的状态 | Worker 怎么处理 | 资产服务怎么处理 |
| --- | --- | --- |
| 已落库且已打标 | 分页查询直接跳过 | 无请求 |
| 已落库但未打标 | 用原键和原数据重放，收到成功响应后补标 | 批量 `INSERT ... ON CONFLICT (task_id, row_key) DO NOTHING RETURNING row_key, asset_id`，冲突行计入 `skipped` |
| 尚未落库 | 发送并在成功后打标 | 只有 `RETURNING` 返回的行才创建资产和版本，和幂等占位一起提交 |

`committed_at` 记录任务库的确认进度，因此资产事务已提交、响应丢失或 Worker 在打标前退出时，接管仍会发送这些空标记行。资产服务的唯一键决定写入是否重复。这个去重范围是同一任务的同一行，新任务使用自己的任务 ID。[资产服务批写实现](../../platform/internal/asset/batch_fast.go#L47) · [强杀接管集成测试](../../platform/internal/taskcenter/worker_process_integration_test.go#L48)

## 10 万行故障复测

2026-11-15 在隔离 Compose 项目使用同一份 100,000 行责任部门 CSV，对比原配置和候选配置。两轮都在第 100 批资产事务提交后拦住 HTTP 响应，再向当前执行的 Worker 发 `SIGKILL`。强杀时均有 50,000 行落库，其中 49,500 行已打标。接管首批以观测代理收到第一个新 Worker 批请求的时间为准。端到端耗时从客户端提交创建请求算到观察到 `succeeded`。

| 时间段 | 原配置 90 / 20 / 10 秒 | 新配置 60 / 20 / 5 秒 |
| --- | ---: | ---: |
| 强杀到租约到期 | 88.57 秒 | 48.64 秒 |
| 租约到期到接管首批 | 11.82 秒 | 6.67 秒 |
| 强杀到接管首批 | 100.39 秒 | 55.32 秒 |
| 端到端 | 128.53 秒 | 73.33 秒 |

强杀到接管首批缩短 **45.08 秒**。两种配置各测一次，强杀发生在不同的续租时点，扫描时点也会影响耗时。原配置下同一份 CSV 的无故障基准为 **18.21 秒**。

新配置下，接管 Worker 共发 **101 批、50,500 行**。逐批核对行键，49,500 行已打标记录均未重发，实际重发的 500 行都被资产服务去重，剩余 50,000 行为首次发送。最终任务 `attempt=2`、`dispatch_version=3`，已打标行、资产、版本和幂等键各 **100,000 条**。

任务结果中的 `created=50,000` 是本次尝试新增的行数，`committed=100,000` 是累计确认行数。`skipped=50,000` 包含检查点直接跳过的 49,500 行和资产服务去重的 500 行。实际重发量按两次执行发送的原行键交集统计。[结果汇总实现](../../platform/internal/taskcenter/worker.go#L598)

| 续租验证场景 | 测试条件 | 结果 |
| --- | --- | --- |
| 10 万行宽 CSV | 38.2 MB，400 批，单批最多 433 行 | 越过初始租约截止点，观测到 4 次续租，第 1 次尝试完成 |
| 数据库并发写入 | 10 万行导入，8 个 `pgbench` 客户端持续并发写入，5 秒采样吞吐中位约 3,059 TPS | 越过初始租约截止点，观测到 4 次续租，第 1 次尝试完成 |

两轮续租验证分别对每批响应增加 150 毫秒和 330 毫秒延迟，用于覆盖初始租约到期后的执行，均未观察到续租失败或误回收。压测汇总、逐批行键范围和续租采样保存在本地 `data/perf/checkpoint-lease-60/`，原配置基准保存在 `data/perf/checkpoint-100k/`。仓库中的 PostgreSQL 和 RabbitMQ 集成测试也会用真实子进程强杀复现资产已提交但未打标的窗口。[强杀接管测试](../../platform/internal/taskcenter/worker_process_integration_test.go#L48) · [HTTP 丢响应回归](../../platform/internal/taskcenter/import_batch_integration_test.go#L20)
