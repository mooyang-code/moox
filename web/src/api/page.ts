/** 是否计算精确总数（对应 commonpb.TotalMode）。 */
export const TotalMode = {
  AUTO: 0,
  NONE: 1,
  FORCE_EXACT: 2
} as const;
export type TotalMode = (typeof TotalMode)[keyof typeof TotalMode];

/** total 是否为精确总数（对应 commonpb.TotalState）。 */
export const TotalState = {
  UNKNOWN: 0,
  EXACT: 1,
  SKIPPED: 2
} as const;
export type TotalState = (typeof TotalState)[keyof typeof TotalState];

/** 统一分页请求（对应 commonpb.Page）。 */
export interface Page {
  page?: number;
  size?: number;
  cursor?: string;
}

/** 统一分页响应（对应 commonpb.PageResult）。 */
export interface PageResult {
  page?: number;
  size?: number;
  total?: number;
  has_more?: boolean;
  next_cursor?: string;
  total_state?: TotalState;
}
