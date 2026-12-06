import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { VNode } from "vue";
import { AuthSessionExpiredError } from "./admin/auth-errors";
import { setSessionExpiredListener } from "./admin/session-expiry";
import { setSelectedSpaceIdCache } from "./admin/space-header";
import { StaleSpaceRequestError } from "./admin/stale-space";
import { NETWORK_ERROR_MESSAGE } from "./network-error";

const transport = vi.hoisted(() => ({ post: vi.fn() }));
vi.mock("axios", () => ({
  default: { create: () => ({ post: transport.post }) }
}));
const { messageError } = vi.hoisted(() => ({ messageError: vi.fn() }));
vi.mock("@arco-design/web-vue", () => ({ Message: { error: messageError } }));

import { call, recordServerDate, reportError, RequestError, serverNow } from "./http";

beforeEach(() => {
  transport.post.mockReset().mockResolvedValue({ data: { ret_info: { code: 0 } } });
  messageError.mockReset();
  setSessionExpiredListener(null);
  setSelectedSpaceIdCache("");
  window.location.hash = "#/collector/tasks";
});

afterEach(() => {
  setSessionExpiredListener(null);
  setSelectedSpaceIdCache("");
  window.location.hash = "#/";
});

describe("call：请求层不弹提示，失败抛给页面", () => {
  it("发到 /api/admin/<服务>/<方法>，成功时返回整个响应体", async () => {
    await expect(call("collector", "GetTaskDetail", {})).resolves.toEqual({ ret_info: { code: 0 } });
    expect(transport.post).toHaveBeenCalledWith("/api/admin/collector/GetTaskDetail", {}, {});
  });

  it("业务失败抛 RequestError，带着完整的响应体和错误码，不弹提示", async () => {
    const response = { ret_info: { code: 1, msg: "state unavailable" }, instance: { instance_id: "instance-1" } };
    transport.post.mockResolvedValue({ data: response });
    const error = await call("strategy", "CreateStrategyInstance", {}).catch(cause => cause);
    expect(error).toBeInstanceOf(RequestError);
    expect(error.message).toBe("state unavailable");
    expect(error.response).toEqual(response);
    expect(error.code).toBe(1);
    expect(error.hasCode("1")).toBe(true);
    expect(messageError).not.toHaveBeenCalled();
  });

  it("HTTP 失败时保留随错误返回的响应体；401 清登录态并跳登录页（authProbe 不跳），403 是普通失败", async () => {
    const cleared = vi.fn();
    setSessionExpiredListener(cleared);

    const response = { ret_info: { code: 1, msg: "enable failed" }, instance: { instance_id: "instance-1" } };
    transport.post.mockRejectedValueOnce({ response: { status: 500, data: response } });
    await expect(call("strategy", "EnableStrategyInstance", {})).rejects.toMatchObject({ message: "enable failed", response });

    transport.post.mockRejectedValueOnce({ response: { status: 401, data: { ret_info: { code: 4, msg: "未登录" } } } });
    await expect(call("auth", "GetUserInfo", {}, { authProbe: true })).rejects.toBeInstanceOf(AuthSessionExpiredError);
    expect(cleared).not.toHaveBeenCalled();
    expect(window.location.hash).toBe("#/collector/tasks");

    transport.post.mockRejectedValueOnce({ response: { status: 403, data: { ret_info: { code: 4, msg: "来源不对" } } } });
    const forbidden = await call("strategy", "ListStrategies", {}).catch(cause => cause);
    expect(forbidden).toBeInstanceOf(RequestError);
    expect(forbidden.message).toBe("来源不对");
    expect(cleared).not.toHaveBeenCalled();

    transport.post.mockRejectedValueOnce({ response: { status: 401, data: { ret_info: { code: 4, msg: "登录已失效" } } } });
    await expect(call("strategy", "ListStrategies", {})).rejects.toBeInstanceOf(AuthSessionExpiredError);
    expect(cleared).toHaveBeenCalledTimes(1);
    expect(window.location.hash).toBe(`#/login?redirect=${encodeURIComponent("/collector/tasks")}`);
    expect(messageError).not.toHaveBeenCalled();
  });

  it("网络错误换成中文提示；切换空间造成的取消保持原类型", async () => {
    transport.post.mockRejectedValueOnce({ code: "ERR_NETWORK", message: "Network Error" });
    const network = await call("trade", "SubmitOrder", {}).catch(cause => cause);
    expect(network).toBeInstanceOf(RequestError);
    expect(network.message).toBe(NETWORK_ERROR_MESSAGE);
    expect(network.response).toBeUndefined();
    transport.post.mockRejectedValueOnce(new StaleSpaceRequestError());
    await expect(call("trade", "ListOrders", {})).rejects.toBeInstanceOf(StaleSpaceRequestError);
  });

  it("业务失败的提示就是 ret_info.msg，没有消息时写错误码；缺 ret_info 时报错", async () => {
    transport.post.mockResolvedValue({ data: { ret_info: { code: 13, msg: "" } } });
    await expect(call("trade", "ListOrders", {})).rejects.toThrow("trade/ListOrders 请求失败（错误码 13）");
    transport.post.mockResolvedValue({ data: {} });
    await expect(call("trade", "SubmitOrder", {})).rejects.toThrow("缺少 ret_info");
  });

  it("显式空间与超时写进请求配置，未指定时按选中空间自动注入 X-Space-Id", async () => {
    await call("storage", "ListDatasets", { space_id: "other" }, { spaceId: "other", timeout: 5000 });
    expect(transport.post).toHaveBeenLastCalledWith(
      "/api/admin/storage/ListDatasets",
      { space_id: "other" },
      { headers: { "X-Space-Id": "other" }, timeout: 5000 }
    );
    setSelectedSpaceIdCache("crypto");
    await call("trade", "SubmitOrder", {});
    expect(transport.post).toHaveBeenLastCalledWith("/api/admin/trade/SubmitOrder", {}, { headers: { "X-Space-Id": "crypto" } });
    await call("auth", "GetUserInfo", {}, { authProbe: true });
    expect(transport.post).toHaveBeenLastCalledWith("/api/admin/auth/GetUserInfo", {}, {});
  });
});

describe("Storage 读缓存", () => {
  it("短时读取合并，写入后作废", async () => {
    const req = { space_id: "cache-space" };
    await call("storage", "ListDataSources", req);
    await call("storage", "ListDataSources", req);
    expect(transport.post).toHaveBeenCalledTimes(1);
    await call("storage", "UpsertDataSource", { space_id: "cache-space" });
    await call("storage", "ListDataSources", req);
    expect(transport.post).toHaveBeenCalledTimes(3);
  });

  it("别的服务不缓存", async () => {
    await call("collector", "ListDataSources", {});
    await call("collector", "ListDataSources", {});
    expect(transport.post).toHaveBeenCalledTimes(2);
  });
});

describe("reportError", () => {
  it("同一个错误只提示一次；切换空间的取消不提示", () => {
    const error = new Error("节点下仍有服务实例");
    reportError(error);
    reportError(error);
    reportError(new StaleSpaceRequestError());
    expect(messageError).toHaveBeenCalledOnce();
    expect(messageError).toHaveBeenCalledWith("节点下仍有服务实例");
  });
});

describe("追踪号", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-04T08:00:00Z"));
  });
  afterEach(() => vi.useRealTimers());

  /** 提示里的文字与链接：渲染函数返回 span，子节点是 [文字, "（追踪号 ", a, "）"]。 */
  function shown(config: { content: () => VNode }) {
    const children = config.content().children as Array<string | VNode>;
    const link = children.find((child): child is VNode => typeof child === "object");
    return { text: children.filter(child => typeof child === "string").join(""), link };
  }

  it("业务失败带上响应头里的号，提示里显示它并链接到程序日志按号查", async () => {
    transport.post.mockResolvedValueOnce({
      data: { ret_info: { code: 13, msg: "下单被拒" } },
      headers: { "x-trace-id": "9f3c1a7e5b2d4c60" }
    });
    const error = await call("trade", "SubmitOrder", {}).catch(cause => cause);
    expect(error).toBeInstanceOf(RequestError);
    expect(error.traceId).toBe("9f3c1a7e5b2d4c60");
    // 浏览器时钟慢了 30 秒：链接里的时刻按服务端的现在
    recordServerDate("Fri, 04 Dec 2026 08:00:30 GMT");
    reportError(error);
    expect(messageError).toHaveBeenCalledOnce();
    const config = messageError.mock.calls[0][0];
    // 与全局去重同一个 id：同一批请求带着同样的文字失败时只显示一条
    expect(config).toMatchObject({ closable: true, id: "dedupe:下单被拒" });
    const { text, link } = shown(config);
    expect(text).toBe("下单被拒（追踪号 ）");
    expect(link?.children).toBe("9f3c1a7e5b2d4c60");
    expect(link?.props?.href).toBe(`#/ops/logs?tab=search&trace=9f3c1a7e5b2d4c60&at=${Date.parse("2026-12-04T08:00:30Z")}`);
  });

  it("HTTP 失败与框架错误也带号；没有收到响应（断网）时没有号，提示只是文字", async () => {
    transport.post.mockRejectedValueOnce({
      response: { status: 500, data: { ret_info: { code: 1, msg: "内部错误" } }, headers: { "x-trace-id": "a1" } }
    });
    expect((await call("strategy", "ListStrategies", {}).catch(cause => cause)).traceId).toBe("a1");
    transport.post.mockResolvedValueOnce({
      data: {},
      headers: { "trpc-ret": "21", "trpc-func-ret": "超时", "x-trace-id": "b2" }
    });
    expect((await call("collector", "GetTaskDetail", {}).catch(cause => cause)).traceId).toBe("b2");

    transport.post.mockRejectedValueOnce({ code: "ERR_NETWORK", message: "Network Error" });
    const network = await call("trade", "SubmitOrder", {}).catch(cause => cause);
    expect(network).toBeInstanceOf(RequestError);
    expect(network.traceId).toBeUndefined();
    reportError(network);
    expect(messageError).toHaveBeenCalledWith(NETWORK_ERROR_MESSAGE);

    // 响应头里的号为空也按没有处理
    transport.post.mockResolvedValueOnce({ data: { ret_info: { code: 13, msg: "失败" } }, headers: { "x-trace-id": " " } });
    const blank = await call("trade", "SubmitOrder", {}).catch(cause => cause);
    expect(blank.traceId).toBeUndefined();
    reportError(blank);
    expect(messageError).toHaveBeenLastCalledWith("失败");
  });
});

describe("服务端时间", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-10-09T08:00:00Z"));
  });
  afterEach(() => vi.useRealTimers());

  it("跟随响应的 Date 头，读不出时保持原值", () => {
    recordServerDate("Fri, 09 Oct 2026 08:01:00 GMT");
    vi.advanceTimersByTime(10_000);
    expect(serverNow()).toBe(Date.parse("2026-10-09T08:01:10Z"));
    recordServerDate("not a date");
    expect(serverNow()).toBe(Date.parse("2026-10-09T08:01:10Z"));
  });

  it("每个响应都记录 Date 头；trpc-ret 非 0 时按失败处理", async () => {
    transport.post.mockResolvedValueOnce({
      data: { ret_info: { code: 0 } },
      headers: { date: "Fri, 09 Oct 2026 08:20:00 GMT" }
    });
    await call("collector", "GetTaskDetail", {});
    expect(serverNow()).toBe(Date.parse("2026-10-09T08:20:00Z"));

    transport.post.mockResolvedValueOnce({
      data: {},
      headers: { "trpc-ret": "21", "trpc-func-ret": "超时" }
    });
    await expect(call("collector", "GetTaskDetail", {})).rejects.toThrow("超时");
  });
});

describe("服务超时", () => {
  it("网关或服务内部超时的英文原文统一显示中文", async () => {
    transport.post.mockResolvedValueOnce({ data: { ret_info: { code: 2, msg: "read tcp 10.1.2.3:1->4.5.6.7:2: i/o timeout" } } });
    await expect(call("trade", "SubmitOrder", {})).rejects.toThrow("服务响应超时，请稍后重试");
    transport.post.mockRejectedValueOnce({
      response: { status: 504, data: { ret_info: { code: 2, msg: "context deadline exceeded" } } }
    });
    await expect(call("strategy", "ListStrategies", {})).rejects.toThrow("服务响应超时，请稍后重试");
  });
});
