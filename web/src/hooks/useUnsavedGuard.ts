import { onBeforeUnmount, onMounted } from "vue";
import { onBeforeRouteLeave, onBeforeRouteUpdate } from "vue-router";

interface Guard {
  dirty: () => boolean;
  message: string;
}

const guards = new Set<Guard>();

/** 不经路由就会重建页面的操作（标签栏刷新、切换空间）动手前调用：没有未保存的内容，或用户确认放弃时返回 true。 */
export function confirmDiscardUnsaved(): boolean {
  for (const guard of guards) if (guard.dirty()) return window.confirm(guard.message);
  return true;
}

/**
 * 表单的未保存提示：换页、换编辑对象、切换空间、标签栏刷新时确认；浏览器刷新、关标签页时由浏览器弹出自己的确认框。
 * 页内页签写在地址的 query 里，切换时走 onBeforeRouteUpdate，同样会问。dirty 为真时才拦，保存后（dirty 变假）自动放行。
 */
export function useUnsavedGuard(dirty: () => boolean, messages: { leave: string; update?: string }) {
  onBeforeRouteLeave(() => !dirty() || window.confirm(messages.leave));
  onBeforeRouteUpdate(() => !dirty() || window.confirm(messages.update ?? messages.leave));

  const guard: Guard = { dirty, message: messages.leave };
  function onBeforeUnload(event: BeforeUnloadEvent) {
    if (!dirty()) return;
    event.preventDefault();
    // 旧版浏览器要设置 returnValue 才会弹出确认框
    event.returnValue = "";
  }
  onMounted(() => {
    guards.add(guard);
    window.addEventListener("beforeunload", onBeforeUnload);
  });
  onBeforeUnmount(() => {
    guards.delete(guard);
    window.removeEventListener("beforeunload", onBeforeUnload);
  });
}
