import { describe, expect, it, vi } from "vitest";
import { createApp, defineComponent, h, KeepAlive, ref } from "vue";
import { usePolling } from "./usePolling";

describe("usePolling", () => {
  it("上一次未结束不叠加；结束后（失败也算，例如切换空间被取消）照常继续", async () => {
    let failFirst!: () => void;
    let calls = 0;
    const task = vi.fn(() => {
      calls += 1;
      return calls === 1 ? new Promise<void>((_, reject) => (failFirst = () => reject(new Error("已取消")))) : Promise.resolve();
    });
    let tick: () => Promise<void> = async () => undefined;
    const app = createApp(
      defineComponent({
        setup() {
          tick = usePolling(task, 60_000).tick;
          return () => h("div");
        }
      })
    );
    app.mount(document.createElement("div"));
    const first = tick();
    await tick();
    expect(task).toHaveBeenCalledTimes(1); // 在途时不叠加

    failFirst();
    await first;
    await tick();
    expect(task).toHaveBeenCalledTimes(2);
    app.unmount();
  });

  it("在页面内部的 keep-alive 里失活时暂停，重新激活时立即补一次", async () => {
    vi.useFakeTimers();
    const task = vi.fn(async () => undefined);
    const Child = defineComponent({
      setup() {
        usePolling(task, 1000);
        return () => h("div");
      }
    });
    const Other = defineComponent({ setup: () => () => h("span") });
    const show = ref(true);
    const app = createApp(defineComponent({ setup: () => () => h(KeepAlive, null, [show.value ? h(Child) : h(Other)]) }));
    app.mount(document.createElement("div"));
    // 首次挂载在 keep-alive 里也算一次激活：立即跑一次，之后按间隔
    await vi.advanceTimersByTimeAsync(1000);
    expect(task).toHaveBeenCalledTimes(2);

    show.value = false;
    await vi.advanceTimersByTimeAsync(3000);
    expect(task).toHaveBeenCalledTimes(2); // 失活期间不跑

    show.value = true;
    await vi.advanceTimersByTimeAsync(0);
    expect(task).toHaveBeenCalledTimes(3); // 激活时补一次
    app.unmount();
    vi.useRealTimers();
  });
});
