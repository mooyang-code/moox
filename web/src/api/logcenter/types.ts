// 日志中心（trpc.moox.logcenter.LogCenter）的请求与响应。
// 响应按 protojson 编码：int64、uint64 是数字字符串，零值、空列表与 false 省略，所以字段都写成可选。

/** 级别：info、warn、error、fatal。 */
export type LogLevel = "info" | "warn" | "error" | "fatal";

/** 方向：desc 新的在前（默认），asc 旧的在前（按追踪号查、实时模式用）。 */
export type LogOrder = "desc" | "asc";

/** 结构化条件（日志中心设计 6.5）：各项之间是 AND，同一项里的多个取值是 OR；都为空表示不过滤。 */
export interface LogFilter {
  components?: string[];
  hosts?: string[];
  levels?: LogLevel[];
  /** 只看错误与关键事件：级别为 error、fatal，或带事件名。 */
  important?: boolean;
  /** 消息子串，区分大小写。 */
  keyword?: string;
  /** 调用位置子串。 */
  caller?: string;
  /** 事件名，精确匹配。 */
  event?: string;
  /** 追踪号，精确匹配。 */
  trace_id?: string;
  /** 字段等于：键为字段名，值精确匹配。 */
  fields?: Record<string, string>;
}

export interface LogQueryReq {
  /** 时间范围 [start_at, end_at)，Unix 毫秒的数字字符串，必填。 */
  start_at: string;
  end_at: string;
  filter?: LogFilter;
  /** 每页最多的行数：默认 100，最多 1000。 */
  limit?: number;
  /** 上一页的 next_cursor 或某一行的 cursor：从它之后接着取。 */
  cursor?: string;
  order?: LogOrder;
}

/** 一行日志。 */
export interface LogRow {
  /** 上报端的日志时间（毫秒数字字符串）。 */
  logged_at?: string;
  level?: string;
  component?: string;
  host?: string;
  /** 上报进程的启动号（字符串）。 */
  boot?: string;
  /** 启动号内的序号（uint64，数字字符串）。 */
  seq?: string;
  trace_id?: string;
  caller?: string;
  event?: string;
  message?: string;
  /** 其余字段。 */
  fields?: Record<string, string>;
  /** 指向这一行，唯一确定一行；作为请求的 cursor 时从它之后接着取。 */
  cursor?: string;
}

export interface LogQueryRsp {
  rows?: LogRow[];
  /** 本页最后一行的游标；本页没有行时原样返回请求的 cursor。 */
  next_cursor?: string;
  /** 同一方向上还有更多的行。 */
  has_more?: boolean;
  /** 条件对应的规范化 LogsQL 文本。 */
  logsql?: string;
}

export interface LogHitsReq {
  start_at: string;
  end_at: string;
  filter?: LogFilter;
}

/** [start_at, start_at + step) 里各级别的条数。 */
export interface LogHitBucket {
  /** 桶的起点（毫秒数字字符串）。 */
  start_at?: string;
  info?: number;
  warn?: number;
  error?: number;
  fatal?: number;
  total?: number;
}

/** 覆盖整个时间范围（截到保留期之后的部分），按时间升序，含条数为 0 的桶。 */
export interface LogHitsRsp {
  /** 桶宽（毫秒数字字符串）。 */
  step?: string;
  buckets?: LogHitBucket[];
  total?: number;
  logsql?: string;
}
