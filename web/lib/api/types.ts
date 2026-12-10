// Types of the admin API (docs/api.md). Optional fields are ones the engine
// may not send yet; every consumer must cope with their absence.

export type StatusClass = "1xx" | "2xx" | "3xx" | "4xx" | "5xx" | "other";

export interface Bucket {
  le_ms: number;
  count: number;
}

export type BreakerState = "closed" | "open" | "half_open";

/**
 * Per-stage counts for a snapshot window. Not sent by the engine yet (see the
 * web report); when absent the dashboard derives them from Prometheus.
 */
export interface StageCounts {
  limited?: number;
  shed?: number;
  faults?: { delay?: number; status?: number; drop?: number };
  retries?: number;
  hedges?: number;
}

export interface RouteSnapshot {
  route: string;
  window_s: number;
  count: number;
  errors: number;
  rps: number;
  error_rate: number;
  p50_ms: number;
  p95_ms: number;
  p99_ms: number;
  max_ms: number;
  buckets: Bucket[];
  codes: Partial<Record<StatusClass, number>>;
  stages?: StageCounts;
  breaker?: { state: BreakerState; retry_in_s?: number };
}

export interface StatsResponse {
  rules_version: number;
  window_s: number;
  routes: RouteSnapshot[];
}

export interface SeriesPoint {
  time: string;
  count: number;
  errors: number;
  p50_ms: number;
  p95_ms?: number;
  p99_ms: number;
}

export interface SeriesResponse {
  route: string;
  points: SeriesPoint[];
}

export interface RunProgress {
  id: string;
  name: string;
  status: "running" | "completed" | "stopped" | string;
  elapsed_s: number;
  duration_s: number;
  stage: number;
  step: number;
  offered_rps: number;
  achieved_rps: number;
  latency_p99_ms: number;
  error_rate: number;
  sent: number;
  missed: number;
  slo_crossed: boolean;
}

/** Policy figures per route as the dashboard server derives them. */
export interface RoutePolicy {
  /** 429 answers of the limiter, per second. */
  limited_rps?: number;
  /** Injected faults per second, by type. */
  faults_rps?: { delay?: number; status?: number; drop?: number };
  breaker?: BreakerState;
  retries_rps?: number;
  hedges_rps?: { won?: number; lost?: number; cancelled?: number };
  budget_exhausted_rps?: { retry?: number; hedge?: number };
}

export interface PolicySnapshot {
  /** Where the figures came from; "none" when no source answered. */
  source: "engine" | "prometheus" | "none";
  /** Age of the figures in seconds (Prometheus lags the live frames). */
  age_s?: number;
  routes: Record<string, RoutePolicy>;
}

export interface StatsFrame {
  type: "stats";
  time: string;
  rules_version: number;
  routes: { route: string; second: RouteSnapshot; minute: RouteSnapshot }[];
  runs?: RunProgress[];
  /** Added by the dashboard server's relay. */
  policy?: PolicySnapshot;
}

// ---------------------------------------------------------------- rules

export interface Match {
  path_prefix: string;
  method?: string[];
}

export interface RateLimitRule {
  algo: "token_bucket" | "sliding_window" | string;
  limit: number;
  window: string;
  key?: string;
}

export interface BreakerRule {
  error_rate: number;
  min_requests: number;
  open_for: string;
}

export interface FaultRule {
  type: "delay" | "status" | "drop" | string;
  ms?: number;
  jitter_ms?: number;
  code?: number;
  body?: string;
  probability: number;
}

export interface RetryRule {
  attempts: number;
  budget_ratio: number;
  min_per_second?: number;
  on?: string[];
  backoff?: string;
}

export interface HedgeRule {
  after: string;
  max_extra?: number;
  budget_ratio?: number;
  min_delay?: string;
  max_delay?: string;
}

export interface RouteRule {
  match: Match;
  upstream: string;
  rate_limit?: RateLimitRule;
  breaker?: BreakerRule;
  faults?: FaultRule[];
  retry?: RetryRule;
  hedge?: HedgeRule;
  timeout?: string;
  body_timeout?: string;
}

export interface UpstreamRule {
  url?: string;
  endpoints?: string[];
}

export interface RuleSet {
  version?: number;
  upstreams?: Record<string, UpstreamRule>;
  routes: RouteRule[];
}

export interface RulesVersion {
  version: number;
  created_at: string;
  source: "file" | "sighup" | "api" | "rollback" | string;
  note?: string;
  routes: number;
  current: boolean;
  rules?: RuleSet;
}

export interface VersionsResponse {
  current: number;
  versions: RulesVersion[];
}

export interface ValidateResponse {
  valid: boolean;
  routes?: number;
  upstreams?: number;
}

export interface ApiError {
  error: string;
  details?: string[];
}

// ---------------------------------------------------------------- captures

export interface CaptureSummary {
  id: string;
  time: string;
  route: string;
  method: string;
  host: string;
  path: string;
  query?: string;
  status: number;
  duration_ms: number;
  req_size: number;
  resp_size: number;
  req_truncated: boolean;
  resp_truncated: boolean;
  upstream?: string;
  error?: string;
  replay_of?: string;
  attempts?: number;
  /** Fault tag; not sent by the engine yet. */
  fault?: string;
}

export interface CaptureStore {
  len: number;
  capacity: number;
  dropped: number;
  skipped: number;
  write_errors: number;
  last_error?: string;
  persistent: boolean;
}

export interface CaptureList {
  captures: CaptureSummary[];
  count: number;
  stored: number;
  next_before?: string;
  partial?: boolean;
  store?: CaptureStore;
}

export type HeaderMap = Record<string, string[]>;

export interface CaptureDetail extends CaptureSummary {
  upstream?: string;
  req_header?: HeaderMap;
  req_body?: string;
  req_body_encoding?: "base64";
  resp_header?: HeaderMap;
  resp_body?: string;
  resp_body_encoding?: "base64";
  req_header_truncated?: boolean;
  resp_header_truncated?: boolean;
}

export interface JsonChange {
  op: "add" | "remove" | "change";
  path: string;
  from?: unknown;
  to?: unknown;
}

export interface TextLine {
  op: "equal" | "add" | "remove" | "skip";
  text?: string;
  count?: number;
}

export interface BodyDiff {
  kind: "json" | "text" | "binary";
  equal: boolean;
  from_size?: number;
  to_size?: number;
  changes?: JsonChange[];
  lines?: TextLine[];
  approximate?: boolean;
  truncated?: boolean;
}

export interface ResponseDiff {
  equal: boolean;
  status?: { from: number; to: number };
  headers?: { name: string; from?: string[]; to?: string[] }[];
  body?: BodyDiff;
  body_truncated?: boolean;
}

export interface ReplayEdits {
  method?: string;
  path?: string;
  query?: string;
  headers?: { set?: Record<string, string>; remove?: string[] };
  body?: unknown;
}

export interface ReplayResponse {
  entry: CaptureDetail;
  replay_of: string;
  dropped_headers?: string[] | null;
  dropped_query?: string[] | null;
  diff: ResponseDiff;
}

export interface DiffResponse {
  from: string;
  to: string;
  diff: ResponseDiff;
}

// ---------------------------------------------------------------- load runs

export interface Percentiles {
  p50: number;
  p90: number;
  p95: number;
  p99: number;
  max: number;
}

export interface Stage {
  model: "open" | "closed";
  rate?: number;
  to_rate?: number;
  steps?: number;
  concurrency?: number;
  to_concurrency?: number;
  think_time?: string;
  duration: string;
}

export interface Scenario {
  name?: string;
  path: string;
  method?: string;
  headers?: Record<string, string>;
  body?: string;
  timeout?: string;
  max_in_flight?: number;
  target?: string;
  stages: Stage[];
  slo?: { percentile?: number; latency_ms: number; sustain_s?: number };
}

export interface RunSummary {
  duration_s: number;
  offered: number;
  sent: number;
  missed: number;
  late: number;
  canceled: number;
  expired: number;
  responses: number;
  codes: Partial<Record<StatusClass, number>>;
  errors: Record<string, number>;
  error_rate: number;
  offered_rps: number;
  achieved_rps: number;
  latency_ms: Percentiles;
  service_ms: Percentiles;
}

export interface RunPoint {
  t: number;
  time: string;
  stage: number;
  step: number;
  offered: number;
  sent: number;
  missed: number;
  late: number;
  expired: number;
  responses: number;
  codes: Partial<Record<StatusClass, number>>;
  errors: Record<string, number>;
  error_rate: number;
  achieved_rps: number;
  goodput_rps?: number;
  latency_ms: Percentiles;
  service_ms: Percentiles;
}

export interface RunStage {
  stage: number;
  step: number;
  model: "open" | "closed";
  start_s: number;
  rate?: number;
  to_rate?: number;
  concurrency?: number;
  summary: RunSummary;
}

export interface SloResult {
  percentile: number;
  latency_ms: number;
  sustain_s: number;
  crossed: boolean;
  second?: number;
  time?: string;
  stage?: number;
  step?: number;
  offered_rps?: number;
  value_ms?: number;
  last_ok_offered_rps?: number;
  stages?: { stage: number; step: number; value_ms: number; pass: boolean }[];
}

export interface BreakingPoint {
  method: string;
  detected: boolean;
  confidence: "high" | "medium" | "low" | "none" | string;
  reason: string;
  unstable?: boolean;
  points: number;
  peak_goodput_rps?: number;
  knee?: {
    second: number;
    stage: number;
    step: number;
    offered_rps: number;
    goodput_rps: number;
    ratio: number;
    last_ok_offered_rps: number;
    baseline_s: number;
  };
  sustainable?: {
    percentile: number;
    latency_ms: number;
    sustain_s: number;
    found: boolean;
    max_rps?: number;
    from_s?: number;
    to_s?: number;
    value_ms?: number;
    reason?: string;
  };
}

export interface RunReport {
  id: string;
  name: string;
  status: string;
  target: string;
  created: string;
  started?: string;
  ended?: string;
  scenario: Scenario;
  progress: RunProgress;
  summary: RunSummary;
  stages: RunStage[];
  series: RunPoint[];
  slo?: SloResult;
  breaking_point?: BreakingPoint;
}

export interface RunListItem extends RunProgress {
  created: string;
  started?: string;
  ended?: string;
  target: string;
  path: string;
}

export interface RunList {
  runs: RunListItem[];
  limits: {
    max_rps: number;
    max_concurrency: number;
    max_duration_s: number;
    max_runs: number;
    history: number;
  };
}

export interface CompareValue {
  a?: number;
  b?: number;
  delta?: number;
  delta_pct?: number;
}

export interface CompareResponse {
  a: { id: string; name: string; status: string; path: string; duration_s: number };
  b: { id: string; name: string; status: string; path: string; duration_s: number };
  notes: string[];
  overall: Record<string, CompareValue>;
  breaking_point?: {
    knee_offered_rps?: CompareValue;
    sustainable_rps?: CompareValue;
    peak_goodput_rps?: CompareValue;
  };
  slo?: {
    crossing_offered_rps?: CompareValue;
    last_ok_offered_rps?: CompareValue;
  };
}
