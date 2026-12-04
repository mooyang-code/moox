export type RetInfoCode = number | string | null | undefined;

/** 后端响应里的 ret_info。 */
export interface RetInfo {
  code?: number | string;
  msg?: string;
}

/** 跨模块通用错误码，与 packages/commonpb/moox_common.proto 的 ErrorCode 保持一致。 */
export const ErrorCode = {
  SUCCESS: 0,
  INVALID_PARAM: 1,
  NO_AUTH: 2,
  NO_PERMISSION: 3,
  INNER_ERR: 4,
  NOT_FOUND: 5,
  DATASET_NOT_FOUND: 6,
  SUBJECT_NOT_FOUND: 7,
  FIELD_NOT_FOUND: 8,
  FACTOR_NOT_FOUND: 9,
  VIEW_NOT_FOUND: 10,
  VIEW_NOT_READY: 11,
  VIEW_COLUMN_NOT_FOUND: 12,
  QUERY_SHAPE_UNSUPPORTED: 13,
  CONFLICT: 14,
  SPACE_NOT_FOUND: 15,
  ENGINE_CAPABILITY_UNSUPPORTED: 16,
  DIMENSION_VALUE_INVALID: 17,
  SUBJECT_NOT_IN_DATASET: 18,
  TRADE_SESSION_NOT_READY: 19,
  TRADE_ADOPTION_REQUIRED: 20,
  LOG_STORAGE_FULL: 21
} as const;

export type ErrorCodeValue = (typeof ErrorCode)[keyof typeof ErrorCode];

const successCodes = new Set<RetInfoCode>([ErrorCode.SUCCESS, String(ErrorCode.SUCCESS), "SUCCESS"]);

export function isRetInfoSuccess(code: RetInfoCode): boolean {
  return successCodes.has(code);
}
