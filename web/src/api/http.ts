import axios from "axios";
import type { AxiosRequestConfig } from "axios";
import { h } from "vue";
import { Message } from "@arco-design/web-vue";
import { gatewayOrigin } from "@/api/gateway";
import { hashHref, opsLogTracePath } from "@/router/links";
import { isRetInfoSuccess, type RetInfo } from "./ret-info";
import { expireBrowserSession } from "./admin/session-expiry";
import { runWithSpaceContext } from "./admin/space-client";
import { AuthSessionExpiredError } from "./admin/auth-errors";
import { StaleSpaceRequestError } from "./admin/stale-space";
import { explainTimeout, explainTransportError } from "./network-error";

export type { RetInfo };

/*
 * 请求体、响应体的 JSON 约定（零值约定），全仓只写这一份，各 api 文件不再重复。
 * 控制台转发走 trpc-go 的 JSON 编解码（protojson：EmitUnpopulated、UseProtoNames、UseEnumNumbers），
 * src/api 下手写的请求、响应类型按下面的规则写：
 * - 字段名就是 proto 字段名（下划线形式），不做驼峰转换。
 * - int64、uint64、sint64、fixed64、sfixed64 在响应里是数字字符串（如 "size":"0"），类型写 string，
 *   要算数时自己 Number()；请求里发数字或数字字符串都能被接受。int32、double 等仍是数字。
 *   "0" 是真值：判断“有没有值”要按数值，用 utils/int64 的 hasInt64，不要写 !x、x && …、v-if="x"。
 * - 枚举一律是数字。每个枚举在 src/api 里写成同名的常量对象加类型（键是去掉“枚举名_”前缀后的值名），
 *   请求、响应都引用常量对象类型，不写枚举值名字符串，也不手写 1 | 2 这样的字面量联合。
 * - 未设置的标量照样输出零值（0、""、false、"0"），repeated 输出 []，map 输出 {}：运行时一定有值，
 *   手写类型写成必填或可选都可以（现有代码两种都有）。
 * - 未设置的单个消息字段输出 null。手写类型多写成可选（?:），对照测试不强制；读取一律用 ?. 或 ??，
 *   不要用解构默认值（默认值只替换 undefined，接不住 null），也不要用 === undefined 判断。
 * - oneof 成员和 proto3 optional 字段未设置时不输出，响应里必须写成可选；请求里同一组 oneof 的成员也都写成可选。
 * - 服务端不忽略未知字段：请求里多带一个 proto 里没有的字段，整个请求会被拒绝。
 * - google.protobuf.Struct 写成对象类型（如 Record<string, unknown>），ListValue 写成数组。
 * - ret_info.code 是 ErrorCode 里的数字，0 表示成功；转发层出错时 code 可能缺省。
 * - 只有 src/api 能调用 call 和它的包装函数（callFactor 等），页面经 src/api 里的接口函数发请求。
 * 这些规则由 web/tests/api-proto-contract.test.ts 逐个调用点对照 proto 检查（字段增删、int64 类型、枚举值改名、
 * 请求实参多带字段、src/api 以外的直接调用都会报错）；改了 proto 后跑 pnpm --dir web test，按报错改手写类型。
 */

/**
 * 管理台唯一的请求入口：call(服务, 方法, 请求体) 发到 /api/admin/<服务>/<方法>。
 * 规则：请求层不弹提示，只把失败抛成 RequestError（会话失效抛 AuthSessionExpiredError，切换空间造成的取消抛
 * StaleSpaceRequestError）；要不要提示、在哪提示由页面决定，页面要提示时用 reportError。
 * 切换空间造成的取消不算失败，统一在这一层静默：reportError 不提示它，Message.error 里带它文字的提示被过滤
 * （installStaleSpaceToastFilter），一路抛到 main.ts 的也不提示。页面不用单独判断这个类型：取消落到页面时，
 * 空间内页面已整页重建，全局页面的空间监听已作废旧请求（先于取消执行），按“是否最新请求”判断即可。
 */

/**
 * 失败的请求：业务失败带着完整的响应体（ret_info 与同时返回的其他字段），网络与 HTTP 失败只有提示文字。
 * 收到了响应时带上响应头里的链路号（X-Trace-Id），断网、超时这类没有响应的失败没有。
 */
export class RequestError extends Error {
  constructor(
    message: string,
    // 响应体：调用方按需读取 ret_info 之外随错误返回的字段（例如删除标签时阻止删除的数据集）
    readonly response?: { ret_info?: RetInfo } & Record<string, any>,
    // 这次请求的链路号：在程序日志里按它能查到经过的各组件的日志
    readonly traceId?: string
  ) {
    super(message);
    this.name = "RequestError";
  }

  /** 错误码（ErrorCode 的数字）；网络与 HTTP 失败没有错误码。 */
  get code(): number | undefined {
    return this.response?.ret_info?.code;
  }

  /** 错误码是否是给定的几种之一。 */
  hasCode(...codes: readonly number[]): boolean {
    const code = this.code;
    return code !== undefined && codes.includes(code);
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

/** 带链路号的提示多停留一会儿，留出点开的时间。 */
const TRACE_MESSAGE_DURATION_MS = 8000;

/**
 * 页面用来提示一次失败：同一个错误对象只提示一次，切换空间造成的取消不提示。
 * 错误带链路号时，提示里显示它，点一下打开程序日志按号查（这一刻前后各 1 小时）。
 */
export function reportError(error: unknown, fallback = "请求失败") {
  if (error instanceof StaleSpaceRequestError) return;
  if (typeof error === "object" && error !== null && reportedErrors.has(error)) return;
  const text = error instanceof Error && error.message ? error.message : String(error || fallback);
  const traceId = error instanceof RequestError ? error.traceId : undefined;
  if (traceId) {
    // 用服务端的现在：日志时间是服务端时钟，浏览器时钟偏了会让前后 1 小时的窗口错开。
    const href = hashHref(opsLogTracePath(traceId, serverNow() ?? Date.now()));
    // 内容是渲染函数，全局去重认不出文案：按文字给同一个 id，同一批失败只留一条（链路号取最后一条的）。
    Message.error({
      id: `dedupe:${text}`,
      content: () => h("span", [text, "（链路号 ", h("a", { href, title: "在程序日志里按链路号查" }, traceId), "）"]),
      duration: TRACE_MESSAGE_DURATION_MS,
      closable: true
    });
  } else {
    Message.error(text);
  }
  if (typeof error === "object" && error !== null) reportedErrors.add(error);
}

/** 响应头里的链路号（axios 的头名是小写）；没有或为空时为 undefined。 */
function traceIdOf(headers: unknown): string | undefined {
  const value = (headers as Record<string, unknown> | undefined)?.["x-trace-id"];
  const text = typeof value === "string" ? value.trim() : "";
  return text || undefined;
}

/** 失败的提示文字：错误对象的 message，没有时用 fallback。 */
export function errorMessage(error: unknown, fallback: string): string {
  return error instanceof Error && error.message ? error.message : fallback;
}

const serviceLabels: Record<string, string> = { storage: "Storage", trade: "Trade" };

/** 调用 /api/admin/<service>/<method>，返回整个响应体（含 ret_info）。失败时抛错、不提示，见文件开头的规则。 */
export async function call<TReq extends object, TRsp>(
  service: string,
  method: string,
  req: TReq,
  options: CallOptions = {}
): Promise<TRsp> {
  const url = `/api/admin/${service}/${method}`;
  let rsp;
  try {
    rsp = await runWithSpaceContext({ url, explicitSpaceId: options.spaceId }, ({ spaceId, signal }) => {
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
  const body = rsp.data;
  const retInfo = body?.ret_info;
  if (!retInfo) throw new RequestError(`${service}/${method} 的响应缺少 ret_info`, undefined, traceId);
  if (!isRetInfoSuccess(retInfo.code)) {
    const message = explainTimeout(retInfo.msg || `${service}/${method} 请求失败（错误码 ${retInfo.code}）`);
    throw new RequestError(message, body, traceId);
  }
  return body;
}
