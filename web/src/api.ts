// Typed client for llm-proxy's JSON APIs. Field names match the
// Go structs' json tags exactly (internal/server/stats.go, dashboard.go).

export interface Percentiles {
  p50: number
  p90: number
  p99: number
}

export interface ModelStat {
  backend: string
  model: string
  requests: number
  successes: number
  uptime: number
  ttft_seconds: Percentiles
  e2e_seconds: Percentiles
  throughput_tps: Percentiles
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  cache_rate: number
  tool_calls: number
  tool_errors: number
  tool_error_rate: number
  status_codes?: Record<string, number>
}

export interface UpstreamErrorEvent {
  at: string
  backend: string
  model: string
  status: string // HTTP code as text; "error" = the request never got a response
  message?: string
  request_id?: string
}

export interface InspectedRequest {
  id: string
  at: string
  proxy_request_id?: string
  backend: string
  model: string
  kind?: string
  status: string
  error?: string
}

// Key/type structure of a JSON value. Types is a union because one location
// can hold different types across array items or repeated stream events.
export interface ShapeNode {
  types?: string[]
  keys?: Record<string, ShapeNode>
  items?: ShapeNode
  cut?: boolean
}

export interface ShapeBody {
  format: string // json | sse | empty | unparsed | truncated
  shape?: ShapeNode
  events?: Record<string, ShapeNode>
  order?: string[]
  skipped?: number
  truncated?: boolean
}

export interface ShapeChange {
  path: string
  kind: 'added' | 'removed' | 'retyped' | 'format'
  from?: string[]
  to?: string[]
}

export interface DiffReport {
  changes?: ShapeChange[]
  added: number
  removed: number
  retyped: number
  cut?: boolean
  identical?: boolean
}

// The four sides of one attempt across the translation matrix, plus the
// structural diff at each hop. Values are never recorded.
export interface ShapeTrace {
  client_kind?: string
  wire_kind?: string
  request_client?: ShapeNode
  request_upstream?: ShapeNode
  request_changes?: DiffReport
  response_upstream?: ShapeBody
  response_client?: ShapeBody
  response_changes?: DiffReport
}

export interface DiffSummary {
  recorded: boolean
  changed: boolean
  added: number
  removed: number
  retyped: number
  cut?: boolean
}

export interface ShapeSummary {
  id: string
  at: string
  proxy_request_id?: string
  backend: string
  model: string
  kind?: string
  client_kind?: string
  status: string
  request_changes: DiffSummary
  response_changes: DiffSummary
}

export interface ShapesResponse { shapes: ShapeSummary[] }

export interface ShapeDetail {
  id: string
  at: string
  proxy_request_id?: string
  backend: string
  model: string
  kind?: string
  status: string
  shapes: ShapeTrace
}

export interface RequestsResponse { requests: InspectedRequest[] }

export interface UpstreamErrorsResponse {
  errors: UpstreamErrorEvent[]
}

export interface StatsResponse {
  models: ModelStat[]
}

export interface SeriesPoint {
  ts: string
  value: number
}

export interface StatsSeries {
  requests: SeriesPoint[]
  success_rate: SeriesPoint[]
  ttft_p50: SeriesPoint[]
  e2e_p50: SeriesPoint[]
  throughput_p50: SeriesPoint[]
  tokens_in: SeriesPoint[]
  tokens_out: SeriesPoint[]
  tool_calls: SeriesPoint[]
  tool_errors: SeriesPoint[]
}

export interface StatsSeriesResponse {
  models: string[]
  series: StatsSeries
}

export type ScopedStatsSeriesResponse = StatsSeriesResponse

export async function fetchBackendStatsSeries(
  backend: string,
  range: string,
  model?: string,
  signal?: AbortSignal,
): Promise<ScopedStatsSeriesResponse> {
  const path = model
    ? `/api/stats/backends/${encodeURIComponent(backend)}/${encodeURIComponent(model)}`
    : `/api/stats/backends/${encodeURIComponent(backend)}`
  const data = await getJSON<NullableStatsSeriesResponse>(`${path}?range=${encodeURIComponent(range)}`, 'GET', signal)
  return normalizeStatsSeries(data)
}

type NullableStatsSeriesResponse = {
  models?: string[] | null
  series?: { [Key in keyof StatsSeries]?: StatsSeries[Key] | null } | null
}

// The server zero-fills every interval. For ratios and percentiles a zero in
// an interval without requests is not a measurement, so it becomes NaN: the
// timestamp stays on the axis, while charts and tables show no sample.
function maskIdle(points: SeriesPoint[] | null | undefined, idle: Set<string>): SeriesPoint[] {
  if (!points) return []
  if (!idle.size) return points
  return points.map((point) => idle.has(point.ts) ? { ts: point.ts, value: Number.NaN } : point)
}

function normalizeStatsSeries(data: NullableStatsSeriesResponse): StatsSeriesResponse {
  const requests = data.series?.requests ?? []
  const idle = new Set(requests.filter((point) => point.value === 0).map((point) => point.ts))
  return {
    models: data.models ?? [],
    series: {
      requests,
      success_rate: maskIdle(data.series?.success_rate, idle),
      ttft_p50: maskIdle(data.series?.ttft_p50, idle),
      e2e_p50: maskIdle(data.series?.e2e_p50, idle),
      throughput_p50: maskIdle(data.series?.throughput_p50, idle),
      tokens_in: data.series?.tokens_in ?? [],
      tokens_out: data.series?.tokens_out ?? [],
      tool_calls: data.series?.tool_calls ?? [],
      tool_errors: data.series?.tool_errors ?? [],
    },
  }
}

export interface OverviewBackend {
  name: string
  enabled: boolean
  host: string
  hasKey: boolean
  authLabel: string
  authConfigured: boolean
  models: string[] | null
  modelCredits?: Record<string, string>
  catalogOK: boolean
}

export interface OverviewRoute {
  model: string
  backend: string
  upstream: string
}

export interface Overview {
  name: string
  version: string
  listen: string
  authEnabled: boolean
  backends: OverviewBackend[]
  routes: OverviewRoute[]
  stats?: ModelStat[]
  grokUsage: GrokUsageMetadata
  zcodeUsage: ZcodeUsageMetadata
  minimaxUsage?: GrokUsageMetadata
  openDesignUsage?: GrokUsageMetadata
  zaiUsage?: GrokUsageMetadata
  minimaxTokenPlanUsage?: GrokUsageMetadata
  deepseekUsage?: GrokUsageMetadata
  hasDefault: boolean
  defaultRoute: OverviewRoute
  exampleModel: string
  claudeSnippet: string
  codexSnippet: string
}

export interface GrokUsageMetadata {
  configured: boolean
  available: boolean
  error?: string
}

export type ZcodeUsageMetadata = GrokUsageMetadata

export interface ZcodePlanUsage {
  plan_id: string
  user_plan_id?: string
  name?: string
  status?: string
  kind?: string
  reason?: string
  total_units?: number
  used_units?: number
  available_units?: number
  period_start?: number
  period_end?: number
  starts_at?: number
  ends_at?: number
  entitlements?: {
    entitlement_id?: string
    show_name?: string
    period?: string
    effective_at?: number
  }[] | null
}

export interface ZcodeUsage {
  plans: ZcodePlanUsage[]
  fetchedAt: string
}

export interface ZcodeBalance {
  entitlement_id?: string
  plan_id?: string
  show_name?: string
  meter?: string
  capabilities: string[]
  total_units?: number
  used_units?: number
  remaining_units?: number
  available_units?: number
  reserved_units?: number
  expires_at?: number
}

export interface ZcodeQuota extends ZcodeUsage {
  balances: ZcodeBalance[]
}

export interface ZcodeOffer {
  plan_id: string
  name?: string
  description?: string
  starts_at?: number
  ends_at?: number
  grant_units?: number
  unit_type?: string
  period?: string
  entitlements: string[]
  entitlement_details: {
    entitlement_id: string
    show_name?: string
    grant_units?: number
    unit_type?: string
    period?: string
  }[]
}

export interface ZcodeClaimResult {
  ok: boolean
  plan_id: string
  failure_kind?: string
  code?: number | string
  message?: string
  starts_at?: number
  ends_at?: number
}

export interface MiniMaxQuotaWindow {
  remaining_percent?: number
  reset_at_ms?: number
  unlimited: boolean
}

export interface MiniMaxVideoQuota {
  remaining_count?: number
  total_count?: number
  reset_at_ms?: number
  unlimited: boolean
}

export interface MiniMaxCheckinDay {
  day_no: number
  points: number
  bonus_points?: number
  status: 1 | 2 | 3 | 4
  is_today: boolean
}

export interface MiniMaxCheckinPanel {
  scene: number
  days: MiniMaxCheckinDay[]
}

export interface MiniMaxUsage {
  account?: {
    has_token_plan?: boolean
    tier?: string
    expires_at_ms?: number
    credit_balance?: string
    quota_state: 'available' | 'not-subscribed' | 'unavailable'
    quota?: {
      five_hour: MiniMaxQuotaWindow
      weekly: MiniMaxQuotaWindow
      video?: MiniMaxVideoQuota
    }
  }
  checkin?: MiniMaxCheckinPanel
  accountError?: string
  checkinError?: string
  fetchedAt: string
}

export interface OpenDesignWindow {
  label: string
  durationSeconds: number
  resetMode?: string
  usedPercent: number
  remainingPercent: number
  usedCredits: number
  limitCredits: number
  remainingCredits: number
  usedUsd?: number
  limitUsd?: number
  remainingUsd?: number
  resetsAt?: string
}

export interface OpenDesignUsage {
  tier?: string
  eligible: boolean
  funding?: string
  balanceUsd?: string
  windows: OpenDesignWindow[]
  fetchedAt: string
}

export async function fetchOpenDesignUsage(signal?: AbortSignal): Promise<OpenDesignUsage> {
  const usage = await getJSON<OpenDesignUsage>('/api/opendesign/usage', 'GET', signal)
  return { ...usage, windows: usage.windows ?? [] }
}

export interface ZaiWindow {
  kind: 'prompts' | 'tools' | string
  durationSeconds?: number
  usedPercent: number
  used?: number
  limit?: number
  remaining?: number
  resetsAt?: string
  details?: { name: string; usage: number }[]
}

export interface ZaiUsage {
  plan?: string
  level?: string
  windows: ZaiWindow[]
  fetchedAt: string
}

export async function fetchZaiUsage(signal?: AbortSignal): Promise<ZaiUsage> {
  const usage = await getJSON<ZaiUsage>('/api/zai/usage', 'GET', signal)
  return { ...usage, windows: usage.windows ?? [] }
}

export interface MiniMaxTokenPlanUsage {
  quota?: {
    five_hour: MiniMaxQuotaWindow
    weekly: MiniMaxQuotaWindow
    video?: MiniMaxVideoQuota
  }
  fetchedAt: string
}

export async function fetchMiniMaxTokenPlanUsage(signal?: AbortSignal): Promise<MiniMaxTokenPlanUsage> {
  return getJSON<MiniMaxTokenPlanUsage>('/api/minimax-token-plan/usage', 'GET', signal)
}

export interface DeepSeekBalance {
  currency: string
  total: string
  granted: string
  toppedUp: string
}

export interface DeepSeekUsage {
  available: boolean
  balances: DeepSeekBalance[]
  fetchedAt: string
}

export async function fetchDeepSeekUsage(signal?: AbortSignal): Promise<DeepSeekUsage> {
  const usage = await getJSON<DeepSeekUsage>('/api/deepseek/usage', 'GET', signal)
  return { ...usage, balances: usage.balances ?? [] }
}

export interface MiniMaxCheckinResult {
  claim_result: 1 | 2
  day_no: number
  points: number
  expire_at_ms: number
  panel: MiniMaxCheckinPanel
}

export interface GrokUsage {
  available: boolean
  email?: string
  name?: string
  subscriptionTier?: string
  percentUsed: number
  hasPercent: boolean
  limitCents?: number
  usedCents?: number
  remainingCents?: number
  onDemandUsedCents?: number
  onDemandCapCents?: number
  prepaidCents?: number
  periodType?: string
  periodStart?: string
  periodEnd?: string
  fetchedAt: string
}

export class ApiError extends Error {
  status: number
  kind: 'network' | 'http' | 'timeout' | 'parse'
  details?: unknown

  constructor(
    message: string,
    status: number,
    kind: 'network' | 'http' | 'timeout' | 'parse',
    details?: unknown,
  ) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.kind = kind
    this.details = details
  }
}

async function getJSON<T>(url: string, method: 'GET' | 'POST' = 'GET', signal?: AbortSignal, body?: unknown): Promise<T> {
  const timeout = AbortSignal.timeout(method === 'POST' ? 60_000 : 10_000)
  const requestSignal = signal ? AbortSignal.any([signal, timeout]) : timeout
  const checkAborted = () => {
    // Preserve query cancellation instead of turning it into a retryable error.
    signal?.throwIfAborted()
    if (timeout.aborted) throw new ApiError(`${url}: request timed out`, 0, 'timeout')
  }

  let res: Response
  try {
    res = await fetch(url, {
      method,
      signal: requestSignal,
      ...(method === 'POST' ? { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body ?? {}) } : {}),
    })
  } catch (e) {
    checkAborted()
    throw new ApiError(`${url}: ${e instanceof Error ? e.message : 'network error'}`, 0, 'network')
  }

  if (!res.ok) {
    let message = `${url}: HTTP ${res.status}`
    let details: unknown
    try {
      const text = await res.text()
      if (text) {
        message = text
        try {
          const body = JSON.parse(text)
          details = body
          const detail = typeof body.error === 'string' ? body.error : body.error?.message
          if (typeof detail === 'string') message = detail
          else if (url === '/api/zcode/claim' && typeof body.message === 'string') message = body.message
          else if (url.startsWith('/api/minimax-code/')) {
            message = [body.accountError, body.checkinError].filter((part) => typeof part === 'string').join(' ') || 'MiniMax account information is temporarily unavailable.'
          }
        } catch {
          // Plain-text error responses are already readable.
        }
      }
    } catch {
      checkAborted()
      // An unreadable error body still has a useful HTTP status.
    }
    throw new ApiError(message, res.status, 'http', details)
  }

  const contentType = res.headers.get('content-type') ?? ''
  if (!contentType.includes('application/json')) {
    throw new ApiError(`${url}: expected JSON, got ${contentType || 'unknown content-type'}`, res.status, 'parse')
  }

  try {
    return (await res.json()) as T
  } catch (e) {
    checkAborted()
    throw new ApiError(`${url}: ${e instanceof Error ? e.message : 'parse error'}`, res.status, 'parse')
  }
}

export async function fetchStats(signal?: AbortSignal): Promise<StatsResponse> {
  const data = await getJSON<StatsResponse>('/stats', 'GET', signal)
  return { ...data, models: data.models ?? [] }
}

export async function fetchStatsSeries(range: string, signal?: AbortSignal): Promise<StatsSeriesResponse> {
  const data = await getJSON<NullableStatsSeriesResponse>(`/api/stats?range=${encodeURIComponent(range)}`, 'GET', signal)
  return normalizeStatsSeries(data)
}

export async function fetchOverview(signal?: AbortSignal): Promise<Overview> {
  const data = await getJSON<Overview>('/api/overview', 'GET', signal)
  return { ...data, backends: data.backends ?? [], routes: data.routes ?? [] }
}

export async function fetchGrokUsage(signal?: AbortSignal): Promise<GrokUsage> {
  const data = await getJSON<GrokUsage>('/api/grok/usage', 'GET', signal)
  return { ...data }
}

export async function fetchZcodeUsage(signal?: AbortSignal): Promise<ZcodeUsage> {
  // Go encodes an uninitialized slice as null. Normalize at the API boundary
  // so every consumer sees a collection, including during background refresh.
  const usage = await getJSON<Omit<ZcodeUsage, 'plans'> & { plans?: ZcodePlanUsage[] | null }>('/api/zcode/usage', 'GET', signal)
  return { ...usage, plans: usage.plans ?? [] }
}

export async function fetchZcodeQuota(signal?: AbortSignal): Promise<ZcodeQuota> {
  const quota = await getJSON<Omit<ZcodeQuota, 'plans' | 'balances'> & {
    plans?: ZcodePlanUsage[] | null
    balances?: (Omit<ZcodeBalance, 'capabilities'> & { capabilities?: string[] | null })[] | null
  }>('/api/zcode/quota', 'GET', signal)
  return {
    ...quota,
    plans: quota.plans ?? [],
    balances: (quota.balances ?? []).map((balance) => ({ ...balance, capabilities: balance.capabilities ?? [] })),
  }
}

export async function fetchZcodeOffers(signal?: AbortSignal): Promise<{ plans: ZcodeOffer[] }> {
  const offers = await getJSON<{ plans?: (Omit<ZcodeOffer, 'entitlements' | 'entitlement_details'> & {
    entitlements?: string[] | null
    entitlement_details?: ZcodeOffer['entitlement_details'] | null
  })[] | null }>('/api/zcode/offers', 'GET', signal)
  return { plans: (offers.plans ?? []).map((plan) => ({
    ...plan, entitlements: plan.entitlements ?? [], entitlement_details: plan.entitlement_details ?? [],
  })) }
}

export async function claimZcodeOffer(planID: string): Promise<ZcodeClaimResult> {
  // Only an explicit operator action sends this request. Never retry a claim:
  // a lost response may still have activated the plan.
  let result: ZcodeClaimResult
  try {
    result = await getJSON<ZcodeClaimResult>('/api/zcode/claim', 'POST', undefined, { plan_id: planID })
  } catch (error) {
    const detail = error instanceof ApiError ? error.details as Partial<ZcodeClaimResult> | undefined : undefined
    if (!detail || detail.ok !== false || detail.plan_id !== planID || typeof detail.failure_kind !== 'string') throw error
    result = detail as ZcodeClaimResult
  }
  if (typeof result?.ok !== 'boolean' || result.plan_id !== planID) {
    throw new ApiError('Could not confirm the ZCode claim result.', 0, 'parse')
  }
  return result
}

export async function fetchMiniMaxUsage(signal?: AbortSignal): Promise<MiniMaxUsage> {
  const usage = await getJSON<MiniMaxUsage>('/api/minimax-code/usage', 'GET', signal)
  return {
    ...usage,
    checkin: usage.checkin ? { ...usage.checkin, days: usage.checkin.days ?? [] } : undefined,
  }
}

export async function claimMiniMaxCheckin(): Promise<MiniMaxCheckinResult> {
  // Claims are never retried automatically: a lost response may still have
  // awarded credits. The card refreshes the status after every attempt.
  const claim = await getJSON<MiniMaxCheckinResult>('/api/minimax-code/checkin', 'POST')
  return { ...claim, panel: { ...claim.panel, days: claim.panel?.days ?? [] } }
}

export async function fetchUpstreamErrors(signal?: AbortSignal): Promise<UpstreamErrorsResponse> {
  const data = await getJSON<UpstreamErrorsResponse>('/api/stats/errors', 'GET', signal)
  return { ...data, errors: data.errors ?? [] }
}

export async function fetchRequests(signal?: AbortSignal): Promise<RequestsResponse> {
  const data = await getJSON<RequestsResponse>('/api/requests', 'GET', signal)
  return { ...data, requests: data.requests ?? [] }
}

export function fetchRequest(id: string, signal?: AbortSignal): Promise<InspectedRequest> {
  return getJSON<InspectedRequest>(`/api/requests/${encodeURIComponent(id)}`, 'GET', signal)
}

export async function fetchShapes(signal?: AbortSignal): Promise<ShapesResponse> {
  const data = await getJSON<ShapesResponse>('/api/shapes', 'GET', signal)
  return { ...data, shapes: data.shapes ?? [] }
}

export function fetchShape(id: string, signal?: AbortSignal): Promise<ShapeDetail> {
  return getJSON<ShapeDetail>(`/api/shapes/${encodeURIComponent(id)}`, 'GET', signal)
}
