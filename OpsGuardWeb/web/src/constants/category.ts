/**
 * 统一分类常量：部署（swarm labels.category）与纳管（InventoryItem.category）共用。
 * 三种标准分类 + 允许自定义；服务端落库/读取时把历史值 business 归一为 service，
 * 其余自定义值原样展示，筛选时归入「其他」。
 */
export interface CategoryOption {
  value: string
  label: string
}

export const CATEGORIES: CategoryOption[] = [
  { value: 'service', label: '业务服务' },
  { value: 'middleware', label: '中间件' },
  { value: 'infra', label: '基础设施' },
]

/** 分类的展示文案：标准分类显中文，其余（含空值）原样/占位 */
export function categoryLabel(category?: string): string {
  if (!category) return '—'
  return CATEGORIES.find((c) => c.value === category)?.label ?? category
}

export function categoryTagType(category?: string): 'warning' | 'primary' | 'info' {
  if (category === 'middleware') return 'warning'
  if (category === 'service') return 'primary'
  return 'info'
}

/** 筛选器选项：标准三项 + 「其他」（兜住历史值与自定义值） */
export const CATEGORY_FILTERS: CategoryOption[] = [...CATEGORIES, { value: 'other', label: '其他' }]

/** 对象是否命中分类筛选值（'all' = 全部） */
export function matchCategory(category: string | undefined, filter: string): boolean {
  if (filter === 'all') return true
  if (filter === 'other') return !CATEGORIES.some((c) => c.value === category)
  return category === filter
}

/** 纳管对象类型的展示文案 */
export function invTypeLabel(type: string): string {
  if (type === 'standalone-container') return '独立容器'
  if (type === 'host-service') return '宿主机服务'
  return type
}
