import { onActivated, onBeforeUnmount, onDeactivated, onMounted, toValue, type MaybeRefOrGetter } from "vue";

/**
 * 在 active 为真且页面可见时按间隔执行 task；上一次未结束不会叠加，组件卸载自动停止。
 * 页面隐藏时暂停，恢复可见时立即补一次。组件放在 keep-alive 里时，失活同样暂停、重新激活时立即补一次；
 * 全局没有页面缓存，离开页面就卸载。
 * 切换空间时请求层立即以 StaleSpaceRequestError 取消在途读取，task 照常结束，不会卡住后面的轮询。
 */
export function usePolling(task: () => Promise<unknown> | unknown, intervalMs: number, active: MaybeRefOrGetter<boolean> = true) {
  let timer: number | undefined;
  let running = false;
  let paused = false;

  async function tick() {
    if (running || paused || !toValue(active) || document.hidden) return;
    running = true;
    try {
      await task();
    } catch {
      // 轮询失败保留上一份快照，由下一次 tick 重试。
    } finally {
      running = false;
    }
  }

  function onVisibilityChange() {
    if (!document.hidden) void tick();
  }

  onDeactivated(() => {
    paused = true;
  });
  onActivated(() => {
    paused = false;
    void tick();
  });
  onMounted(() => {
    timer = window.setInterval(() => void tick(), intervalMs);
    document.addEventListener("visibilitychange", onVisibilityChange);
  });
  onBeforeUnmount(() => {
    if (timer !== undefined) window.clearInterval(timer);
    document.removeEventListener("visibilitychange", onVisibilityChange);
  });

  return { tick };
}
