import { call } from "@/api/http";
import type { ArrivalHistory, HealthOverview, NotificationChannel, NotificationPurpose } from "./types";

const SERVICE = "monitor";

export const monitorApi = {
  getOverview(req: { space_id?: string } = {}) {
    return call<typeof req, { overview?: HealthOverview }>(SERVICE, "GetHealthOverview", req);
  },
  /** 列出全部推送渠道（含完整 Webhook URL）。 */
  listNotificationChannels() {
    return call<Record<string, never>, { channels?: NotificationChannel[] }>(SERVICE, "ListNotificationChannels", {});
  },
  addNotificationChannel(req: { channel_type: string; webhook_url: string; secret?: string; purpose?: NotificationPurpose }) {
    return call<typeof req, { channel?: NotificationChannel }>(SERVICE, "AddNotificationChannel", req);
  },
  updateNotificationChannel(req: { channel_id: string; purpose: NotificationPurpose }) {
    return call<typeof req, { channel?: NotificationChannel }>(SERVICE, "UpdateNotificationChannel", req);
  },
  /** 向一个渠道发测试消息；没送达时抛出带原因的错误。 */
  testNotificationChannel(req: { channel_id: string }) {
    return call<typeof req, Record<string, never>>(SERVICE, "TestNotificationChannel", req);
  },
  deleteNotificationChannel(req: { channel_id: string }) {
    return call<typeof req, Record<string, never>>(SERVICE, "DeleteNotificationChannel", req);
  },
  /** 一条数据链路（源数据集 + 周期）某一天各环节逐根 K 线的到达延迟；day 按市场时区，空为今天。 */
  queryArrivalHistory(req: { space_id: string; dataset_id: string; frequency: string; day?: string; task_id?: string }) {
    return call<typeof req, ArrivalHistory>(SERVICE, "QueryPipelineArrivalHistory", req);
  }
};

export type * from "./types";
