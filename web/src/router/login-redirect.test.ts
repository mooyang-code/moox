import { beforeEach, describe, expect, it, vi } from "vitest";

// 守卫依赖的 store 换成可控的假实现：GetUserInfo 成功与否由测试决定
const session = vi.hoisted(() => ({ accountFails: false, outages: 0, calls: 0, logouts: 0 }));
vi.mock("@/config/nprogress", () => ({ default: { start: vi.fn(), done: vi.fn() } }));
vi.mock("@/router/route-output", () => ({ currentlyRoute: vi.fn() }));
vi.mock("@/store/modules/user-info", async () => {
  const { defineStore } = await import("pinia");
  const { ref } = await import("vue");
  const { AuthSessionExpiredError } = await import("@/api/admin/auth-errors");
  const { RequestError } = await import("@/api/http");
  return {
    useUserInfoStore: defineStore("user-info-test", () => {
      const account = ref<{ user: Record<string, unknown> }>({ user: {} });
      return {
        account,
        clearAccount: () => {
          account.value = { user: {} };
        },
        logOut: async () => {
          session.logouts += 1;
        },
        setAccount: async () => {
          session.calls += 1;
          if (session.outages > 0) {
            session.outages -= 1;
            throw new RequestError("服务暂时不可用（HTTP 502），请稍后重试");
          }
          if (session.accountFails) throw new AuthSessionExpiredError("会话已失效");
          account.value = { user: { name: "admin" } };
        }
      };
    })
  };
});
import pinia from "@/store/index";
import { currentlyRoute } from "@/router/route-output";
import { useUserInfoStore } from "@/store/modules/user-info";
import { Modal } from "@arco-design/web-vue";
import router from "./index";

vi.spyOn(console, "error").mockImplementation(() => undefined);

beforeEach(async () => {
  session.accountFails = false;
  session.outages = 0;
  session.calls = 0;
  session.logouts = 0;
  const store = useUserInfoStore(pinia);
  store.account = { user: {} };
  await router.push("/login");
  vi.mocked(currentlyRoute).mockClear();
});

describe("路由守卫按 GetUserInfo 判断登录", () => {
  it("没有会话时去别的页面：请求一次 GetUserInfo，失败后跳登录页并带上原地址（含查询参数）", async () => {
    session.accountFails = true;
    await router.push("/strategy/tasks?instance=a");
    expect(router.currentRoute.value.path).toBe("/login");
    expect(router.currentRoute.value.query.redirect).toBe("/strategy/tasks?instance=a");
    expect(session.calls).toBe(1);
    expect(session.logouts).toBe(0);
  });

  it("不是没登录（限流、服务重启）时说明原因让用户重试，不去登录页、也不调退出", async () => {
    const modal = vi.spyOn(Modal, "error").mockImplementation((options: any) => {
      options.onOk();
      return {} as never;
    });
    session.outages = 2;
    await router.push("/strategy/tasks");
    expect(modal).toHaveBeenCalledTimes(2);
    expect(modal.mock.calls[0][0]).toMatchObject({ okText: "重试", content: "服务暂时不可用（HTTP 502），请稍后重试" });
    expect(router.currentRoute.value.path).toBe("/strategy/tasks");
    expect(session.logouts).toBe(0);
    modal.mockRestore();
  });

  it("去首页且没有会话时不带 redirect", async () => {
    session.accountFails = true;
    await router.push("/home");
    expect(router.currentRoute.value.path).toBe("/login");
    expect(router.currentRoute.value.query.redirect).toBeUndefined();
  });

  it("Cookie 有效时 GetUserInfo 成功就放行，之后不再重复请求", async () => {
    await router.push("/home");
    expect(router.currentRoute.value.path).not.toBe("/login");
    expect(session.calls).toBe(1);
    await router.push("/login");
    // 已登录时去登录页回首页
    expect(router.currentRoute.value.path).toBe("/home");
    expect(session.calls).toBe(1);
  });

  it("导航被后续守卫取消时不触发 currentlyRoute，标签高亮不跳到目标页", async () => {
    await router.push("/home");
    vi.mocked(currentlyRoute).mockClear();

    const removeGuard = router.beforeEach(to => {
      if (to.path === "/trading/accounts") return false;
      return true;
    });
    try {
      await router.push("/trading/accounts");
      expect(router.currentRoute.value.path).toBe("/home");
      expect(currentlyRoute).not.toHaveBeenCalled();

      // 放行后的正常跳转在 afterEach 里更新高亮
      await router.push("/strategy/tasks");
      expect(router.currentRoute.value.path).toBe("/strategy/tasks");
      expect(currentlyRoute).toHaveBeenCalledTimes(1);
      expect(vi.mocked(currentlyRoute).mock.calls[0][0]).toMatchObject({ path: "/strategy/tasks" });
    } finally {
      removeGuard();
    }
  });
});
