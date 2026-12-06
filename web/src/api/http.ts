import axios from "axios";
import type { AxiosRequestConfig } from "axios";
import { h } from "vue";
import { Message } from "@arco-design/web-vue";
import { gatewayOrigin } from "@/api/gateway";
import { hashHref, opsLogTracePath } from "@/router/links";
import pinia from "@/store/index";
import { useUserInfoStore } from "@/store/modules/user-info";
import { isRetInfoSuccess, type RetInfo } from "./ret-info";
import { expireBrowserSession } from "./admin/session-expiry";
import { runWithSpaceContext } from "./admin/space-client";
import { onSpaceGenerationChange, readSelectedSpaceId, selectedSpaceGeneration } from "./admin/space-header";
import { AuthSessionExpiredError } from "./admin/auth-errors";
import { StaleSpaceRequestError } from "./admin/stale-space";
import { explainTimeout, explainTransportError } from "./network-error";

export type { RetInfo };

/**
 * 管理台唯一的请求入口：call(服务, 方法, 请求体) 发到 /api/admin/<服务>/<方法>。
 * 规则：请求层不弹提示，只把失败抛成 RequestError（会话失效抛 AuthSessionExpiredError，切换空间造成的取消抛
 * StaleSpaceRequestError）；要不要提示、在哪提示由页面决定，页面要提示时用 reportError。
 */

/**
 * 失败的请求：业务失败带着完整的响应体（ret_info 与同时返回的其他字段），网络与 HTTP 失败只有提示文字。
 * 收到了响应时带上响应头里的追踪号（X-Trace-Id），断网、超时这类没有响应的失败没有。
 */
export class RequestError extends Error {
  constructor(
    message: string,
    // 响应体：调用方按需读取 ret_info 之外随错误返回的字段（例如删除标签时阻止删除的数据集）
    readonly response?: { ret_info?: RetInfo } & Record<string, any>,
    // 这次请求的追踪号：在程序日志里按它能查到经过的各组件的日志
    readonly traceId?: string
  ) {
    super(message);
    this.name = "RequestError";
  }

  /** 错误码；网络与 HTTP 失败没有错误码。 */
  get code(): number | string | undefined {
    return this.response?.ret_info?.code;
  }

  /** 错误码是否是给定的几种之一；后端返回的错误码可能是数字，也可能是枚举名。 */
  hasCode(...codes: readonly (number | string)[]): boolean {
    const code = this.code;
    return code !== undefined && codes.some(item => String(item) === String(code));
  }
}

export interface CallOptions {
  /** 显式指定请求所属空间（X-Space-Id），用于读取当前所选空间以外的数据。 */
  spaceId?: string;
  /** 超时（毫秒），默认 30 秒。 */
  timeout?: number;
  /** 登录探测（登录、取用户信息、退出）：401 只说明没有登录，不跳登录页。 */
  authProbe?: boolean;
}

const client = axios.create({
  baseURL: gatewayOrigin(),
  timeout: 30000,
  headers: { "Content-Type": "application/json" }
});

// serverClockOffset 是服务端时钟减浏览器时钟（毫秒），取自最近一次响应的 Date 头；还没有读到时为 null。
let serverClockOffset: number | null = null;

/** 按最近一次响应的 Date 头换算的服务端当前时间（毫秒）；还没有读到 Date 头时返回 null。浏览器时钟可能与服务端不一致，
 *  比较服务端给出的时间戳时用它。 */
export function serverNow(): number | null {
  return serverClockOffset === null ? null : Date.now() + serverClockOffset;
}

/** 记录一次响应的 Date 头（服务端时钟减浏览器时钟）；读不出时间时保持原值。 */
export function recordServerDate(header: unknown) {
  const date = Date.parse(String(header ?? ""));
  if (Number.isFinite(date)) serverClockOffset = date - Date.now();
}

const reportedErrors = new WeakSet<object>();

/** 带追踪号的提示多停留一会儿，留出点开的时间。 */
const TRACE_MESSAGE_DURATION_MS = 8000;

/**
 * 页面用来提示一次失败：同一个错误对象只提示一次，切换空间造成的取消不提示。
 * 错误带追踪号时，提示里显示它，点一下打开程序日志按号查（这一刻前后各 1 小时）。
 */
export function reportError(error: unknown, fallback = "请求失败") {
  if (error instanceof StaleSpaceRequestError) return;
  if (typeof error === "object" && error !== null && reportedErrors.has(error)) return;
  const text = error instanceof Error && error.message ? error.message : String(error || fallback);
  const traceId = error instanceof RequestError ? error.traceId : undefined;
  if (traceId) {
    // 用服务端的现在：日志时间是服务端时钟，浏览器时钟偏了会让前后 1 小时的窗口错开。
    const href = hashHref(opsLogTracePath(traceId, serverNow() ?? Date.now()));
    // 内容是渲染函数，全局去重认不出文案：按文字给同一个 id，同一批失败只留一条（追踪号取最后一条的）。
    Message.error({
      id: `dedupe:${text}`,
      content: () => h("span", [text, "（追踪号 ", h("a", { href, title: "在程序日志里按追踪号查" }, traceId), "）"]),
      duration: TRACE_MESSAGE_DURATION_MS,
      closable: true
    });
  } else {
    Message.error(text);
  }
  if (typeof error === "object" && error !== null) reportedErrors.add(error);
}

/** 响应头里的追踪号（axios 的头名是小写）；没有或为空时为 undefined。 */
function traceIdOf(headers: unknown): string | undefined {
  const value = (headers as Record<string, unknown> | undefined)?.["x-trace-id"];
  const text = typeof value === "string" ? value.trim() : "";
  return text || undefined;
}

/** 失败的提示文字：错误对象的 message，没有时用 fallback。 */
export function errorMessage(error: unknown, fallback: string): string {
  return error instanceof Error && error.message ? error.message : fallback;
}

// ---- Storage 的短时读缓存与在途合并：只缓存幂等的元数据与数据读取，任何 Storage 写入都会清掉缓存。 ----

const STORAGE_READ_CACHE_TTL_MS = 3000;
const storageReadCache = new Map<string, { expiresAt: number; data: unknown }>();
const storageReadInflight = new Map<string, Promise<unknown>>();
let storageReadGeneration = 0;

const storageReadMethods = new Set([
  "ListSpaces",
  "ListDataSources",
  "ListSubjects",
  "ListTags",
  "ListTagMembers",
  "GetDataset",
  "ListDatasets",
  "ListDatasetColumns",
  "QueryTimeSeriesRows",
  "SearchRecordRows",
  "GetViewState"
]);

function storageCacheKey(method: string, req: object, spaceId: string): string {
  return JSON.stringify({
    method,
    req,
    // 会话在 HttpOnly Cookie 里读不到，按当前登录的用户名区分缓存
    user: useUserInfoStore(pinia).account.user.userName || "",
    spaceId: spaceId || readSelectedSpaceId() || "",
    explicit: Boolean(spaceId),
    // 切走又切回同一空间后，旧代次被丢弃的在途请求不能再被复用
    spaceGeneration: selectedSpaceGeneration()
  });
}

function invalidateStorageReadCache(): void {
  storageReadCache.clear();
  storageReadInflight.clear();
  storageReadGeneration += 1;
}

// 切换空间后旧代次的缓存与在途条目不会再被命中，立即回收，避免随浏览累计。
onSpaceGenerationChange(invalidateStorageReadCache);

// ---- 发送 ----

const serviceLabels: Record<string, string> = { storage: "Storage", trade: "Trade" };

async function send<TRsp>(service: string, method: string, req: object, options: CallOptions): Promise<TRsp> {
  const url = `/api/admin/${service}/${method}`;
  let rsp;
  try {
    rsp = await runWithSpaceContext({ url, data: req, explicitSpaceId: options.spaceId }, ({ spaceId, signal }) => {
      const config: AxiosRequestConfig = {};
      // 显式空间或当前选中空间写入 X-Space-Id；全局接口由 runWithSpaceContext 置空。
      if (spaceId) config.headers = { "X-Space-Id": spaceId };
      if (options.timeout) config.timeout = options.timeout;
      if (signal) config.signal = signal;
      return client.post<TRsp & { ret_info?: RetInfo }>(url, req, config);
    });
  } catch (error) {
    // 切换空间造成的取消与会话失效保持原类型，调用方按类型处理
    if (error instanceof StaleSpaceRequestError) throw error;
    const status = (error as { response?: { status?: number } })?.response?.status;
    const traceId = traceIdOf((error as { response?: { headers?: unknown } })?.response?.headers);
    const data = (error as { response?: { data?: unknown } })?.response?.data as
      | ({ ret_info?: RetInfo } & Record<string, unknown>)
      | undefined;
    const message = explainTimeout(
      data?.ret_info?.msg || explainTransportError(error, `${serviceLabels[service] || "Control"} 请求失败`)
    );
    if (status === 401) {
      if (!options.authProbe) throw expireBrowserSession(message);
      throw new AuthSessionExpiredError(message);
    }
    throw new RequestError(message, data?.ret_info ? data : undefined, traceId);
  }
  recordServerDate(rsp.headers?.date);
  const traceId = traceIdOf(rsp.headers);
  // 框架错误：HTTP 200 但 trpc-ret != 0，body 为空，错误信息在 header。
  const trpcRet = rsp.headers?.["trpc-ret"] ?? rsp.headers?.["Trpc-Ret"];
  if (trpcRet !== undefined && trpcRet !== null && String(trpcRet) !== "0") {
    const funcRet = rsp.headers?.["trpc-func-ret"] ?? "";
    throw new RequestError(String(funcRet || `框架错误(${trpcRet})`), undefined, traceId);
  }
  const body = rsp.data;
  const retInfo = body?.ret_info;
  if (!retInfo) throw new RequestError(`${service}/${method} 的响应缺少 ret_info`, undefined, traceId);
  if (!isRetInfoSuccess(retInfo.code)) {
    const message = explainTimeout(retInfo.msg || `${service}/${method} 请求失败（错误码 ${retInfo.code}）`);
    throw new RequestError(message, body, traceId);
  }
  return body;
}

/**
 * 调用 /api/admin/<service>/<method>，返回整个响应体（含 ret_info）。失败时抛错、不提示，见文件开头的规则。
 * Storage 的读取（storageReadMethods）有 3 秒的读缓存并合并同一请求的在途调用。
 */
export async function call<TReq extends object, TRsp>(
  service: string,
  method: string,
  req: TReq,
  options: CallOptions = {}
): Promise<TRsp> {
  if (service !== "storage") return send<TRsp>(service, method, req, options);
  if (!storageReadMethods.has(method)) {
    invalidateStorageReadCache();
    const response = await send<TRsp>(service, method, req, options);
    // 与写入并发的读取可能拿到写入前的值：写入成功后再清一次，不让它跨过写入边界
    invalidateStorageReadCache();
    return response;
  }
  const key = storageCacheKey(method, req, options.spaceId || "");
  const cached = storageReadCache.get(key);
  if (cached && cached.expiresAt > Date.now()) return cached.data as TRsp;
  storageReadCache.delete(key);
  const pending = storageReadInflight.get(key);
  if (pending) return (await pending) as TRsp;
  const generation = storageReadGeneration;
  const request = send<TRsp>(service, method, req, options).then(data => {
    if (generation === storageReadGeneration) {
      storageReadCache.set(key, { expiresAt: Date.now() + STORAGE_READ_CACHE_TTL_MS, data });
    }
    return data;
  });
  storageReadInflight.set(key, request);
  try {
    return await request;
  } finally {
    if (storageReadInflight.get(key) === request) storageReadInflight.delete(key);
  }
}
