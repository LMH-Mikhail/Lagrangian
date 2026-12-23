/**
 * 5 段式标准 Cron 表达式（分 时 日 月 周）的校验、匹配、自然语言描述、近期触发预览与表单状态双向转换工具。
 *
 * 约定：
 * - 星期字段同时兼容 `0` 与 `7` 表示周日，内部统一归一化为 `0`（与 `Date.getDay()` 一致）；
 * - 空表达式统一映射为 `mode: 'manual'`（仅手动触发）；超出可视化表单表达能力的复杂表达式自动回落至 `mode: 'custom'` 无损保留原文。
 */
export type ScheduleMode = 'manual' | 'hours' | 'minutes' | 'daily' | 'weekly' | 'custom'
export type DayScope = 'every_day' | 'workdays'

export interface ScheduleTimePoint {
  hour: number // 0..23
  minute: number // 0..59
}

export interface ScheduleState {
  mode: ScheduleMode
  dayScope: DayScope
  weekdays: number[] // 1..6 (Mon..Sat), 0 (Sun)
  intervalHours: number // 1,2,3,4,6,8,12
  intervalMinutes: number // 5,10,15,20,30
  useHourWindow: boolean
  startHour: number // 0..23
  endHour: number // 0..23
  hours: number[] // legacy sorted unique 0..23
  minute: number // 0..59 (used by hours mode & legacy fallback)
  times: ScheduleTimePoint[] // sorted unique (hour, minute) pairs for daily/weekly mode
  rawCron: string
}

export const WEEKDAY_OPTIONS: { value: number; short: string; label: string }[] = [
  { value: 1, short: '一', label: '周一' },
  { value: 2, short: '二', label: '周二' },
  { value: 3, short: '三', label: '周三' },
  { value: 4, short: '四', label: '周四' },
  { value: 5, short: '五', label: '周五' },
  { value: 6, short: '六', label: '周六' },
  { value: 0, short: '日', label: '周日' },
]

export const SCHEDULE_PRESETS: { label: string; cron: string }[] = [
  { label: '工作日每 2 小时 (10-18点)', cron: '0 10-18/2 * * 1-5' },
  { label: '工作日 10:00', cron: '0 10 * * 1-5' },
  { label: '工作日 18:00', cron: '0 18 * * 1-5' },
  { label: '每周五 18:00', cron: '0 18 * * 5' },
]

export function defaultScheduleState(): ScheduleState {
  return {
    mode: 'hours',
    dayScope: 'workdays',
    weekdays: [1, 2, 3, 4, 5],
    intervalHours: 2,
    intervalMinutes: 30,
    useHourWindow: true,
    startHour: 10,
    endHour: 18,
    hours: [10],
    minute: 0,
    times: [{ hour: 10, minute: 0 }],
    rawCron: '0 10-18/2 * * 1-5',
  }
}

function pad2(n: number): string {
  return String(n).padStart(2, '0')
}

function normalizeWeekdays(days: number[]): number[] {
  const order = [1, 2, 3, 4, 5, 6, 0]
  const set = new Set(days.map((d) => (d === 7 ? 0 : d)).filter((d) => d >= 0 && d <= 6))
  return order.filter((d) => set.has(d))
}

function parseIntStrict(s: string): number | null {
  if (!/^\d+$/.test(s)) return null
  return Number.parseInt(s, 10)
}

function validateCronField(field: string, minVal: number, maxVal: number): boolean {
  const parts = field.split(',')
  for (const part of parts) {
    if (!part) return false
    const stepSplit = part.split('/')
    if (stepSplit.length > 2) return false
    if (stepSplit.length === 2) {
      const step = parseIntStrict(stepSplit[1])
      if (step === null || step <= 0) return false
    }
    const base = stepSplit[0]
    if (base === '*') continue
    const rangeSplit = base.split('-')
    if (rangeSplit.length > 2) return false
    const lo = parseIntStrict(rangeSplit[0])
    if (lo === null || lo < minVal || lo > maxVal) return false
    if (rangeSplit.length === 2) {
      const hi = parseIntStrict(rangeSplit[1])
      if (hi === null || hi < lo || hi > maxVal) return false
    }
  }
  return true
}

function normalizeTimePoints(points: ScheduleTimePoint[]): ScheduleTimePoint[] {
  const seen = new Set<string>()
  const out: ScheduleTimePoint[] = []
  for (const p of points) {
    const h = Math.max(0, Math.min(23, Math.floor(p.hour)))
    const m = Math.max(0, Math.min(59, Math.floor(p.minute)))
    const key = `${h}:${m}`
    if (!seen.has(key)) {
      seen.add(key)
      out.push({ hour: h, minute: m })
    }
  }
  out.sort((a, b) => a.hour * 60 + a.minute - (b.hour * 60 + b.minute))
  return out
}

function validateSingleCronExpr(expr: string): string | null {
  const fields = expr.trim().split(/\s+/)
  if (fields.length !== 5) {
    return 'Cron 表达式必须包含 5 段（分 时 日 月 周）'
  }
  const bounds: [number, number][] = [
    [0, 59],
    [0, 23],
    [1, 31],
    [1, 12],
    [0, 7],
  ]
  for (let i = 0; i < 5; i++) {
    if (!validateCronField(fields[i], bounds[i][0], bounds[i][1])) {
      return `第 ${i + 1} 段 "${fields[i]}" 格式无效`
    }
  }
  return null
}

/** 校验 5 段式 Cron 表达式合法性（支持使用分号 `;` 分隔多条 5 段表达式）；空字符串视为“仅手动触发”返回 `null`，格式非法时返回中文错误说明。 */
export function validateCronExpr(expr: string): string | null {
  const trimmed = expr.trim()
  if (!trimmed) return null
  const parts = trimmed.split(';')
  for (const part of parts) {
    const sub = part.trim()
    if (!sub) {
      return 'Cron 表达式包含空分段，请移除多余分号'
    }
    const err = validateSingleCronExpr(sub)
    if (err) return err
  }
  return null
}

function matchCronField(field: string, val: number, minVal: number, maxVal: number, isDOW: boolean): boolean {
  for (const part of field.split(',')) {
    let step = 1
    let base = part
    const slashIdx = part.indexOf('/')
    if (slashIdx >= 0) {
      const parsed = parseIntStrict(part.slice(slashIdx + 1))
      if (parsed === null || parsed <= 0) return false
      step = parsed
      base = part.slice(0, slashIdx)
    }
    let lo = minVal
    let hi = maxVal
    if (base !== '*') {
      const dashIdx = base.indexOf('-')
      if (dashIdx >= 0) {
        const a = parseIntStrict(base.slice(0, dashIdx))
        const b = parseIntStrict(base.slice(dashIdx + 1))
        if (a === null || b === null) return false
        lo = a
        hi = b
      } else {
        const a = parseIntStrict(base)
        if (a === null) return false
        lo = a
        hi = slashIdx >= 0 ? maxVal : a
      }
    }
    for (let v = lo; v <= hi; v += step) {
      const cmp = isDOW && v === 7 ? 0 : v
      if (cmp === val) return true
    }
  }
  return false
}

function matchSingleCronExpr(expr: string, d: Date): boolean {
  const fields = expr.trim().split(/\s+/)
  if (fields.length !== 5) return false
  const vals = [d.getMinutes(), d.getHours(), d.getDate(), d.getMonth() + 1, d.getDay()]
  const bounds: [number, number][] = [
    [0, 59],
    [0, 23],
    [1, 31],
    [1, 12],
    [0, 7],
  ]
  for (let i = 0; i < 5; i++) {
    if (!matchCronField(fields[i], vals[i], bounds[i][0], bounds[i][1], i === 4)) {
      return false
    }
  }
  return true
}

/** 判断给定本地时间 `d`（精确到分钟）是否命中 Cron 表达式（支持分号 `;` 分隔多条 5 段表达式）。 */
export function matchCronExpr(expr: string, d: Date): boolean {
  const trimmed = expr.trim()
  if (!trimmed) return false
  for (const part of trimmed.split(';')) {
    const sub = part.trim()
    if (sub && matchSingleCronExpr(sub, d)) {
      return true
    }
  }
  return false
}

function parseWeekdayField(dowField: string): { scope: DayScope | 'custom'; days: number[] } | null {
  if (dowField === '*') return { scope: 'every_day', days: [1, 2, 3, 4, 5, 6, 0] }
  if (dowField === '1-5') return { scope: 'workdays', days: [1, 2, 3, 4, 5] }
  const days: number[] = []
  for (const part of dowField.split(',')) {
    if (part.includes('/')) return null
    const range = part.split('-')
    if (range.length === 1) {
      const v = parseIntStrict(range[0])
      if (v === null || v < 0 || v > 7) return null
      days.push(v === 7 ? 0 : v)
    } else if (range.length === 2) {
      const a = parseIntStrict(range[0])
      const b = parseIntStrict(range[1])
      if (a === null || b === null || a < 0 || b > 7 || b < a) return null
      for (let i = a; i <= b; i++) days.push(i === 7 ? 0 : i)
    } else {
      return null
    }
  }
  const norm = normalizeWeekdays(days)
  if (norm.length === 7) return { scope: 'every_day', days: norm }
  if (norm.length === 5 && norm.every((v, idx) => v === idx + 1)) {
    return { scope: 'workdays', days: norm }
  }
  return { scope: 'custom', days: norm }
}

function formatWeekdaysField(days: number[]): string {
  const norm = normalizeWeekdays(days)
  if (norm.length === 0) return '1-5'
  if (norm.length === 7) return '*'
  if (norm.length === 5 && norm.every((v, idx) => v === idx + 1)) return '1-5'
  return norm.join(',')
}

/** 将可视化调度表单状态（`ScheduleState`）编译为标准 5 段式 Cron 表达式；`manual` 返回空串，`custom` 原样透传。 */
export function buildCronFromSchedule(s: ScheduleState): string {
  if (s.mode === 'manual') return ''
  if (s.mode === 'custom') return s.rawCron.trim()

  const dow =
    s.mode === 'weekly'
      ? formatWeekdaysField(s.weekdays)
      : s.dayScope === 'workdays'
        ? '1-5'
        : '*'

  const lo = Math.max(0, Math.min(23, Math.floor(s.startHour)))
  const hi = Math.max(lo, Math.min(23, Math.floor(s.endHour)))
  const min = Math.max(0, Math.min(59, Math.floor(s.minute)))

  if (s.mode === 'minutes') {
    const step = Math.max(1, Math.min(59, Math.floor(s.intervalMinutes)))
    const hourField = s.useHourWindow ? `${lo}-${hi}` : '*'
    return `*/${step} ${hourField} * * ${dow}`
  }

  if (s.mode === 'hours') {
    const step = Math.max(1, Math.min(23, Math.floor(s.intervalHours)))
    let hourField: string
    if (s.useHourWindow) {
      hourField = step === 1 ? `${lo}-${hi}` : `${lo}-${hi}/${step}`
    } else {
      hourField = step === 1 ? '*' : `*/${step}`
    }
    return `${min} ${hourField} * * ${dow}`
  }

  // daily or weekly: group by minute so same-minute points stay a compact single cron,
  // while distinct minutes compile to '; '-separated 5-field cron expressions.
  const sourcePoints: ScheduleTimePoint[] =
    Array.isArray(s.times) && s.times.length > 0
      ? s.times
      : (s.hours.length > 0 ? s.hours : [10]).map((h) => ({ hour: h, minute: min }))
  const normalized = normalizeTimePoints(sourcePoints)
  const fallback = normalized.length > 0 ? normalized : [{ hour: 10, minute: 0 }]

  const grouped = new Map<number, number[]>()
  const groupOrder: number[] = []
  for (const tp of fallback) {
    let bucket = grouped.get(tp.minute)
    if (!bucket) {
      bucket = []
      grouped.set(tp.minute, bucket)
      groupOrder.push(tp.minute)
    }
    bucket.push(tp.hour)
  }
  return groupOrder
    .map((m) => `${m} ${grouped.get(m)!.join(',')} * * ${dow}`)
    .join('; ')
}

function parsePlainTimeSegment(
  expr: string,
): { dowParsed: { scope: DayScope | 'custom'; days: number[] }; times: ScheduleTimePoint[] } | null {
  const fields = expr.trim().split(/\s+/)
  if (fields.length !== 5) return null
  const [minF, hourF, domF, monF, dowF] = fields
  if (domF !== '*' || monF !== '*') return null
  const dowParsed = parseWeekdayField(dowF)
  if (!dowParsed) return null
  const fixedMin = parseIntStrict(minF)
  if (fixedMin === null || fixedMin < 0 || fixedMin > 59) return null
  const times: ScheduleTimePoint[] = []
  for (const hp of hourF.split(',')) {
    const h = parseIntStrict(hp)
    if (h === null || h < 0 || h > 23) return null
    times.push({ hour: h, minute: fixedMin })
  }
  if (times.length === 0) return null
  return { dowParsed, times }
}

/**
 * 将 5 段式 Cron 表达式（含分号 `;` 分隔的多条表达式）逆向解析为可视化表单状态（`ScheduleState`）。
 * 依次尝试识别分钟间隔 -> 小时间隔 -> 固定时间点（每日/每周）；包含日/月限定或非常规组合时安全降级为 `custom` 模式。
 */
export function parseCronToSchedule(expr: string): ScheduleState {
  const base = defaultScheduleState()
  const trimmed = (expr || '').trim()
  if (!trimmed) {
    return { ...base, mode: 'manual', rawCron: '' }
  }
  if (validateCronExpr(trimmed) !== null) {
    return { ...base, mode: 'custom', rawCron: trimmed }
  }

  // Handle ';'-separated multi-expression fixed time points sharing the same weekday scope
  const rawParts = trimmed.split(';').map((p) => p.trim()).filter(Boolean)
  if (rawParts.length > 1) {
    const first = parsePlainTimeSegment(rawParts[0])
    if (!first) {
      return { ...base, mode: 'custom', rawCron: trimmed }
    }
    const baseDowKey = `${first.dowParsed.scope}:${first.dowParsed.days.join(',')}`
    const allTimes: ScheduleTimePoint[] = [...first.times]
    for (let i = 1; i < rawParts.length; i++) {
      const seg = parsePlainTimeSegment(rawParts[i])
      if (!seg) {
        return { ...base, mode: 'custom', rawCron: trimmed }
      }
      const segDowKey = `${seg.dowParsed.scope}:${seg.dowParsed.days.join(',')}`
      if (segDowKey !== baseDowKey) {
        return { ...base, mode: 'custom', rawCron: trimmed }
      }
      allTimes.push(...seg.times)
    }
    const normTimes = normalizeTimePoints(allTimes)
    const uniqHours = Array.from(new Set(normTimes.map((t) => t.hour))).sort((a, b) => a - b)
    const firstMin = normTimes[0]?.minute ?? 0
    if (first.dowParsed.scope === 'custom') {
      return {
        ...base,
        mode: 'weekly',
        weekdays: first.dowParsed.days,
        hours: uniqHours,
        minute: firstMin,
        times: normTimes,
        rawCron: trimmed,
      }
    }
    return {
      ...base,
      mode: 'daily',
      dayScope: first.dowParsed.scope,
      weekdays: first.dowParsed.days,
      hours: uniqHours,
      minute: firstMin,
      times: normTimes,
      rawCron: trimmed,
    }
  }

  const fields = trimmed.split(/\s+/)
  if (fields.length !== 5) {
    return { ...base, mode: 'custom', rawCron: trimmed }
  }
  const [minF, hourF, domF, monF, dowF] = fields
  if (domF !== '*' || monF !== '*') {
    return { ...base, mode: 'custom', rawCron: trimmed }
  }
  const dowParsed = parseWeekdayField(dowF)
  if (!dowParsed) {
    return { ...base, mode: 'custom', rawCron: trimmed }
  }

  // 1. Minutes interval: */N (* or H1-H2) * * (* or 1-5)
  const minStepMatch = /^\*\/(\d+)$/.exec(minF)
  if (minStepMatch && dowParsed.scope !== 'custom') {
    const step = Number.parseInt(minStepMatch[1], 10)
    if (hourF === '*') {
      return {
        ...base,
        mode: 'minutes',
        dayScope: dowParsed.scope,
        intervalMinutes: step,
        useHourWindow: false,
        rawCron: trimmed,
      }
    }
    const winMatch = /^(\d+)-(\d+)$/.exec(hourF)
    if (winMatch) {
      const lo = Number.parseInt(winMatch[1], 10)
      const hi = Number.parseInt(winMatch[2], 10)
      return {
        ...base,
        mode: 'minutes',
        dayScope: dowParsed.scope,
        intervalMinutes: step,
        useHourWindow: true,
        startHour: lo,
        endHour: hi,
        rawCron: trimmed,
      }
    }
  }

  // Fixed single minute for hours / daily / weekly
  const fixedMin = parseIntStrict(minF)
  if (fixedMin === null || fixedMin < 0 || fixedMin > 59) {
    return { ...base, mode: 'custom', rawCron: trimmed }
  }

  // 2. Hours interval: M (* | */N | H1-H2 | H1-H2/N) * * (* | 1-5)
  if (dowParsed.scope !== 'custom') {
    if (hourF === '*') {
      return {
        ...base,
        mode: 'hours',
        dayScope: dowParsed.scope,
        intervalHours: 1,
        minute: fixedMin,
        useHourWindow: false,
        rawCron: trimmed,
      }
    }
    const hStepMatch = /^\*\/(\d+)$/.exec(hourF)
    if (hStepMatch) {
      return {
        ...base,
        mode: 'hours',
        dayScope: dowParsed.scope,
        intervalHours: Number.parseInt(hStepMatch[1], 10),
        minute: fixedMin,
        useHourWindow: false,
        rawCron: trimmed,
      }
    }
    const hWinStepMatch = /^(\d+)-(\d+)(?:\/(\d+))?$/.exec(hourF)
    if (hWinStepMatch) {
      const lo = Number.parseInt(hWinStepMatch[1], 10)
      const hi = Number.parseInt(hWinStepMatch[2], 10)
      const step = hWinStepMatch[3] ? Number.parseInt(hWinStepMatch[3], 10) : 1
      return {
        ...base,
        mode: 'hours',
        dayScope: dowParsed.scope,
        intervalHours: step,
        minute: fixedMin,
        useHourWindow: true,
        startHour: lo,
        endHour: hi,
        rawCron: trimmed,
      }
    }
  }

  // 3. Fixed hours list: M H1,H2 * * DOW -> daily (if every_day/workdays) or weekly (if custom weekdays)
  const hourParts = hourF.split(',')
  const parsedHours: number[] = []
  let allPlainHours = true
  for (const hp of hourParts) {
    const v = parseIntStrict(hp)
    if (v === null || v < 0 || v > 23) {
      allPlainHours = false
      break
    }
    parsedHours.push(v)
  }
  if (allPlainHours && parsedHours.length > 0) {
    const uniq = Array.from(new Set(parsedHours)).sort((a, b) => a - b)
    const normTimes = uniq.map((h) => ({ hour: h, minute: fixedMin }))
    if (dowParsed.scope === 'custom') {
      return {
        ...base,
        mode: 'weekly',
        weekdays: dowParsed.days,
        hours: uniq,
        minute: fixedMin,
        times: normTimes,
        rawCron: trimmed,
      }
    }
    return {
      ...base,
      mode: 'daily',
      dayScope: dowParsed.scope,
      weekdays: dowParsed.days,
      hours: uniq,
      minute: fixedMin,
      times: normTimes,
      rawCron: trimmed,
    }
  }

  return { ...base, mode: 'custom', rawCron: trimmed }
}

function formatWeekdaysText(days: number[]): string {
  const norm = normalizeWeekdays(days)
  if (norm.length === 7) return '每天'
  if (norm.length === 5 && norm.every((v, i) => v === i + 1)) return '工作日'
  const map: Record<number, string> = { 0: '日', 1: '一', 2: '二', 3: '三', 4: '四', 5: '五', 6: '六' }
  return '每周' + norm.map((d) => map[d]).join('、')
}

/** 生成人类可读的中文调度摘要，供规则卡片、报告模板列表与机器人推送配置直接展示。 */
export function describeCronExpr(expr: string): string {
  const trimmed = (expr || '').trim()
  if (!trimmed) return '仅手动触发'
  const err = validateCronExpr(trimmed)
  if (err) return `表达式无效 (${trimmed})`

  const s = parseCronToSchedule(trimmed)
  if (s.mode === 'manual') return '仅手动触发'

  const dayText = s.mode === 'weekly' ? formatWeekdaysText(s.weekdays) : s.dayScope === 'workdays' ? '工作日' : '每天'

  if (s.mode === 'minutes') {
    const win = s.useHourWindow ? `${pad2(s.startHour)}:00–${pad2(s.endHour)}:59 ` : ''
    return `${dayText} · ${win}每隔 ${s.intervalMinutes} 分钟`
  }

  if (s.mode === 'hours') {
    const minSuffix = s.minute === 0 ? '整点' : `第 ${s.minute} 分`
    if (s.useHourWindow) {
      const freq = s.intervalHours === 1 ? '每小时' : `每隔 ${s.intervalHours} 小时`
      return `${dayText} · ${pad2(s.startHour)}:${pad2(s.minute)}–${pad2(s.endHour)}:${pad2(s.minute)} ${freq}`
    }
    const freq = s.intervalHours === 1 ? `每小时${minSuffix}` : `每隔 ${s.intervalHours} 小时${minSuffix}`
    return `${dayText} · ${freq}`
  }

  if (s.mode === 'daily' || s.mode === 'weekly') {
    const points =
      Array.isArray(s.times) && s.times.length > 0
        ? s.times
        : s.hours.map((h) => ({ hour: h, minute: s.minute }))
    const times = points.map((tp) => `${pad2(tp.hour)}:${pad2(tp.minute)}`).join('、')
    return `${dayText} · ${times}`
  }

  return `自定义计划 (${trimmed})`
}

/**
 * 从基准时间 `from` 的下一分钟起逐分钟向前扫描（上限 14 天 / 20160 步），推算最近 `count` 次触发时刻的友好文案，
 * 供 `SchedulePicker` 实时验证调度计划是否符合预期。
 */
export function previewNextRuns(expr: string, count = 3, from = new Date()): string[] {
  const trimmed = (expr || '').trim()
  if (!trimmed || validateCronExpr(trimmed) !== null) return []
  const results: string[] = []
  const cursor = new Date(from.getTime())
  cursor.setSeconds(0, 0)
  cursor.setMinutes(cursor.getMinutes() + 1)

  // Scan up to 14 days (20160 minutes)
  const maxSteps = 20160
  const todayStart = new Date(from.getFullYear(), from.getMonth(), from.getDate()).getTime()
  const dayMs = 86400 * 1000
  const wkNames = ['周日', '周一', '周二', '周三', '周四', '周五', '周六']

  for (let i = 0; i < maxSteps && results.length < count; i++) {
    if (matchCronExpr(trimmed, cursor)) {
      const cDay = new Date(cursor.getFullYear(), cursor.getMonth(), cursor.getDate()).getTime()
      const diffDays = Math.round((cDay - todayStart) / dayMs)
      const hm = `${pad2(cursor.getHours())}:${pad2(cursor.getMinutes())}`
      if (diffDays === 0) results.push(`今天 ${hm}`)
      else if (diffDays === 1) results.push(`明天 ${hm}`)
      else results.push(`${cursor.getMonth() + 1}/${cursor.getDate()}(${wkNames[cursor.getDay()]}) ${hm}`)
    }
    cursor.setMinutes(cursor.getMinutes() + 1)
  }
  return results
}
