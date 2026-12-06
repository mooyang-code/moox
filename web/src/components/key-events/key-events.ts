/** 关键事件（带事件名的结构化日志，日志中心保存 7 天）的展示辅助。 */

import type { LogRow } from "@/api/logcenter";

/** 关键事件名 → 中文名；没有登记的原样显示。 */
export const KEY_EVENT_LABELS: Record<string, string> = {
  collector_subject_change: "标的变更",
  collector_fetch_plan_applied: "采集计划",
  admin_login: "登录",
  process_started: "组件启动",
  lifecycle_pause: "暂停",
  lifecycle_resume: "恢复",
  lifecycle_release: "解除暂停"
};

/** 采集名单变化相关的事件：采集运行状态页的“标的变更记录”只看这些。 */
export const SUBJECT_CHANGE_EVENTS = ["collector_subject_change", "collector_fetch_plan_applied"];

export function keyEventLabel(event?: string) {
  return KEY_EVENT_LABELS[event || ""] || event || "-";
}

/** 事件所属空间：各模块写事件时都用字段 space_id，不属于任何空间的事件没有这个字段。 */
export function eventSpaceId(row: LogRow) {
  return row.fields?.space_id || "";
}

/** 空间作用域：给 spaceId 查这个空间，global 查不属于任何空间的系统事件，都不给表示不限空间。 */
export type EventScope = { spaceId?: string; global?: boolean };

/**
 * 关键事件的 LogsQL。事件名与空间都写在顶层、用精确匹配，日志中心能按块头与布隆过滤器跳过无关的块
 * （`in(...)` 与 `OR` 只能逐行判断，所以只有在确实要查多个事件名时才用）。
 * events 为空表示查全部带事件名的日志。
 */
export function keyEventsLogsQL(events: string[], scope: EventScope = {}): string {
  const quoted = events.map(event => JSON.stringify(event));
  const parts = [quoted.length === 1 ? `event:=${quoted[0]}` : quoted.length ? `event:in(${quoted.join(", ")})` : "event:*"];
  if (scope.global) parts.push('space_id:""');
  else if (scope.spaceId) parts.push(`space_id:=${JSON.stringify(scope.spaceId)}`);
  return parts.join(" ");
}

/** 事件的字段按键名排序，详情里按这个顺序列出（便于对比两条事件）。 */
export function eventFields(row: LogRow): Array<[string, string]> {
  return Object.entries(row.fields ?? {}).sort(([a], [b]) => a.localeCompare(b));
}
