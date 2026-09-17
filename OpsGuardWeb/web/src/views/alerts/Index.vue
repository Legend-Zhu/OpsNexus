<template>
  <el-card shadow="never">
    <template #header>
      <div class="card-header">
        <span>告警中心</span>
        <div class="header-right">
          <el-select v-model="cluster" placeholder="全部集群" clearable style="width: 180px" @change="onFilterChange">
            <el-option v-for="c in clusters" :key="c.name" :label="c.name" :value="c.name" />
          </el-select>
          <el-radio-group v-model="status" @change="onFilterChange">
            <el-radio-button value="">全部</el-radio-button>
            <el-radio-button value="active">未处理</el-radio-button>
            <el-radio-button value="acked">已认领</el-radio-button>
            <el-radio-button value="recovered">已恢复</el-radio-button>
          </el-radio-group>
          <el-button :icon="Refresh" circle @click="onFilterChange" />
        </div>
      </div>
    </template>

    <el-table v-loading="loading" :data="pagedAlerts" empty-text="暂无告警">
      <el-table-column label="序号" width="60" align="center">
        <template #default="{ $index }">{{ (page - 1) * pageSize + $index + 1 }}</template>
      </el-table-column>
      <el-table-column label="级别" width="70">
        <template #default="{ row }">
          <el-tag size="small" :type="levelTag(row.level)">{{ levelText(row.level) }}</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="集群" prop="cluster" width="110" />
      <el-table-column label="对象" width="130" show-overflow-tooltip>
        <template #default="{ row }">{{ targetText(row) }}</template>
      </el-table-column>
      <el-table-column label="标题" min-width="260" show-overflow-tooltip>
        <template #default="{ row }">
          <span>{{ titleBody(row.title) }}</span>
          <el-tooltip v-if="row.notify_count" :content="`已推送 ${row.notify_count} 次，最近：${formatTime(row.last_notified_at)}`" placement="top">
            <el-tag size="small" type="primary" effect="plain" class="ml">已通知</el-tag>
          </el-tooltip>
          <el-tag v-if="row.investigations" size="small" type="success" effect="plain" class="ml">
            已排查{{ row.investigations > 1 ? `×${row.investigations}` : '' }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column label="最近" width="160">
        <template #default="{ row }">{{ formatTime(row.last_ts) }}</template>
      </el-table-column>
      <el-table-column label="状态" width="80">
        <template #default="{ row }">
          <el-tag size="small" :type="statusTag(row.status)">{{ statusText(row.status) }}</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="操作" width="150">
        <template #default="{ row }">
          <el-button link type="primary" @click="openDetail(row)">详情</el-button>
          <el-button v-if="row.status === 'active'" link type="warning" @click="ack(row)">认领</el-button>
          <el-button v-if="row.status !== 'recovered'" link type="success" @click="recover(row)">恢复</el-button>
        </template>
      </el-table-column>
    </el-table>

    <!-- 告警详情：具体信息 + 通知/处置闭环 -->
    <el-dialog v-model="detailVisible" title="告警详情" width="660px">
      <div v-if="detailRow" class="detail">
        <div class="detail-head">
          <el-tag :type="levelTag(detailRow.level)" effect="dark" size="small">{{ levelText(detailRow.level) }}</el-tag>
          <span class="detail-title" :title="detailRow.title">{{ titleBody(detailRow.title) }}</span>
        </div>

        <el-steps class="loop" :active="loopStep" finish-status="success" align-center>
          <el-step title="告警触发" :description="formatTime(detailRow.first_ts)" />
          <el-step title="通知发送" :description="detailRow.notify_count ? `已推送 ${detailRow.notify_count} 次` : '未推送'" />
          <el-step
            title="认领处置"
            :status="claimStatus"
            :description="detailRow.acked_at ? `${detailRow.acked_by || ''} ${formatTime(detailRow.acked_at)}` : detailRow.status === 'recovered' ? '未认领' : '待认领'"
          />
          <el-step title="恢复闭环" :description="detailRow.recovered_at ? formatTime(detailRow.recovered_at) : '未恢复'" />
        </el-steps>

        <el-descriptions :column="2" border size="small">
          <el-descriptions-item label="集群">{{ detailRow.cluster }}</el-descriptions-item>
          <el-descriptions-item label="对象">{{ targetText(detailRow) }}</el-descriptions-item>
          <el-descriptions-item label="类型">{{ typeText(detailRow.type) }}</el-descriptions-item>
          <el-descriptions-item label="触发次数">{{ detailRow.count }}</el-descriptions-item>
          <el-descriptions-item label="首次触发">{{ formatTime(detailRow.first_ts) }}</el-descriptions-item>
          <el-descriptions-item label="最近触发">{{ formatTime(detailRow.last_ts) }}</el-descriptions-item>
        </el-descriptions>

        <el-alert
          v-if="detailRow.notify_count"
          type="success"
          :closable="false"
          class="mt"
          :title="`已发送通知：成功推送 ${detailRow.notify_count} 次，最近 ${formatTime(detailRow.last_notified_at)}`"
        />
        <el-alert v-else type="info" :closable="false" class="mt" title="尚未发送通知" />

        <div class="detail-meta">
          <el-tag v-if="detailRow.investigations" size="small" type="success" effect="plain">
            已排查 ×{{ detailRow.investigations }}
          </el-tag>
          <!-- 排查是只对未闭环告警有意义的待办提示，已恢复不再挂「未排查」 -->
          <el-tag v-else-if="detailRow.status !== 'recovered'" size="small" type="info" effect="plain">未排查</el-tag>
          <el-tag size="small" :type="statusTag(detailRow.status)">{{ statusText(detailRow.status) }}</el-tag>
        </div>

        <div class="detail-actions">
          <el-button v-if="detailRow.status === 'active'" type="primary" @click="ack(detailRow)">认领</el-button>
          <el-button v-if="detailRow.status !== 'recovered'" type="success" @click="recover(detailRow)">恢复</el-button>
          <el-button type="warning" @click="goTroubleshoot(detailRow)">AI 排查</el-button>
        </div>
      </div>
    </el-dialog>

    <div class="pager">
      <el-pagination
        v-model:current-page="page"
        :page-size="pageSize"
        :total="alerts.length"
        layout="total, prev, pager, next, jumper"
        size="small"
        background
      />
    </div>
  </el-card>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { Refresh } from '@element-plus/icons-vue'
import { useRouter } from 'vue-router'
import { alertApi, clusterApi, nodeApi } from '@/api'
import type { Alert, ClusterSummary } from '@/types'

const router = useRouter()

const clusters = ref<ClusterSummary[]>([])
const cluster = ref('')
const status = ref('')
const alerts = ref<Alert[]>([])
const loading = ref(false)

const page = ref(1)
const pageSize = 10
const pagedAlerts = computed(() => {
  const start = (page.value - 1) * pageSize
  return alerts.value.slice(start, start + pageSize)
})

// 详情弹窗：按 id 引用列表数据，认领/恢复刷新后弹窗内状态实时联动
const detailId = ref('')
const detailVisible = ref(false)
const detailRow = computed(() => alerts.value.find((a) => a.id === detailId.value))

// 处置闭环进度：触发(必达) → 通知 → 认领 → 恢复
const loopStep = computed(() => {
  const r = detailRow.value
  if (!r) return 0
  return 1 + (r.notify_count ? 1 : 0) + (r.status !== 'active' ? 1 : 0) + (r.status === 'recovered' ? 1 : 0)
})

// 认领步骤按事实渲染：有认领记录才算完成；未认领即恢复（自动/巡检/人工均可直达）
// 属旁路跳过，灰显而非复用"完成"样式。恢复来源未落库（P2 RecoveredBy），文案不写"自动"。
const claimStatus = computed(() => {
  const r = detailRow.value
  if (!r) return 'wait'
  if (r.acked_at) return 'success'
  return r.status === 'recovered' ? 'wait' : ''
})

function openDetail(row: Alert) {
  detailId.value = row.id
  detailVisible.value = true
}

function levelText(l: string) {
  return l === 'error' ? '严重' : l === 'warn' ? '警告' : '提示'
}

function levelTag(l: string) {
  return l === 'error' ? 'danger' : l === 'warn' ? 'warning' : 'info'
}
function statusTag(s: string) {
  return s === 'active' ? 'danger' : s === 'acked' ? 'warning' : 'success'
}
function statusText(s: string) {
  return s === 'active' ? '未处理' : s === 'acked' ? '已认领' : '已恢复'
}
function typeText(t: string) {
  const map: Record<string, string> = {
    port_down: '端口不可达',
    http_unhealthy: 'HTTP 异常',
    log_match: '日志匹配',
    resource_over: '资源超限',
    resource_recovered: '资源恢复',
    container_down: '容器不可用',
    recovered: '已恢复',
    patrol_failed: '巡检异常',
  }
  return map[t] ?? t
}
function formatTime(ts?: string) {
  if (!ts) return '—'
  return new Date(ts).toLocaleString()
}

async function fetchClusters() {
  const resp = await clusterApi.list()
  clusters.value = resp.items ?? []
}

// ---- 告警对象展示 ----
// node/<x> 只显示 IP：服务端新告警已直接写入 IP；历史告警存的是主机名，
// 用节点表（hostname → addr）解析。非宿主机告警原样显示服务名。
const nodeAddrs = ref<Record<string, Record<string, string>>>({})

async function loadNodeAddrs(clusterNames: string[]) {
  await Promise.all(
    clusterNames.map(async (name) => {
      if (nodeAddrs.value[name]) return
      const m: Record<string, string> = {}
      try {
        const resp = await nodeApi.list(name)
        for (const n of resp.items ?? []) if (n.hostname && n.addr) m[n.hostname] = n.addr
      } catch {
        // 集群离线：保留空表，展示回退为主机名
      }
      nodeAddrs.value[name] = m
    }),
  )
}

/** 对象列展示：node/ 前缀去掉；主机名尽量解析成 IP */
function targetText(row: Alert): string {
  const svc = row.service
  if (!svc) return '—'
  if (!svc.startsWith('node/')) return svc
  const tail = svc.slice('node/'.length)
  return nodeAddrs.value[row.cluster]?.[tail] ?? tail
}

/** 标题去掉 [集群/对象] 前缀（集群与对象已单列展示） */
function titleBody(title: string): string {
  return title.replace(/^\[[^\]]*\]\s*/, '')
}

async function fetchAlerts() {
  loading.value = true
  try {
    const params: { cluster?: string; status?: string } = {}
    if (cluster.value) params.cluster = cluster.value
    if (status.value) params.status = status.value
    const resp = await alertApi.list(params)
    alerts.value = resp.items ?? []
    clampPage()
    const nodeClusters = [...new Set(alerts.value.filter((a) => a.service?.startsWith('node/')).map((a) => a.cluster))]
    if (nodeClusters.length) void loadNodeAddrs(nodeClusters)
  } finally {
    loading.value = false
  }
}

function onFilterChange() {
  page.value = 1
  fetchAlerts()
}

// 认领/恢复等操作刷新后数据可能变少，避免停留在空页
function clampPage() {
  const maxPage = Math.max(1, Math.ceil(alerts.value.length / pageSize))
  if (page.value > maxPage) page.value = maxPage
}

async function ack(row: Alert) {
  await alertApi.ack(row.id)
  ElMessage.success('已认领')
  await fetchAlerts()
  syncDetailAfterRefresh()
}

async function recover(row: Alert) {
  await alertApi.recover(row.id)
  ElMessage.success('已恢复')
  await fetchAlerts()
  syncDetailAfterRefresh()
}

// 处置后若该告警不再符合当前筛选（如筛「未处理」时已认领），关掉详情弹窗
function syncDetailAfterRefresh() {
  if (detailVisible.value && !detailRow.value) detailVisible.value = false
}

// 跳转对话式排查页并预选该告警
function goTroubleshoot(row: Alert) {
  router.push({ path: '/troubleshoot', query: { alert: row.id } })
}

onMounted(async () => {
  await fetchClusters()
  await fetchAlerts()
})
</script>

<style scoped>
.card-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.header-right {
  display: flex;
  align-items: center;
  gap: 10px;
}
.pager {
  display: flex;
  justify-content: flex-end;
  margin-top: 12px;
}
.detail-head {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 12px;
}
.detail-title {
  font-weight: 600;
  font-size: 14px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.loop {
  margin: 4px 0 16px;
}
.mt {
  margin-top: 12px;
}
.detail-meta {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 12px;
}
.detail-actions {
  display: flex;
  justify-content: flex-end;
  margin-top: 16px;
}
.muted {
  color: var(--el-text-color-placeholder);
}
</style>
