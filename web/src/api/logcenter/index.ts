import { call } from "@/api/http";
import type { LogFacetsReq, LogFacetsRsp, LogHitsReq, LogHitsRsp, LogQueryReq, LogQueryRsp } from "./types";

const SERVICE = "logcenter";

// 日志中心单个查询限时 30 秒（含排队），超时返回“请缩小时间范围或加条件”；浏览器多等一会儿，免得先于服务端超时、看不到这句提示。
const TIMEOUT_MS = 40_000;

export const logCenterApi = {
  /** 按条件取日志：纯过滤的查询按（时间、流、启动号、序号）排序、按游标翻页；带管道的 LogsQL 一次返回行结果或统计结果表。 */
  query(req: LogQueryReq) {
    return call<LogQueryReq, LogQueryRsp>(SERVICE, "Query", req, { timeout: TIMEOUT_MS });
  },
  /** 同一组条件按时间自动分桶（约 60 个），每桶按级别计数；LogsQL 只用过滤部分。 */
  hits(req: LogHitsReq) {
    return call<LogHitsReq, LogHitsRsp>(SERVICE, "Hits", req, { timeout: TIMEOUT_MS });
  },
  /** 同一组条件下组件、主机、级别、调用位置、事件名各自最常见的 10 个取值与条数；LogsQL 只用过滤部分。 */
  facets(req: LogFacetsReq) {
    return call<LogFacetsReq, LogFacetsRsp>(SERVICE, "Facets", req, { timeout: TIMEOUT_MS });
  }
};

export type * from "./types";
