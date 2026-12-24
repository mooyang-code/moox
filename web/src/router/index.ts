import NProgress from "@/config/nprogress";
import { loginLocation } from "@/utils/safe-redirect";
import pinia from "@/store/index";
import { createRouter, createWebHashHistory } from "vue-router";
import { staticRoutes, notFoundRoutes } from "@/router/route.ts";
import { currentlyRoute } from "@/router/route-output";
import { storeToRefs } from "pinia";
import { useUserInfoStore } from "@/store/modules/user-info";
import { isEmptyObject } from "@/utils/index";
import { Modal } from "@arco-design/web-vue";
import { AuthSessionExpiredError } from "@/api/admin/auth-errors";
import { errorMessage } from "@/api/http";

// 路由全部来自 route.ts 的路由表：登录页、layout 下的全部页面、404 兜底。
const router = createRouter({
  history: createWebHashHistory(),
  routes: [...staticRoutes, ...notFoundRoutes]
});

/**
 * 路由加载前判断用户是否登录。会话在 HttpOnly Cookie 里，页面读不到，是否登录以 GetUserInfo 的结果为准：
 * 1、去登录页：已有账号信息就去首页，否则放行
 * 2、去别的页面且还没有账号信息（刚打开或刷新）：请求一次 GetUserInfo；没登录（401）就带着原地址去登录页，
 *    别的失败（限流、网络抖动、服务重启）说明原因、让用户重试，不能当成没登录
 * 3、已有账号信息：照常放行（会话过期时接口返回 401，请求层会清掉账号并回登录页）
 */
router.beforeEach(async (to: any, _from: any, next: any) => {
  NProgress.start(); // 开启进度条
  const store = useUserInfoStore(pinia);
  const { account } = storeToRefs(store);

  // next()内部加了path等于跳转指定路由会再次触发router.beforeEach，内部无参数等于放行，不会触发router.beforeEach
  if (to.path === "/login") {
    if (isEmptyObject(account.value.user)) {
      next();
      return;
    }
    next("/home");
    return;
  }

  // 刚打开或刷新：先取账号信息
  if (isEmptyObject(account.value.user)) {
    if (!(await loadAccount(() => store.setAccount()))) {
      store.clearAccount();
      // 跳转到登录页，带着原地址，登录后回来
      next(loginLocation(to.fullPath));
      return;
    }
  }

  next();
});

/** 读账号信息：读到返回 true，没登录或用户选择去登录页返回 false；其他失败弹框说明，点“重试”再读。 */
async function loadAccount(read: () => Promise<void>): Promise<boolean> {
  for (;;) {
    try {
      await read();
      return true;
    } catch (error) {
      if (error instanceof AuthSessionExpiredError) return false;
      const retry = await new Promise<boolean>(resolve => {
        Modal.error({
          title: "读取登录信息失败",
          content: errorMessage(error, "请稍后重试"),
          okText: "重试",
          cancelText: "去登录页",
          hideCancel: false,
          maskClosable: false,
          escToClose: false,
          onOk: () => resolve(true),
          onCancel: () => resolve(false)
        });
      });
      if (!retry) return false;
    }
  }
}

// 路由跳转错误
router.onError((error: any) => {
  NProgress.done();
  console.warn("路由错误", error.message);
});

// 路由加载后：仅在导航未取消且未重定向失败时更新标签栏与高亮
router.afterEach((to, _from, failure) => {
  NProgress.done();
  if (!failure) currentlyRoute(to);
});

export default router;
