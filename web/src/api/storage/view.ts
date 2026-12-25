import { call, RequestError, type CallOptions } from "@/api/http";
import { ErrorCode } from "@/api/ret-info";
import type {
  FilterSpec,
  Page,
  PageResult,
  RecordRowKey,
  ResultColumn,
  RetInfo,
  Row,
  SortSpec,
  TimeRange,
  TimeSeriesSelector,
  TotalMode,
  VersionRange
} from "./types";

/** Storage 的调用。 */
const callStorage = <TReq extends object, TRsp>(method: string, req: TReq, options?: CallOptions) =>
  call<TReq, TRsp>("storage", method, req, options);

export interface QueryTimeSeriesRowsReq {
  space_id: string;
  dataset_id: string;
  selectors?: TimeSeriesSelector[];
  time_range?: TimeRange;
  column_names?: string[];
  filter?: FilterSpec;
  sorts?: SortSpec[];
  page?: Page;
  limit?: number;
  total_mode?: TotalMode;
}

export interface SearchRecordRowsReq {
  space_id: string;
  dataset_id: string;
  keys?: RecordRowKey[];
  text_query?: string;
  version_range?: VersionRange;
  filter?: FilterSpec;
  sorts?: SortSpec[];
  column_names?: string[];
  page?: Page;
}

/** 检索、查询的共同响应。min_data_time、max_data_time 是回答本次查询的索引里最早、最晚一行的 data_time；
 *  complete 表示请求区间完全落在这两者之间。 */
export interface RowsRsp {
  ret_info: RetInfo;
  columns: ResultColumn[];
  rows: Row[];
  page_result: PageResult;
  min_data_time: string;
  max_data_time: string;
  complete: boolean;
}

/** 回答查询的活动索引版本；revision 是 uint64 的数字字符串。 */
export interface IndexVersion {
  index_id: string;
  revision: string;
}

export interface QueryTimeSeriesRowsRsp extends RowsRsp {
  index?: IndexVersion;
  /** 活动索引每条序列至少保留的最近行数（uint64 的数字字符串），"0" 表示未知 */
  retained_rows_per_series: string;
}

export function queryTimeSeriesRows(req: QueryTimeSeriesRowsReq, options: CallOptions = {}) {
  return callStorage<QueryTimeSeriesRowsReq, QueryTimeSeriesRowsRsp>("QueryTimeSeriesRows", req, options);
}

export function searchRecordRows(req: SearchRecordRowsReq, options: CallOptions = {}) {
  return callStorage<SearchRecordRowsReq, RowsRsp>("SearchRecordRows", req, options);
}

export interface GetViewStateReq {
  space_id: string;
  dataset_id: string;
}

/** View 跟随数据集变更日志已扫描到的位置。 */
export interface DatasetChangeCursor {
  store_id?: string;
  /** uint64 的数字字符串 */
  sequence?: string;
}

/** View 当前的索引状态（DataView.GetViewState）。 */
export interface GetViewStateRsp {
  ret_info: RetInfo;
  /** 可读的活动索引；为空表示还没建好或正在重建，View 暂不可读。 */
  index_id?: string;
  /** 索引代次、视图修订号：uint64 的数字字符串 */
  generation?: string;
  view_revision?: string;
  view_schema_hash?: string;
  /** 已建进活动索引的列。 */
  columns?: ResultColumn[];
  /** 活动索引覆盖的最早、最晚业务时间（两端都含，可能为空）。 */
  indexed_from?: string;
  indexed_to?: string;
  applied_cursor?: DatasetChangeCursor;
}

export function getViewState(req: GetViewStateReq, options: CallOptions = {}) {
  return callStorage<GetViewStateReq, GetViewStateRsp>("GetViewState", req, options);
}

/** storage-view 还没有这个数据集的查询索引（ret_info.code 为 VIEW_NOT_FOUND）。 */
export function isViewNotFoundError(error: unknown): boolean {
  return error instanceof RequestError && error.hasCode(ErrorCode.VIEW_NOT_FOUND);
}

/** 查询视图暂时读不了：索引还没建好（VIEW_NOT_READY），或读取时正有写入、换了索引（CONFLICT）。 */
export function isViewNotReadyError(error: unknown): boolean {
  return error instanceof RequestError && (error.hasCode(ErrorCode.VIEW_NOT_READY) || error.hasCode(ErrorCode.CONFLICT));
}

/** 查询投影中存在 View 未建索引的列（ret_info.code 为 VIEW_COLUMN_NOT_FOUND）。 */
export function isViewColumnNotFoundError(error: unknown): boolean {
  return error instanceof RequestError && error.hasCode(ErrorCode.VIEW_COLUMN_NOT_FOUND);
}
