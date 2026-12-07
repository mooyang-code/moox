import { enableAutoUnmount } from "@vue/test-utils";
import { afterAll, afterEach } from "vitest";

// 每个用例结束后自动卸载通过 mount / shallowMount 挂载的 Vue 组件，清掉 ArcoVue 等组件挂出的定时器；
// 防止 jsdom 销毁 window 后残留回调触发 TypeError: Cannot read properties of null (reading '_location')。
enableAutoUnmount(afterEach);

// 跟踪所有未执行的 requestAnimationFrame 回调，在用例与文件收尾时统一取消，
// 避免 jsdom 的 runAnimationFrameCallbacks 在环境销毁后仍触发并导致整场测试报 Uncaught Exception。
if (typeof window !== "undefined" && typeof window.requestAnimationFrame === "function") {
  const pendingFrames = new Set<number>();
  const nativeRAF = window.requestAnimationFrame.bind(window);
  const nativeCancelRAF = window.cancelAnimationFrame.bind(window);

  window.requestAnimationFrame = (callback: FrameRequestCallback): number => {
    const id = nativeRAF((timestamp: number) => {
      pendingFrames.delete(id);
      callback(timestamp);
    });
    pendingFrames.add(id);
    return id;
  };

  window.cancelAnimationFrame = (id: number): void => {
    pendingFrames.delete(id);
    nativeCancelRAF(id);
  };

  const cancelPendingFrames = () => {
    for (const id of pendingFrames) {
      nativeCancelRAF(id);
    }
    pendingFrames.clear();
  };

  afterEach(cancelPendingFrames);
  afterAll(cancelPendingFrames);
}
