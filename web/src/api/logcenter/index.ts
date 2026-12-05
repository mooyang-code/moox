import { call } from "@/api/http";
import type { LogHitsReq, LogHitsRsp, LogQueryReq, LogQueryRsp } from "./types";

const SERVICE = "logcenter";

// 日志中心单个查询限时 30 秒（含排队），超时返回“请缩小时间范围或加条件”；浏览器多等一会儿，免得先于服务端超时、看不到这句提示。
const TIMEOUT_MS = 40_000;

export const logCenterApi = {
  /** 按条件取一页日志，按（时间、流、启动号、序号）排序。 */
  query(req: LogQueryReq) {
    return call<LogQueryReq, LogQueryRsp>(SERVICE, "Query", req, { timeout: TIMEOUT_MS });
  },
  /** 同一组条件按时间自动分桶（约 60 个），每桶按级别计数。 */
  hits(req: LogHitsReq) {
    return call<LogHitsReq, LogHitsRsp>(SERVICE, "Hits", req, { timeout: TIMEOUT_MS });
  }
};

export type * from "./types";
