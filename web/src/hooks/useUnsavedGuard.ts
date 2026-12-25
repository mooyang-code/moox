import { onBeforeUnmount, onMounted } from "vue";
import { onBeforeRouteLeave, onBeforeRouteUpdate } from "vue-router";

interface Guard {
  dirty: () => boolean;
  message: string;
  /** 用户已确认放弃：页面马上会被重建，随后的路由跳转不再问第二次 */
  discarded: boolean;
}

const guards = new Set<Guard>();

/** 不经路由就会重建页面的操作（标签栏刷新、切换空间）动手前调用：没有未保存的内容，或用户确认放弃时返回 true。 */
export function confirmDiscardUnsaved(): boolean {
  const dirty = [...guards].filter(guard => guard.dirty());
  if (dirty.length && !window.confirm(dirty[0].message)) return false;
  for (const guard of dirty) guard.discarded = true;
  return true;
}

/**
 * 表单的未保存提示：换页、换编辑对象、切换空间、标签栏刷新时确认；浏览器刷新、关标签页时由浏览器弹出自己的确认框。
 * 页内页签写在地址的 query 里，切换时走 onBeforeRouteUpdate，同样会问。dirty 为真时才拦，保存后（dirty 变假）自动放行。
 */
export function useUnsavedGuard(dirty: () => boolean, messages: { leave: string; update?: string }) {
  const guard: Guard = { dirty, message: messages.leave, discarded: false };
  onBeforeRouteLeave(() => guard.discarded || !dirty() || window.confirm(messages.leave));
  onBeforeRouteUpdate(() => guard.discarded || !dirty() || window.confirm(messages.update ?? messages.leave));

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
