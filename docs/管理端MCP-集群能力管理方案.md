# 管理端 MCP · 集群能力管理方案

> 状态：**已实现**（四点评审已拍板，见 §十二；代码已落地，见 §十一 实施步骤）
> 关联文档：`docs/管理端MCP-Server-设计方案.md`、`docs/管理端MCP-使用手册.md`

## 一、背景与问题

管理端 MCP Server（`/mcp`）把平台能力以自然语言暴露给外部 AI 助手。当前权限控制只有三层，**全部是全局或消费者维度，没有任何一层是「按目标集群」的**：

| 层 | 位置 | 维度 | 可否页面配置 |
|---|---|---|---|
| 1. `mcp.enabled` / `mcp.exec_enabled` | `mcpserver/config.go` | 平台全局 | 否（改 config.yaml + 重启） |
| 2. token scope（read/write/exec） | `mcpserver/authz.go` | 消费者 | 是（系统设置 → MCP 接入） |
| 3. Worker `commandPolicy` | `Worker/internal/agent/config.go` | 节点本地 | 否（改 Worker 配置） |

带来的实际问题：

- **exec 能力不可见、不可配**：`service_exec` / `node_exec` 默认被 `mcp.exec_enabled=false` 挡住，错误信息只说「去 config.yaml 开开关」。页面上既看不到当前状态，也没有任何入口能开，用户不知道去哪配。
- **无法「按集群」放行**：即使把全局 exec 打开，也是对所有纳管集群一视同仁。生产集群和测试集群不能区别对待。
- **没有能力全貌**：运维/管理员无法回答「经 OpsGuard MCP，这个集群到底能做哪些事、哪些被禁」。

本方案新增 **集群维度的 MCP 能力管理**：把「某集群经 OpsGuard MCP 暴露哪些能力」做成集群自身的一项配置，页面可读可改、热生效。

## 二、术语澄清：两个体系正交

这是本方案最容易混淆的点，先明确边界：

| 体系 | 回答的问题 | 现有载体 | 本方案处理 |
|---|---|---|---|
| **凭据体系** | 「**谁**能调」 | 系统设置 → MCP 接入（token / scope / OAuth） | ❌ 不动 |
| **能力体系**（新增） | 「某集群的**什么能力**能经 MCP 暴露」 | 集群记录（cluster detail 页） | ✅ 新增 |

两者**正交，最终放行 = 凭据 scope ∩ 集群能力档**。举例：

- read token + 集群档 exec → 仍只能读（凭据不够）。
- exec token + 集群档 write → 只能读到写，exec 工具被集群档拒绝。
- exec token + 集群档 exec → exec 可用。

因此本方案**不新增 exec 全局开关**，exec 的开关语义下沉为**集群档位**。

## 三、目标与非目标

**目标**

1. 集群详情页可查看/修改该集群的 MCP 能力档（off / read / write / exec）。
2. OpsGuard MCP 的集群类工具在调用时按目标集群档位拦截，拒绝信息可解释、指向配置入口。
3. 助手可通过 `cluster_list` / `cluster_get` / `opsguard://clusters` 直接看到各集群档位（自我诊断「为什么我不能 exec」）。
4. exec 的全局 `mcp.exec_enabled` 语义由集群档 `exec` 取代。

**非目标**

- ❌ 不做 exec 全局开关的页面 UI。
- ❌ 不打通 Worker 侧 `commandPolicy`（第三层维持现状，仍由 Worker 本地配置兜底）。
- ❌ 不改 token / scope / OAuth 体系。
- ❌ 不做**工具级**白名单，也不再做能力组细化；档位只到「单集群单档位」四档（沿用设计方案「工具级细粒度授权为后续项」的立场）。

## 四、能力模型

### 4.1 档位定义（沿用语汇，与 scope 对齐）

单集群四档，递增包含：

| 档 | 含义 | 允许的集群类工具 |
|---|---|---|
| `off` | 该集群不经 MCP 暴露任何集群能力 | 无（`cluster_list` 仍可见该集群及其档位） |
| `read` | 只读观测 | 查询 / 日志 / 指标 / 进程 / 拨测 / 告警读取 / 排查 / 配置漂移读取 |
| `write` | read + 变更 | 部署 / 更新 / 扩缩 / 重启 / 删除服务 / adopt / 纳管清单增删 / 告警与规则处置 |
| `exec` | write + 命令执行 | `service_exec` / `node_exec` |

**默认值**：集群无配置（`nil`）= `write`。
理由：现状下除 exec 外的集群能力对任何 token 都放行，默认 `write` 能**零感知平滑迁移**；exec 现状需全局开关，改为需集群显式开 `exec` 档，安全性不降。

### 4.2 工具 → 档位映射

**集群类（受档位约束）**

- `read`：
  `service_list` `service_get` `service_logs` `service_operation` `service_diff` `service_audit`
  `node_list` `node_stats` `node_processes` `probe_port` `probe_http` `probe_flow`
  `alert_list` `alert_get` `alertrule_list` `alertrule_get` `inventory_list`
  `cluster_get` `cluster_events` `investigation_start/get/continue/list`（带集群时）
- `write`：
  `service_deploy` `service_update` `service_scale` `service_restart` `service_remove` `service_adopt`
  `alert_ack` `alert_recover` `alertrule_save` `alertrule_apply` `alertrule_delete`
  `inventory_save` `inventory_remove`
- `exec`：`service_exec` `node_exec`

**全局类（不受档位约束，维持 token scope 门控）**

`project_*`（5）、`image_*` / `build_*`（6）、`patrol_*`（8）、`notify_*`（4）、`cluster_list` / `cluster_add` / `cluster_update` / `cluster_remove`（集群注册管理本身）。

> 说明：`cluster_list` 必须对所有档可见，否则助手无法发现集群与档位后给出解释。

### 4.3 边界特例

| 工具 | 特例 | 处理 |
|---|---|---|
| `alert_list` | cluster 可空 = 跨集群 | 空时不做单集群守卫，**对结果按 `off` 档过滤**；非空时正常守卫 |
| `alert_get` / `alert_ack` / `alert_recover` | 入参是 alert id，无 cluster | 先加载 alert，再按其 `alert.Cluster` 守卫（`write` 档用于 ack/recover） |
| `alertrule_save` | cluster 在 `in.Rule.Cluster`（嵌套） | 从嵌套字段取集群 |
| `investigation_start` | cluster 可空（报警模式由 alert 推导） | 能确定集群时按 `read` 守卫 |
| `cluster_get` / `cluster_events` | 目标就是本集群元信息 | 按 `read` 守卫（`off` 也拒绝，避免泄露节点/事件） |

## 五、数据模型

### 5.1 store（`store/cluster.go`）

```go
// ClusterMCPAccess 集群经 OpsGuard MCP 的能力暴露档位（集群级）。
// nil = 默认 write（向后兼容：除 exec 外全放行）。
// 已定：单集群单档位，不做能力组细化（Groups 不引入，YAGNI）。
type ClusterMCPAccess struct {
    // Tier off | read | write | exec（空/未知 → write）。
    Tier string `json:"tier"`
}

func (m *ClusterMCPAccess) Validate() error // 校验 Tier 取值
```

`Cluster` 增字段：

```go
MCPAccess *ClusterMCPAccess `json:"mcpAccess,omitempty"`
```

`Public()` 不动（无敏感字段）。

### 5.2 集群服务（`cluster/service.go`）

`Add` 直传；`Update` 采用与 `NodeMonitoring` 一致的语义：**`in.MCPAccess != nil` 才更新，nil = 保持现状**（避免详情页只改别的字段时误清档位）。

```go
if in.MCPAccess != nil {
    if err := in.MCPAccess.Validate(); err != nil { return nil, err }
    existing.MCPAccess = in.MCPAccess
}
```

### 5.3 API（`api/cluster.go`）

`addClusterRequest` 增：

```go
MCPAccess *store.ClusterMCPAccess `json:"mcpAccess,omitempty"`
```

`Add` / `Update` 透传。无需新端点（随集群 `PUT` 一体保存）。

## 六、执行层：MCP Server 守卫（`mcpserver` 新增 `captier.go`）

### 6.1 档位读取

```go
type capTier int
const (tierOff capTier = iota; tierRead; tierWrite; tierExec)

func parseTier(s string) capTier // off/read/exec 显式；其余（含空）→ tierWrite

// clusterTier 取目标集群档位；集群不存在 → 报错（提示用 cluster_list），
// 无 MCPAccess → 默认 tierWrite。
func (h *Handler) clusterTier(cluster string) (capTier, error)

// clusterGuard 集群能力守卫。cluster 为空 = 无单集群语义（调用方自行处理）。
func (h *Handler) clusterGuard(cluster string, need capTier, tool string) error
```

拒绝文案要求**指向配置入口**（可被助手原样转述给用户）：

```
cluster "prod" is not exposed to MCP at level "exec" (current: "write");
tool "service_exec" requires "exec" — enable it in 集群详情 → MCP 能力，
or call cluster_update with mcp_access.
```

### 6.2 注册包装器

在现有 `audited` / `auditedExec` 旁新增三个，把「scope 守卫 + 集群档守卫 + 审计」一次装好，避免逐工具手写遗漏：

```go
// 集群写工具：writeGuard(scope) → clusterGuard(write) → 审计
func auditedCluster[In, Out any](h *Handler, tool string,
    clusterOf func(In) string, argsOf func(In) map[string]string,
    fn func(ctx context.Context, in In) (Out, error)) ...

// 集群读工具：clusterGuard(read)（读不审计，与现状口径一致）
func readCluster[In, Out any](h *Handler, tool string,
    clusterOf func(In) string,
    fn func(ctx context.Context, in In) (Out, error)) ...

// 集群 exec 工具：execGuard(scope=exec) → clusterGuard(exec) → 审计
func execCluster[...]
```

- `auditedExec` 里的 `!ExecEnabled` 全局检查**移除**，exec 开关注义下沉到 `clusterGuard(exec)`；scope 检查保留。
- `audited`（无集群）保持原样，供全局工具使用。

### 6.3 改造范围

- 读工具（约 19 处）：把裸 handler 改为 `readCluster` 包装，`clusterOf` 取 `in.Cluster`。
- 写工具（13 处）：`audited` → `auditedCluster`，`clusterOf` 取 `in.Cluster`（`alertrule_save` 取 `in.Rule.Cluster`）。
- exec（2 处）：`auditedExec` → `execCluster`。
- 特例（`alert_get/ack/recover`）：在 handler 内加载 alert 后，自行调用 `clusterGuard(alert.Cluster, need, tool)`（无法从入参提取）。
- `alert_list`：空 cluster 时对返回集按 `off` 过滤。

### 6.4 可见性（让助手自我诊断）

- `cluster_list` / `cluster_get` 输出增 `mcp_access` 字段（档位字符串）。
- MCP 资源 `opsguard://clusters` 增档位。
- `serverInstructions` 补一句：集群能力档在 `cluster_list` 可见，`exec` 需求该集群开 `exec` 档。

## 七、前端

### 7.1 集群详情（`views/clusters/Detail.vue`）— 主要落点

新增「**MCP 能力**」卡片（建议独立 `el-tab-pane`，与「告警规则」并列；复刻 `nodeMon` 的 reactive + 保存范式）：

- 档位单选：`off / read / write / exec`，每档附一句话说明 + 该档允许的工具类别预览（让「哪些功能可用」一眼可读）。
- 保存按钮 → `clusterApi.update(name, {..., mcpAccess: {tier}})`。
- 提示语：与 token scope 的关系（「还需助手 token 具备相应 scope 才实际可用」）。

### 7.2 集群列表（`views/clusters/Index.vue`）

`MCP 能力` 列，标签展示档位（`off` 灰、`read` 蓝、`write` 橙、`exec` 红），一眼看出全量集群的暴露面。

### 7.3 MCP 接入页（`views/system/McpAccess.vue`）

**不合并能力配置**（两个体系）。仅加一行提示 + 跳转引导，直接解决「不知道在哪配」：

> exec 与各集群能力档按集群配置，见 **集群 → 详情 → MCP 能力**。本页只管 token 凭据。

### 7.4 类型（`types/index.ts`）

新增 `MCPAccess` 接口，`ClusterSummary` 与 `AddClusterPayload` 增 `mcpAccess?` 字段。

## 八、放行矩阵（最终语义）

| 凭据 scope \ 集群档 | off | read | write | exec |
|---|---|---|---|---|
| read | ✗ | ✓ 只读工具 | ✓ 只读工具 | ✓ 只读工具 |
| write | ✗ | ✓ 只读工具 | ✓ 读 + 写 | ✓ 读 + 写 |
| exec | ✗ | ✓ 只读工具 | ✓ 读 + 写 | ✓ 读 + 写 + exec |

读工具需 CLI 两档都 ≥ read；写工具需两档都 ≥ write；exec 需两档都 = exec。

## 九、迁移与兼容

1. **存量集群无 `mcpAccess`** → 默认 `write`，除 exec 外行为不变。
2. **`mcp.exec_enabled` 废弃**：字段保留解析（避免旧 config 报错），但**不再参与判定**；若配置为 `true`，启动日志打一条 deprecation warning，提示改用集群档。需在 `config.yaml` 注释与使用手册同步标注。
3. **升级影响**：原来靠全局 `exec_enabled=true` 用 exec 的部署，升级后需逐集群开 `exec` 档。**必须写入使用手册 FAQ**，否则表现为「exec 突然不可用」。
4. LevelDB 记录为 JSON 增字段，旧记录解码后字段为零值 → 走默认，无需数据迁移脚本。

## 十、文档同步（已完成）

- `docs/管理端MCP-Server-设计方案.md`：**已改**——头部 v0.6 + 变更说明、P4 落点对照表、§4.2 补「两个正交维度」、§7.4 改写（全局开关 → 集群档）、**新增 §7.5 集群能力档**、§八 授权行、§十 前端、§十一 测试要点（新增集群档用例）、§十二 升级风险、§十三 分期实施（新增 P4 行）。
- `docs/管理端MCP-使用手册.md`：**已改**——头部 v1.1、§二配置（删 `exec_enabled`、增能力档要点）、§五工具表（增「集群档」列 + 脚注）、§七安全模型（增集群档行 + 两维度说明）、§八 FAQ（删旧 exec 报错、增档位错误与升级提示）、§九运维建议。
- `OpsGuardWeb/server/configs/config.yaml` 与 `deploy/config.docker.yaml`：**已改**——`exec_enabled` 注释标 `[已废弃]`，scope 说明改指集群能力档。

> 注：`docs/门户集群迁移OpsGuard方案.md` 中提及 `mcp.exec_enabled` 的是**历史实操记录**（记录当时现象），不改。

## 十一、实施步骤（**已完成**）

1. `store`：`ClusterMCPAccess` + 字段 + `MCPTier` 常量 + `NormalizeMCPTier` + `Validate`。✓
2. `cluster.Service`：`Add`/`Update` 透传（nil=keep）。✓
3. `api/cluster.go`：`addClusterRequest.mcpAccess` 透传。✓
4. `mcpserver/captier.go`：`capTier`/`parseTier`/`clusterTier`/`clusterGuard` + `readCluster`/`auditedCluster`/`execCluster` 三个包装器。✓
5. `mcpserver`：集群类工具注册改造（service 12、diag 6、inventory 3、alertrule 5、alert 4、cluster 2、investigation 3）；`execGuard`→`execScopeGuard` 去全局检查；`alert_*` 按 alert.Cluster 守卫 + `alert_list` 跨集群过滤；`cluster_list/get` 与 `opsguard://clusters` 输出 `mcp_access`；`serverInstructions` 补句；`cluster_update` 增 `mcp_access` 入参；`ExecEnabled` 废弃 + 启动 warning。✓
6. `web`：`types` 增 `MCPAccess`；`Detail.vue` 新增「MCP 能力」tab；`Index.vue` 档位列；`McpAccess.vue` 引导语 + 旧提示改写。✓
7. 文档同步。✓
8. 测试：`captier_test.go`（`parseTier`/`clusterTier`/`clusterGuard` 矩阵/`readCluster` 包装器/`Validate`）+ `TestExecScopeGuard`（重写）+ `TestUpdateMCPAccess`（cluster 服务分层语义）；后端 `go build`/`vet`/全量 `test` 通过，前端 `vue-tsc` + `vite build` 通过。✓

## 十二、评审决策（已拍板）

以下四点已确认，作为实现依据：

1. **档位粒度：单集群单档位。** 采用 `off / read / write / exec` 四档之一，**不做能力组细化**（不引入 `Groups`）。
2. **默认档：`write`。** 存量与新建集群无 `mcpAccess` 时均视为 `write`。
3. **exec：无平台级开关。** exec 的可用性**完全由目标集群档位决定**——集群档为 `exec` 才放行，不再有全局熔断。`mcp.exec_enabled` 废弃（见 §九）。
4. **`off` 档集群在 `cluster_list` 可见。** 保留可见（附档位），仅集群能力工具被拒；不在列表中隐藏，否则助手无法解释「为什么该集群不可用」。
