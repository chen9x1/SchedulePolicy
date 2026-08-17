# schedulepolicy

一个基于 Kubebuilder 的 Kubernetes Operator，通过 `SchedulePolicy` 自定义资源对目标 Deployment 执行**定时扩缩容**：

- 每天/每周等在指定时刻（cron 表达式）把 Deployment **扩容**到指定副本数，并按需覆盖容器资源 limits（CPU/内存）；
- 在另一个指定时刻**缩容**：回滚到扩容前的 revision（等价于 `kubectl rollout undo`），副本数、Pod 模板、更新策略整体还原；
- 扩容期间若手动修改了 Deployment，控制器会把其状态**对齐回**扩容目标（desired 对齐），防止漂移。

## 功能特性

- 支持 5 字段标准 cron 与 6 字段（带秒）cron，按 `spec.timezone`（IANA 时区，缺省 UTC）的墙钟语义触发
- 扩容动作（一个原子 Patch）：
  - `spec.replicas` 设为 `scaleUp.replicas`
  - `spec.strategy` 设为 `RollingUpdate`，`maxSurge=1`、`maxUnavailable=1`（整数）
  - 容器 limits 覆盖：仅覆盖**原本就有 limits** 的容器；原本无 limits 的容器**不设置**（保持不动）
- 缩容动作（revision 回滚）：
  - 扩容时在 `status.snapshot` 中记录原 revision、副本数、更新策略与"原本有 limits 的容器清单"
  - 缩容时找到该 revision 的 ReplicaSet，将 Pod 模板、副本数、更新策略整体还原（与 `kubectl rollout undo` 行为一致），并清除 Deployment 的 revision 注解
  - 目标 ReplicaSet 已被 `revisionHistoryLimit` 清理时降级回滚：仅恢复副本数与更新策略，并按快照清单还原/移除容器 limits（`DegradedRollback`，日志告警）
- 事件（`ScaledUpDeployment` / `RolledBackDeployment`）与状态条件（`Ready`，含 `InvalidTimezone` / `CronParseFailed` / `TargetNotFound` / `ScaleUpFailed` / `RollbackFailed` 等原因）
- 定时机制基于 RequeueAfter：每次 Reconcile 计算下一次触发时间并按时唤醒，进程重启不丢计划，多副本部署安全
- 停机追赶：只补执行最近 10 分钟窗口内**最后一次**未执行的触发，避免长时间停机后批量补执行

## 工作流程

```mermaid
flowchart TD
    A["触发源：SchedulePolicy / Deployment 变更、RequeueAfter 定时唤醒"] --> B["Reconcile：获取 SchedulePolicy"]
    B --> C{"解析 spec.timezone 与两个 cron 表达式"}
    C -- "失败" --> F["failPolicy：Ready=False + 失败原因<br/>RequeueAfter 1 小时"]
    C -- "成功" --> D["确定目标命名空间并 Get 目标 Deployment"]
    D -- "NotFound" --> F
    D -- "成功" --> E["newStatus = status 深拷贝<br/>snapshot = status.snapshot"]
    E --> G{"到达扩容时刻？<br/>latestMissedOccurrence"}
    G -- "是" --> H["applyScaleUp：首次扩容拍快照<br/>设置 replicas / RollingUpdate / limits"]
    H -- "失败" --> F
    H -- "成功" --> I["更新 LastScaleUpTime 与 Snapshot<br/>发 ScaledUpDeployment 事件"]
    G -- "否" --> I
    I --> J{"到达缩容时刻？<br/>latestMissedOccurrence"}
    J -- "是" --> K{"snapshot 非空？"}
    K -- "是" --> L["rollbackToSnapshot：模板还原到快照 revision（rollout undo）<br/>+ 快照恢复副本数与策略，RS 被清理时降级仅恢复副本数/limits"]
    L -- "失败" --> F
    L -- "成功" --> M["清空 snapshot<br/>发 RolledBackDeployment 事件"]
    K -- "否" --> N["仅记录 LastScaleDownTime<br/>无快照可回滚"]
    J -- "否" --> N
    M --> O{"扩容窗口激活？<br/>snapshot 非空"}
    N --> O
    O -- "是" --> P["applyScaleUp 对齐 desired 状态<br/>纠正手动修改"]
    P -- "失败" --> F
    O -- "否" --> Q
    P -- "成功" --> Q["更新 status：NextScaleUp/DownTime、ObservedGeneration、Ready=True"]
    Q --> R["RequeueAfter = 距下一次触发的时间差<br/>下限 1 秒"]
    R --> A
    F --> A
```

## API 字段

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `spec.deploymentRef.name` | string | 目标 Deployment 名称（必填） |
| `spec.deploymentRef.namespace` | string | 目标命名空间，缺省取 SchedulePolicy 所在命名空间 |
| `spec.scaleUp.cron` | string | 扩容 cron（必填，5 或 6 字段） |
| `spec.scaleUp.replicas` | int32 | 扩容目标副本数（与 `resourceLimits` 至少配置一个） |
| `spec.scaleUp.resourceLimits.cpu` | Quantity | 扩容后覆盖的 CPU limits |
| `spec.scaleUp.resourceLimits.memory` | Quantity | 扩容后覆盖的内存 limits |
| `spec.scaleDown.cron` | string | 缩容 cron（必填）；触发时回滚到扩容前 revision |
| `spec.timezone` | string | IANA 时区名，缺省 `UTC` |
| `status.snapshot` | object | 扩容前的 Deployment 快照（revision/副本数/策略/容器 limits 清单） |
| `status.lastScaleUpTime` / `lastScaleDownTime` | Time | 最近一次扩容/缩容触发时间 |
| `status.nextScaleUpTime` / `nextScaleDownTime` | Time | 下一次触发时间 |

## 快速开始

### 先决条件

- go 1.24+
- kubectl，以及一个 Kubernetes 集群（或 `kind` 等本地集群）

### 本地运行（开发模式）

```sh
# 安装 CRD
make install

# 本机运行 controller（连接 ~/.kube/config 指向的集群）
make run
```

### 部署到集群

```sh
make docker-build docker-push IMG=<some-registry>/schedulepolicy:tag
make deploy IMG=<some-registry>/schedulepolicy:tag
```

### 使用示例

```sh
# 部署一个目标 Deployment
kubectl create deployment my-deployment --image=nginx:1.25 --replicas=2

# 创建 SchedulePolicy：每天 09:00 (Asia/Shanghai) 扩容到 10 副本 + CPU 2/内存 4Gi；21:00 缩容回滚
kubectl apply -f config/samples/policy_v1_schedulepolicy.yaml
```

`kubectl get schedulepolicy` 可查看 `LastScaleUp` / `LastScaleDown` 列；`kubectl get schedulepolicy schedulepolicy-sample -o yaml` 查看完整状态（条件、快照、下次触发时间）。

### 卸载

```sh
kubectl delete -f config/samples/policy_v1_schedulepolicy.yaml
make undeploy
make uninstall
```

### 测试

```sh
# 单元测试 + envtest 集成测试（自动下载 envtest 二进制到 bin/k8s）
make test
```

## FAQ

- **时区与夏令时（DST）**：cron 按 `spec.timezone` 的墙钟时间触发，DST 边界行为遵循 robfig/cron 的墙钟语义（跳过/重复的小时按表盘时间处理）。
- **停机追赶**：控制器重启或长期不可用后，只补执行最近一次落在 10 分钟窗口内的未执行触发；更早的触发不会补执行。
- **缩容回滚的语义**：回滚会**还原整个 Pod 模板**到扩容前的 revision——扩容期间对模板的一切改动（如镜像升级）都会被回滚，这是 `rollout undo` 的预期行为。若只希望保留扩容后的模板、仅恢复副本数，请勿使用本 CRD 的缩容回滚。
- **`revisionHistoryLimit` 过低**：扩容前的 ReplicaSet 被清理后无法做完整回滚，控制器降级为仅恢复副本数/策略 + 按快照还原容器 limits，并记录 `DegradedRollback` 日志。建议 Deployment 的 `revisionHistoryLimit >= 2`。
- **多个 SchedulePolicy 指向同一 Deployment**：不支持，控制器不检测冲突（最后写入者生效），请避免此类配置。
- **为什么不用 HPA**：HPA 按实时指标**响应式**扩容，在负载升高后才生效，无法应对冷启动延迟与高峰前预热；SchedulePolicy 按 cron **预判式**扩容，适用于流量模式可预测（如业务高峰 9:00-21:00）的场景。两者判定依据不同，且都会写 `spec.replicas`，叠加使用会互相覆盖，请按业务是"响应型"还是"计划型"择一使用。
- **扩容窗口内的手动修改**：`status.snapshot` 非空（已扩容）期间，控制器每次 Reconcile 会把 Deployment 对齐回扩容目标（副本数、limits、策略），手动修改会被纠正。
- **缩容 cron 不需要配置 replicas**：缩容目标取自快照（扩容前状态），`scaleDown.replicas` 字段被忽略。

## License

Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
