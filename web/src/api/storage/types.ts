/** 数据集形态（对应 storage.DataKind）。 */
export const DataKind = {
  UNSPECIFIED: 0,
  RECORD: 1,
  TIME_SERIES: 2
} as const;
export type DataKind = (typeof DataKind)[keyof typeof DataKind];

/** 列的值类型（对应 storage.FieldValueType）。 */
export const FieldValueType = {
  UNSPECIFIED: 0,
  STRING: 1,
  INT: 2,
  DOUBLE: 3,
  BOOL: 4,
  TIME: 5,
  JSON: 6,
  BYTES: 7
} as const;
export type FieldValueType = (typeof FieldValueType)[keyof typeof FieldValueType];

/** 空值标记（对应 storage.NullValue）。 */
export const NullValue = {
  UNSPECIFIED: 0,
  NULL: 1
} as const;
export type NullValue = (typeof NullValue)[keyof typeof NullValue];

/** 过滤比较符（对应 storage.FilterOp）。 */
export const FilterOp = {
  UNSPECIFIED: 0,
  EQ: 1,
  NE: 2,
  GT: 3,
  GTE: 4,
  LT: 5,
  LTE: 6,
  IN: 7,
  NOT_IN: 8,
  LIKE: 9,
  BETWEEN: 10,
  NOT_LIKE: 11
} as const;
export type FilterOp = (typeof FilterOp)[keyof typeof FilterOp];

/** 过滤条件之间的组合方式（对应 storage.FilterLogical）。 */
export const FilterLogical = {
  AND: 0,
  OR: 1
} as const;
export type FilterLogical = (typeof FilterLogical)[keyof typeof FilterLogical];

export { TotalMode, TotalState } from "@/api/page";
export type { Page, PageResult } from "@/api/page";
export type { RetInfo } from "@/api/ret-info";

export interface TimeRange {
  start_time?: string;
  end_time?: string;
}

export interface VersionRange {
  start_version?: string;
  end_version?: string;
}

export interface TypedValueList {
  values: TypedValue[];
}

export interface TypedValue {
  string_value?: string;
  int_value?: string;
  double_value?: number;
  bool_value?: boolean;
  time_value?: string;
  json_value?: string;
  bytes_value?: string;
  list_value?: TypedValueList;
  null_value?: NullValue;
}

export interface FieldValue {
  field_id: string;
  value: TypedValue;
}

export interface SortSpec {
  field_name: string;
  desc?: boolean;
}

export interface FilterCond {
  column: string;
  op: FilterOp;
  values: TypedValue[];
}

export interface FilterGroup {
  conds: FilterCond[];
  logical?: FilterLogical;
}

export interface FilterSpec {
  groups: FilterGroup[];
  group_logical?: FilterLogical;
}

export interface DataSource {
  space_id: string;
  data_source_id: string;
  name: string;
  status: string;
  /** 创建、更新时刻：Unix 毫秒（数字字符串）。 */
  created_at?: string;
  updated_at?: string;
  /** 业务含义放在属性里，Storage 原样保存。 */
  attributes?: Record<string, string>;
}

export interface Subject {
  space_id: string;
  subject_id: string;
  name: string;
  timezone?: string;
  status: string;
  /** 创建、更新时刻：Unix 毫秒（数字字符串）。 */
  created_at?: string;
  updated_at?: string;
  attributes?: Record<string, string>;
}

export type TagMode = "auto" | "manual";
export type TagMemberStatus = "active" | "inactive";

export interface Tag {
  space_id: string;
  tag_id: string;
  tag_name: string;
  description?: string;
  mode: TagMode;
  builtin?: boolean;
  active_count?: number;
  inactive_count?: number;
  /** 创建、更新时刻：Unix 毫秒（数字字符串）。 */
  created_at?: string;
  updated_at?: string;
  /** 市场类型与同步配置放在属性里：market_type、sync.source、sync.cron、sync.timezone。 */
  attributes?: Record<string, string>;
}

export interface TagMember {
  space_id: string;
  tag_id?: string;
  status?: TagMemberStatus;
  /** 失效时刻：Unix 毫秒（数字字符串），在册成员为 "0"。 */
  inactive_at?: string;
  subject: Subject;
  tag_ids?: string[];
  /** 成员在这个标签（市场）上的交易状态：trading、suspended、delisted；还没检测过为空 */
  trading_status?: string;
}

export interface TagReference {
  dataset_id: string;
  dataset_name?: string;
  collector_task_id?: string;
}

export interface Dataset {
  space_id: string;
  dataset_id: string;
  data_source_id: string;
  name: string;
  description?: string;
  data_kind: DataKind;
  /** 时序 Dataset 的唯一频率；记录型 Dataset 可为空。 */
  frequency?: string;
  status: string;
  /** 只读的生效保留期："<n>h" 或 "forever"，由 Storage 策略按空间与频率解析。 */
  retention?: string;
  /** 保留期来源：default（全局默认）、space（空间覆盖）、record（记录型不过期）。 */
  retention_source?: string;
  revision?: string;
  subject_tags?: string[];
  /** 周期对齐方式：epoch_utc 或 session。 */
  alignment?: string;
  /** 周期截止前允许迟到的秒数；0 或缺省表示用 Storage 的默认值。 */
  allowed_lateness_seconds?: number;
  /** 查询索引维护的先后：越小越先，0（缺省）最先。 */
  maintenance_priority?: number;
  /** 创建、更新时刻：Unix 毫秒（数字字符串）。 */
  created_at?: string;
  updated_at?: string;
  attributes?: Record<string, string>;
}

export interface DatasetColumn {
  space_id: string;
  dataset_id: string;
  column_name: string;
  value_type: FieldValueType;
  /** 界面显示名，建列时必填。 */
  display_name: string;
  /** 界面分组名（中文，一级），可以为空。 */
  group?: string;
  required?: boolean;
  aliases?: string[];
  /** active 或 disabled：disabled 的列读取时隐藏，数据保留。 */
  status: string;
  /** 创建、更新时刻：Unix 毫秒（数字字符串）。 */
  created_at?: string;
  updated_at?: string;
  attributes?: Record<string, string>;
}

export interface ResultColumn {
  column_name: string;
  value_type: FieldValueType;
  display_name?: string;
}

export interface TimeSeriesSelector {
  subject_id: string;
  frequency: string;
  series_tag?: string;
}

export interface TimeSeriesRowKey {
  subject_id: string;
  frequency: string;
  data_time: string;
  series_tag?: string;
}

export interface RecordRowKey {
  record_id: string;
  /** 检索请求（SearchRecordRows）里省略或空值表示匹配任意版本（由 version_range 约束）；写入与响应中非空。 */
  version?: string;
}

export interface RowKey {
  space_id: string;
  dataset_id: string;
  time_series?: TimeSeriesRowKey;
  record?: RecordRowKey;
}

/** Storage 读写共用的行消息：行只有键和字段。 */
export interface Row {
  key: RowKey;
  fields?: FieldValue[];
}
